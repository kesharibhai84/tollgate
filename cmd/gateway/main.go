// Command gateway runs the Tollgate LLM gateway.
//
//	gateway -config config/local.yaml
//
// API keys are never in the config file: a provider names the environment
// variable that holds its key (api_key_env). A provider whose key variable is
// empty is left out with a warning, so the gateway still starts on a machine
// without keys; a model left with no candidates is left out too.
//
// Gateway API keys live in Postgres (DATABASE_URL, issued with gwctl), and
// tenant policies in the policy directory, reloaded every reload_interval
// and on SIGHUP. Without a valid policy the gateway runs but refuses every
// request and reports /readyz as not ready.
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
	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/gemini"
	"github.com/kesharibhai84/tollgate/internal/provider/ollama"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
	"github.com/kesharibhai84/tollgate/internal/store"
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// API keys (decision 19).
	dbURL := os.Getenv(cfg.Auth.DatabaseURLEnv)
	if dbURL == "" {
		return fmt.Errorf("%s is not set: API keys are checked against Postgres", cfg.Auth.DatabaseURLEnv)
	}
	db, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	authn := auth.New(db, auth.Options{TTL: cfg.Auth.CacheTTL, NegativeTTL: cfg.Auth.NegativeCacheTTL, StaleTTL: cfg.Auth.StaleTTL})

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	// Tenant policies (DESIGN.md §6.4). A failed first load is not fatal:
	// the gateway refuses requests until a valid policy appears.
	policies, pm := policy.NewStore(), policy.NewMetrics(reg)
	reloader := policy.NewReloader(cfg.Policy.Dir, policies, pm, log)
	_ = reloader.Reload() // logged and counted by Reload
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go reloader.Run(ctx, cfg.Policy.ReloadInterval, hup)

	// Rate limits and budgets, shared by every gateway instance through
	// Redis (DESIGN.md §6.5). Redis being down at start is not fatal: the
	// limiter falls back per instance and budgeted tenants get 503 until it
	// comes back (ADR-0007).
	redisURL := os.Getenv(cfg.Redis.URLEnv)
	if redisURL == "" {
		return fmt.Errorf("%s is not set: rate limits and budgets are kept in Redis", cfg.Redis.URLEnv)
	}
	lm := limits.NewMetrics(reg)
	rdb, err := limits.NewRedis(redisURL, cfg.Redis.Timeout, nil, lm)
	if err != nil {
		return err
	}
	defer rdb.Close()
	limiter := limits.NewLimiter(rdb, cfg.Limits.ExpectedInstances, nil, lm)
	budgets := limits.NewBudgets(rdb, cfg.Limits.BudgetReservationTTL, lm)

	// Caches (DESIGN.md §6.7): exact entries in Redis, semantic ones in
	// Postgres, embedded by a guarded embedder. Tenants switch them on in
	// their policy files.
	cm := cache.NewMetrics(reg)
	copts := cache.Options{KV: rdb, Policies: policies, PolicyMetrics: pm, Config: cfg.Cache, Metrics: cm}
	if e := cfg.Cache.Embedder; e != nil {
		copts.Embedder = policy.GuardEmbedder(ollama.NewEmbedder(e.ID, e.BaseURL, e.Model, e.Prefix, upstream), e.Region, policies, pm)
		copts.EmbedderRegion, copts.Vectors = e.Region, db
		go pruneSemantic(ctx, db, log)
	}
	responses := cache.New(copts)

	models, err := buildModels(cfg, upstream, policies, pm, log)
	if err != nil {
		return err
	}
	ex := exec.New(models, exec.Options{Resilience: cfg.Resilience, Registerer: reg})
	gw := api.New(api.Config{
		RequestTimeout:    cfg.Server.RequestTimeout,
		MaxBodyBytes:      cfg.Server.MaxBodyBytes,
		StreamIdleTimeout: cfg.Server.StreamIdleTimeout,
		Metrics:           reg,
		Gatherer:          reg,
		Auth:              authn,
		Policies:          policies,
		PolicyMetrics:     pm,
		Limiter:           limiter,
		Budgets:           budgets,
		Cache:             responses,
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
	return serve(ctx, log, srv)
}

// pruneSemantic deletes expired semantic cache entries every 10 minutes.
// Lookups already ignore them; this only keeps the table small.
func pruneSemantic(ctx context.Context, db *store.DB, log *slog.Logger) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for {
				n, err := db.PruneSemantic(ctx, 1000)
				if err != nil {
					log.Warn("pruning the semantic cache failed", "err", err)
				}
				if err != nil || n < 1000 {
					break
				}
			}
		}
	}
}

// buildModels creates a provider client for each configured provider, each
// wrapped in the egress guard (DESIGN.md §6.3), and the executor's model
// table.
func buildModels(cfg *config.Config, hc *http.Client, policies *policy.Store, pm *policy.Metrics, log *slog.Logger) (map[string]exec.Model, error) {
	providers := map[string]provider.Provider{}
	prices := map[string]config.Price{}
	regions := map[string]string{}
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
		providers[p.ID] = policy.Guard(providers[p.ID], p.Region, policies, pm)
		prices[p.ID] = p.Price
		regions[p.ID] = p.Region
	}

	models := map[string]exec.Model{}
	for name, m := range cfg.Models {
		var targets []exec.Target
		for _, id := range m.Candidates {
			if p, ok := providers[id]; ok {
				targets = append(targets, exec.Target{Candidate: router.Candidate{ID: id, Price: prices[id]}, Provider: p, Region: regions[id]})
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

// serve runs srv until ctx ends (SIGINT or SIGTERM), then drains in-flight
// requests.
func serve(ctx context.Context, log *slog.Logger, srv *http.Server) error {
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
