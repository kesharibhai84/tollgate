// Command mockllm runs the controllable OpenAI-compatible mock provider.
//
//	PUT /admin/scenario  {"latency_ms":200,"status":0,"retry_after":"","hang":false,"raw_body":""}
//	GET /admin/stats
//
// Calling it directly, X-Mock-Latency-Ms, X-Mock-Status, X-Mock-Retry-After
// and X-Mock-Hang override the scenario for one request.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
)

func main() {
	addr := flag.String("addr", ":8081", "listen address")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	srv := &http.Server{Addr: *addr, Handler: mockllm.New(), ReadHeaderTimeout: 5 * time.Second}
	log.Info("mockllm listening", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("mockllm exited", "err", err)
		os.Exit(1)
	}
}
