package api_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// validBody is a minimal request the gateway must accept.
const validBody = `{"model":"mock-model","messages":[{"role":"user","content":"hello"}]}`

// testEnv is a gateway wired to an in-process mock provider.
type testEnv struct {
	GatewayURL string
	Mock       *mockllm.Server // set its scenario with Mock.SetScenario; read Mock.Stats()
}

// defaultConfig returns limits small enough to keep tests fast.
func defaultConfig() api.Config {
	return api.Config{RequestTimeout: 500 * time.Millisecond, MaxBodyBytes: 64 << 10, StreamIdleTimeout: 300 * time.Millisecond}
}

// newTestEnv starts a mock and a gateway in front of it. Both are shut down
// when the test ends. The gateway serves one model, "mock-model".
func newTestEnv(t *testing.T, cfg api.Config) *testEnv {
	t.Helper()
	mock := mockllm.New()
	mockSrv := httptest.NewServer(mock)
	t.Cleanup(mockSrv.Close)

	gw := httptest.NewServer(api.New(cfg, singleProvider(openaicompat.New("mock", mockSrv.URL, "", mockSrv.Client())), discardLog()).Handler())
	t.Cleanup(gw.Close)

	return &testEnv{GatewayURL: gw.URL, Mock: mock}
}

// singleProvider is an executor serving "mock-model" from p alone, with no
// retries and no circuit breaker: the Stage 1 and 2 tests are about the HTTP
// layer, so one request must mean exactly one upstream call.
func singleProvider(p provider.Provider) *exec.Executor {
	zero, off := 0, false
	return exec.New(map[string]exec.Model{
		"mock-model": {Strategy: config.StrategyOrdered, Targets: []exec.Target{{Candidate: router.Candidate{ID: p.ID()}, Provider: p}}},
	}, exec.Options{Resilience: config.Resilience{MaxRetries: &zero, Breaker: config.Breaker{Enabled: &off}}})
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// postChat sends body to /v1/chat/completions and returns the response with
// its body already read. The client has its own timeout, so a gateway bug that
// never answers fails the test instead of hanging it.
func postChat(t *testing.T, gatewayURL, body string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(gatewayURL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, b
}
