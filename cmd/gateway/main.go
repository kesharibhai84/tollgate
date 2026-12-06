// Command gateway runs the Tollgate LLM gateway.
//
// Wiring is deliberately minimal until configuration from YAML arrives with
// tenants and policy in Stage 4: "mock-model" is served by the mock, the
// Ollama model (by default "llama3.2:1b") by a local Ollama, and the Gemini
// model (by default "gemini-3.5-flash-lite") by the Gemini API when
// GEMINI_API_KEY is set in the environment.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/gemini"
	"github.com/kesharibhai84/tollgate/internal/provider/ollama"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	addr := flag.String("addr", ":8080", "listen address")
	mockURL := flag.String("mock-url", "http://localhost:8081", "base URL of the mock provider")
	timeout := flag.Duration("request-timeout", 30*time.Second, "deadline for one client request, across all upstream attempts")
	ollamaURL := flag.String("ollama-url", "http://localhost:11434", "base URL of the local Ollama server")
	ollamaModel := flag.String("ollama-model", "llama3.2:1b", "Ollama model to serve, under the same name")
	geminiModel := flag.String("gemini-model", "gemini-3.5-flash-lite", "Gemini model to serve, under the same name (needs GEMINI_API_KEY)")
	idle := flag.Duration("stream-idle-timeout", 30*time.Second, "end a stream when the provider sends nothing for this long")
	flag.Parse()

	// No Timeout: deadlines come from each request's context. The transport
	// keeps up to 100 idle connections per provider instead of Go's default
	// of 2: with more concurrent requests than idle slots, every surplus
	// connection is closed after one use, and under load the gateway runs out
	// of local ports (measured with k6 in Stage 2, see PLAN.md).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100
	upstream := &http.Client{Transport: transport}
	models := map[string]provider.Provider{
		"mock-model": openaicompat.New("mock", *mockURL, "", upstream),
		*ollamaModel: ollama.New("ollama", *ollamaURL, *ollamaModel, upstream),
	}
	if key := os.Getenv("GEMINI_API_KEY"); key != "" {
		models[*geminiModel] = gemini.New("gemini", gemini.DefaultBaseURL, *geminiModel, key, upstream)
	} else {
		log.Info("GEMINI_API_KEY not set; Gemini is not served")
	}
	gw := api.New(api.Config{RequestTimeout: *timeout, MaxBodyBytes: 1 << 20, StreamIdleTimeout: *idle}, models, log)

	srv := &http.Server{
		Addr:    *addr,
		Handler: gw.Handler(),
		// Bounds how long a client may take to send headers (slowloris defence).
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout on purpose: it would cut off long streaming
		// responses (Stage 2). Per-request deadlines come from RequestTimeout.
	}
	return serve(log, srv)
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
