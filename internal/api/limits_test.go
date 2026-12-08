package api_test

// Stage 5 failure tests at the HTTP layer: rate limits and budgets
// (DESIGN.md §6.2). Tests that need a real Redis use TOLLGATE_TEST_REDIS_URL
// and are skipped without it.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

func testRedisURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("TOLLGATE_TEST_REDIS_URL")
	if u == "" {
		t.Skip("TOLLGATE_TEST_REDIS_URL not set")
	}
	return u
}

// uniqueTenant keeps tests (and repeated runs) from sharing Redis keys.
// The test key table maps testKey to testTenant, so each test gets its own
// key table instead.
func uniqueTenant() string {
	return fmt.Sprintf("t%d", time.Now().UnixNano())
}

// recordingProvider answers instantly with a fixed usage and remembers the
// last request it was sent.
type recordingProvider struct {
	mu    sync.Mutex
	last  *openai.ChatRequest
	calls atomic.Int64
}

func (p *recordingProvider) ID() string { return "rec" }

func (p *recordingProvider) Chat(_ context.Context, r *openai.ChatRequest) (*openai.ChatResponse, error) {
	p.calls.Add(1)
	p.mu.Lock()
	cp := *r
	p.last = &cp
	p.mu.Unlock()
	return &openai.ChatResponse{Object: "chat.completion", Model: r.Model,
		Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
		Usage:   &openai.Usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}}, nil
}

func (p *recordingProvider) ChatStream(context.Context, *openai.ChatRequest) (provider.Stream, error) {
	return nil, fmt.Errorf("recordingProvider does not stream")
}

// limitsGateway is a gateway whose only tenant has policy p, serving
// "mock-model" from prov at price, with its own Limiter and Budgets on the
// Redis at redisURL.
type limitsGateway struct {
	URL     string
	Budgets *limits.Budgets
}

var testPrice = config.Price{InputPerMTok: 1_000_000, OutputPerMTok: 2_000_000} // $1 and $2 per million tokens

