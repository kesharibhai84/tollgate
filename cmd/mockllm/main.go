// Command mockllm runs the controllable OpenAI-compatible mock provider.
//
//	PUT /admin/scenario  {"latency_ms":200,"status":0,"retry_after":"","hang":false,"raw_body":"",
//	                      "ttft_ms":0,"chunk_delay_ms":0,"fail_after_chunks":null,
//	                      "hang_after_chunks":null,"malformed_after_chunks":null}
//	GET /admin/stats
//
// Calling it directly, X-Mock-Latency-Ms, X-Mock-Status, X-Mock-Retry-After,
// X-Mock-Hang, X-Mock-TTFT-Ms, X-Mock-Chunk-Delay-Ms, X-Mock-Fail-After-Chunks,
// X-Mock-Hang-After-Chunks and X-Mock-Malformed-After-Chunks override the
// scenario for one request.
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
