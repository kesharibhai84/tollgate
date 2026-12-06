// Command gateway runs the Tollgate LLM gateway.
//
//	gateway -config config/local.yaml
//
// API keys are never in the config file: a provider names the environment
// variable that holds its key (api_key_env). A provider whose key variable is
// empty is left out with a warning, so the gateway still starts on a machine
// without keys; a model left with no candidates is left out too.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/gemini"
	"github.com/kesharibhai84/tollgate/internal/provider/ollama"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	path := flag.String("config", "config/local.yaml", "path to the YAML config")
	flag.Parse()
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}

	// No Timeout: deadlines come from each request's context. The transport
	// keeps up to 100 idle connections per provider instead of Go's default
	// of 2: with more concurrent requests than idle slots, every surplus
	// connection is closed after one use, and under load the gateway runs out
	// of local ports (measured with k6 in Stage 2, see PLAN.md).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100
	upstream := &http.Client{Transport: transport}

	models, err := buildModels(cfg, upstream, log)
	if err != nil {
		return err
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	ex := exec.New(models, exec.Options{Resilience: cfg.Resilience, Registerer: reg})
	gw := api.New(api.Config{
		RequestTimeout:    cfg.Server.RequestTimeout,
		MaxBodyBytes:      cfg.Server.MaxBodyBytes,
		StreamIdleTimeout: cfg.Server.StreamIdleTimeout,
		Metrics:           reg,
		Gatherer:          reg,
	}, ex, log)

	srv := &http.Server{
		Addr:    cfg.Server.Addr,
		Handler: gw.Handler(),
		// Bounds how long a client may take to send headers (slowloris defence).
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout on purpose: it would cut off long streams. Streams
		// get per-write deadlines instead (internal/api/stream.go).
	}
	return serve(log, srv)
}

// buildModels creates a provider client for each configured provider and
// the executor's model table.
func buildModels(cfg *config.Config, hc *http.Client, log *slog.Logger) (map[string]exec.Model, error) {
	providers := map[string]provider.Provider{}
	prices := map[string]config.Price{}
	for _, p := range cfg.Providers {
		key := ""
		if p.APIKeyEnv != "" {
			key = os.Getenv(p.APIKeyEnv)
			if key == "" {
				log.Warn("provider left out: its API key variable is empty", "provider", p.ID, "env", p.APIKeyEnv)
				continue
			}
		}
		switch p.Type {
		case config.TypeOpenAICompat:
			providers[p.ID] = openaicompat.New(p.ID, p.BaseURL, key, hc)
		case config.TypeOllama:
			providers[p.ID] = ollama.New(p.ID, p.BaseURL, p.Model, hc)
		case config.TypeGemini:
			base := p.BaseURL
			if base == "" {
				base = gemini.DefaultBaseURL
			}
			providers[p.ID] = gemini.New(p.ID, base, p.Model, key, hc)
		}
		prices[p.ID] = p.Price
	}

	models := map[string]exec.Model{}
	for name, m := range cfg.Models {
		var targets []exec.Target
		for _, id := range m.Candidates {
			if p, ok := providers[id]; ok {
				targets = append(targets, exec.Target{Candidate: router.Candidate{ID: id, Price: prices[id]}, Provider: p})
			}
		}
		if len(targets) == 0 {
			log.Warn("model left out: none of its providers is available", "model", name)
			continue
		}
		models[name] = exec.Model{Strategy: m.Strategy, Targets: targets}
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no model can be served")
	}
	return models, nil
}

// serve runs srv until SIGINT or SIGTERM, then drains in-flight requests.
func serve(log *slog.Logger, srv *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