func newLimitsGateway(t *testing.T, p *policy.Policy, prov provider.Provider, redisURL string) *limitsGateway {
	t.Helper()
	r, err := limits.NewRedis(redisURL, 50*time.Millisecond, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	zero, off := 0, false
	ex := exec.New(map[string]exec.Model{"mock-model": {Strategy: config.StrategyOrdered, Targets: []exec.Target{{
		Candidate: router.Candidate{ID: prov.ID(), Price: testPrice}, Provider: prov, Region: testRegion}}}},
		exec.Options{Resilience: config.Resilience{MaxRetries: &zero, Breaker: config.Breaker{Enabled: &off}}})
	cfg := defaultConfig()
	cfg.Auth = authFor(p.Tenant)
	cfg.Policies = storeWith(t, p)
	cfg.Limiter = limits.NewLimiter(r, 1, nil, nil)
	cfg.Budgets = limits.NewBudgets(r, time.Minute, nil)
	gw := httptest.NewServer(api.New(cfg, ex, discardLog()).Handler())
	t.Cleanup(gw.Close)
	return &limitsGateway{URL: gw.URL, Budgets: cfg.Budgets}
}

func withLimits(tenant string, rpm, burst int) *policy.Policy {
	return &policy.Policy{Tenant: tenant, Residency: policy.Residency{AllowedRegions: []string{testRegion}},
		Limits: &policy.Limits{RequestsPerMinute: rpm, Burst: burst}}
}

func withBudget(tenant string, usd config.MicroUSD, defaultMax int) *policy.Policy {
	return &policy.Policy{Tenant: tenant, Residency: policy.Residency{AllowedRegions: []string{testRegion}},
		Budget: &policy.Budget{MonthlyUSD: usd, DefaultMaxTokens: defaultMax}}
}

// PLAN Stage 5: three gateway instances share one Redis, and M goroutines
// fire requests at them concurrently. Accepted requests never exceed
// burst + rate × elapsed: overshoot exactly 0.
func TestThreeGatewaysShareOneRateLimit(t *testing.T) {
	url := testRedisURL(t)
	const rpm, burst = 600, 10 // 10 requests per second
	ten := uniqueTenant()
	prov := &recordingProvider{}
	var gws []*limitsGateway
	for range 3 {
		gws = append(gws, newLimitsGateway(t, withLimits(ten, rpm, burst), prov, url))
	}

	var ok, limited atomic.Int64
	start := time.Now()
	stop := start.Add(2 * time.Second)
	// One client whose pool holds a connection per goroutine, and bodies
	// drained before closing: otherwise each of the ~20,000 requests opens a
	// new TCP connection and repeated runs run out of local ports.
	tr := &http.Transport{MaxIdleConns: 100, MaxIdleConnsPerHost: 100}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	var wg sync.WaitGroup
	for g := range 30 {
		wg.Go(func() {
			for i := 0; time.Now().Before(stop); i++ {
				req, _ := http.NewRequest(http.MethodPost, gws[(g+i)%3].URL+"/v1/chat/completions", strings.NewReader(validBody))
				req.Header.Set("Authorization", "Bearer "+testKey.Secret)
				resp, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusTooManyRequests:
					limited.Add(1)
				default:
					t.Errorf("status %d", resp.StatusCode)
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	bound := burst + int64(float64(rpm)/60*elapsed.Seconds())
	t.Logf("accepted %d, limited %d in %v; bound %d", ok.Load(), limited.Load(), elapsed.Round(time.Millisecond), bound)
	if ok.Load() > bound {
		t.Errorf("overshoot: accepted %d > burst + rate × elapsed = %d", ok.Load(), bound)
	}
	if limited.Load() == 0 || ok.Load() < burst {
		t.Errorf("accepted %d, limited %d: the test didn't reach the limit", ok.Load(), limited.Load())
	}
	if prov.calls.Load() != ok.Load() {
		t.Errorf("provider saw %d calls for %d accepted requests", prov.calls.Load(), ok.Load())
	}
}

func TestRateLimitAnswer(t *testing.T) {
	prov := &recordingProvider{}
	gw := newLimitsGateway(t, withLimits(uniqueTenant(), 1, 1), prov, testRedisURL(t))
	if resp, body := postChat(t, gw.URL, validBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: %d %s", resp.StatusCode, body)
	}
	resp, body := postChat(t, gw.URL, validBody)
	requireError(t, resp, body, http.StatusTooManyRequests, "rate_limit_exceeded")
	if ra := resp.Header.Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q, want a positive number of seconds", ra)
	}
	if n := prov.calls.Load(); n != 1 {
		t.Errorf("provider called %d times, want 1: a limited request must not reach it", n)
	}
}

// An exhausted budget: 429 insufficient_quota, which SDKs must not retry,
// and no upstream call.
func TestBudgetExceededAnswer(t *testing.T) {
	prov := &recordingProvider{}
	// Reservation for the first request: (len("hello") + 8) input tokens at
	// $1/M + 100 output tokens at $2/M = 13 + 200 = 213 µ$. The budget fits
	// one such request, not two.
	gw := newLimitsGateway(t, withBudget(uniqueTenant(), 300, 100), prov, testRedisURL(t))
	body := `{"model":"mock-model","messages":[{"role":"user","content":"hello"}],"max_tokens":100}`
	if resp, b := postChat(t, gw.URL, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: %d %s", resp.StatusCode, b)
	}
	// The first request used 1000 + 500 tokens (recordingProvider) = 2000 µ$:
	// more than reserved, recorded anyway. Nothing is left.
	resp, b := postChat(t, gw.URL, body)
	requireError(t, resp, b, http.StatusTooManyRequests, "insufficient_quota")
	if resp.Header.Get("X-Should-Retry") != "false" {
		t.Errorf("X-Should-Retry = %q, want false", resp.Header.Get("X-Should-Retry"))
	}
	if n := prov.calls.Load(); n != 1 {
		t.Errorf("provider called %d times, want 1", n)
	}
}

// A budgeted request without max_tokens gets the tenant's default, sent
// upstream, so the reservation is a real bound.
func TestDefaultMaxTokensSentUpstream(t *testing.T) {
	prov := &recordingProvider{}
	gw := newLimitsGateway(t, withBudget(uniqueTenant(), 1_000_000, 77), prov, testRedisURL(t))
	if resp, b := postChat(t, gw.URL, validBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if prov.last.MaxTokens == nil || *prov.last.MaxTokens != 77 {
		t.Errorf("upstream max_tokens = %v, want 77", prov.last.MaxTokens)
	}
}

// The budget records the actual cost at the serving provider's price.
func TestBudgetChargesActualUsage(t *testing.T) {
	prov := &recordingProvider{}
	ten := uniqueTenant()
	gw := newLimitsGateway(t, withBudget(ten, 1_000_000, 4096), prov, testRedisURL(t))
	if resp, b := postChat(t, gw.URL, validBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	spent, reserved, err := gw.Budgets.Spend(context.Background(), ten, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if want := testPrice.Cost(1000, 500); spent != want || reserved != 0 {
		t.Errorf("spent %d reserved %d, want %d and 0", spent, reserved, want)
	}
}

// Streams of a budgeted tenant ask the provider for usage, charge it, and
// don't show the usage chunk to a client that didn't ask for it.
func TestStreamUsageChargedButHidden(t *testing.T) {
	mock := mockllm.New()
	mockSrv := httptest.NewServer(mock)
	t.Cleanup(mockSrv.Close)
	ten := uniqueTenant()
	gw := newLimitsGateway(t, withBudget(ten, 1_000_000, 4096), openaicompat.New("mock", mockSrv.URL, "", mockSrv.Client()), testRedisURL(t))

	resp := send(t, gw.URL, streamBody("hello there"), "Bearer "+testKey.Secret)
	events, err := readEvents(t, resp)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want a clean end", err)
	}
	if len(events) == 0 || !events[len(events)-1].isDone() {
		t.Fatalf("stream didn't end with [DONE]: %v", events)
	}
	for _, e := range events {
		if c, ok := e.chunk(); ok && c.Usage != nil {
			t.Errorf("client saw a usage chunk it didn't ask for: %s", e.Data)
		}
	}
	spent, reserved, err := gw.Budgets.Spend(context.Background(), ten, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	full := testPrice.Cost(int64(len("hello there"))+8, 4096)
	if spent == 0 || spent >= full || reserved != 0 {
		t.Errorf("spent %d (full reservation %d), reserved %d: want the actual, smaller cost", spent, full, reserved)
	}
}

// Redis is down. A tenant with a budget gets 503 (fail closed), a tenant
// with only a rate limit is served by the fallback, and policy still
// applies: none of it depends on Redis.
func TestRedisDownPerConcern(t *testing.T) {
	dead := "redis://127.0.0.1:1/0"

	prov := &recordingProvider{}
	gw := newLimitsGateway(t, withBudget(uniqueTenant(), 1_000_000, 100), prov, dead)
	resp, b := postChat(t, gw.URL, validBody)
	requireError(t, resp, b, http.StatusServiceUnavailable, "budget_unavailable")
	if prov.calls.Load() != 0 {
		t.Error("a budgeted request reached the provider with Redis down")
	}

	gw = newLimitsGateway(t, withLimits(uniqueTenant(), 600, 10), prov, dead)
	if resp, b := postChat(t, gw.URL, validBody); resp.StatusCode != http.StatusOK {
		t.Errorf("rate-limited tenant with Redis down: %d %s, want 200 from the fallback", resp.StatusCode, b)
	}

	forbidden := withLimits(uniqueTenant(), 600, 10)
	forbidden.Residency.AllowedRegions = []string{"somewhere-else"}
	gw = newLimitsGateway(t, forbidden, prov, dead)
	resp, b = postChat(t, gw.URL, validBody)
	requireError(t, resp, b, http.StatusForbidden, "policy_denied")
}
