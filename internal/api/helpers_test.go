package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/policy"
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

// Every test request is from testTenant, with testKey. The test providers
// are in testRegion, which testTenant's policy allows.
const (
	testTenant = "test-tenant"
	testRegion = "local"
)

var (
	testKey    = mustKey()
	revokedKey = mustKey() // known to testKeys, but revoked
)

func mustKey() auth.Key {
	k, err := auth.GenerateKey()
	if err != nil {
		panic(err)
	}
	return k
}

// tenantKeys is an in-memory key table: testKey belongs to the named
// tenant, revokedKey too but revoked.
type tenantKeys string

func (k tenantKeys) LookupKey(_ context.Context, h [32]byte) (auth.Record, error) {
	switch h {
	case testKey.Hash:
		return auth.Record{ID: "key-1", TenantID: string(k), Prefix: testKey.Prefix}, nil
	case revokedKey.Hash:
		return auth.Record{ID: "key-2", TenantID: string(k), Prefix: revokedKey.Prefix, Revoked: true}, nil
	}
	return auth.Record{}, auth.ErrNotFound
}

// authFor authenticates testKey as tenant.
func authFor(tenant string) *auth.Authenticator {
	return auth.New(tenantKeys(tenant), auth.Options{TTL: time.Minute, NegativeTTL: time.Second, StaleTTL: time.Minute})
}

// allowTestRegion is a store whose only policy lets testTenant reach testRegion.
func allowTestRegion() *policy.Store {
	snap, err := policy.NewSnapshot(&policy.Policy{Tenant: testTenant,
		Residency: policy.Residency{AllowedRegions: []string{testRegion}}})
	if err != nil {
		panic(err)
	}
	st := policy.NewStore()
	st.Set(snap)
	return st
}

// defaultConfig returns limits small enough to keep tests fast, the test
// key table, and a policy that allows the test providers.
func defaultConfig() api.Config {
	return api.Config{RequestTimeout: 500 * time.Millisecond, MaxBodyBytes: 64 << 10, StreamIdleTimeout: 300 * time.Millisecond,
		Auth:     authFor(testTenant),
		Policies: allowTestRegion(), Limiter: deadLimiter, Budgets: deadBudgets}
}

// The default test config has no Redis: its tenant has no limits and no
// budget, so neither is consulted. A closed port stands in for Redis.
var (
	deadRedis   = mustRedis("redis://127.0.0.1:1/0")
	deadLimiter = limits.NewLimiter(deadRedis, 1, nil, nil)
	deadBudgets = limits.NewBudgets(deadRedis, time.Minute, nil)
)

func mustRedis(url string) *limits.Redis {
	r, err := limits.NewRedis(url, 50*time.Millisecond, nil, nil)
	if err != nil {
		panic(err)
	}
	return r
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
		"mock-model": {Strategy: config.StrategyOrdered, Targets: []exec.Target{{Candidate: router.Candidate{ID: p.ID()}, Provider: p, Region: testRegion}}},
	}, exec.Options{Resilience: config.Resilience{MaxRetries: &zero, Breaker: config.Breaker{Enabled: &off}}})
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// postChat sends body to /v1/chat/completions and returns the response with
// its body already read. The client has its own timeout, so a gateway bug that
// never answers fails the test instead of hanging it.
func postChat(t *testing.T, gatewayURL, body string) (*http.Response, []byte) {
	t.Helper()
	resp := send(t, gatewayURL, body, "Bearer "+testKey.Secret)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, b
}

// send POSTs body to /v1/chat/completions with the given Authorization
// header ("" for none) and returns the response with its body open.
func send(t *testing.T, gatewayURL, body, authorization string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	return resp
}
