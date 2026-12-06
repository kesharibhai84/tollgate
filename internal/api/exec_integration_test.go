package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// gatewayWithBreaker serves "mock-model" from one mock behind a breaker that
// opens after 2 failed calls, with metrics on a fresh registry.
func gatewayWithBreaker(t *testing.T) (url string, mock *mockllm.Server) {
	t.Helper()
	mock = mockllm.New()
	mockSrv := httptest.NewServer(mock)
	t.Cleanup(mockSrv.Close)
	zero, on := 0, true
	reg := prometheus.NewRegistry()
	ex := exec.New(map[string]exec.Model{"mock-model": {Strategy: config.StrategyOrdered, Targets: []exec.Target{{
		Candidate: router.Candidate{ID: "mock"}, Region: testRegion, Provider: openaicompat.New("mock", mockSrv.URL, "", mockSrv.Client())}}}},
		exec.Options{Clock: clock.NewFake(), Registerer: reg, Resilience: config.Resilience{MaxRetries: &zero,
			Breaker: config.Breaker{Enabled: &on, Window: 10 * time.Second, Buckets: 10, MinRequests: 2,
				FailureRate: 0.5, Cooldown: time.Minute, HalfOpenProbes: 1}}})
	cfg := defaultConfig()
	cfg.Metrics, cfg.Gatherer = reg, reg
	gw := httptest.NewServer(api.New(cfg, ex, discardLog()).Handler())
	t.Cleanup(gw.Close)
	return gw.URL, mock
}

// When every provider's breaker is open, the client gets a fast 503 (the
// same "retry later" meaning as an overloaded provider), not a 502.
func TestAllProvidersUnavailableReturns503(t *testing.T) {
	url, mock := gatewayWithBreaker(t)
	mock.SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})
	for range 2 {
		postChat(t, url, validBody) // 2 failures: the breaker opens
	}

	resp, body := postChat(t, url, validBody)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body: %s", resp.StatusCode, body)
	}
	decodeError(t, body)
	if got := mock.Stats().Requests; got != 2 {
		t.Errorf("mock called %d times, want 2: the third request must not reach it", got)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	url, _ := gatewayWithBreaker(t)
	postChat(t, url, validBody)

	resp, err := http.Get(url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		`tollgate_requests_total{code="200"} 1`,
		`tollgate_upstream_attempts_total{provider="mock",result="ok"} 1`,
		`tollgate_breaker_state{provider="mock"} 0`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
}
