package api_test

// Stage 6 failure tests at the HTTP layer: what a client sees from the
// cache (DESIGN.md §6.7). The cache's own rules are tested in
// internal/cache; these check the wiring: headers, SSE replay, budgets,
// and that a hit or a cache failure never changes what the provider does.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// otherKey is the second tenant's key in a twoTenants table.
var otherKey = mustKey()

// twoTenants maps testKey to tenant a and otherKey to tenant b.
type twoTenants struct{ a, b string }

func (k twoTenants) LookupKey(_ context.Context, h [32]byte) (auth.Record, error) {
	switch h {
	case testKey.Hash:
		return auth.Record{ID: "key-a", TenantID: k.a, Prefix: testKey.Prefix}, nil
	case otherKey.Hash:
		return auth.Record{ID: "key-b", TenantID: k.b, Prefix: otherKey.Prefix}, nil
	}
	return auth.Record{}, auth.ErrNotFound
}

// switchEmbedder returns the same vector for every text (so any two
// single-turn questions in one scope match), or fails when down is set.
type switchEmbedder struct {
	down  atomic.Bool
	calls atomic.Int64
}

func (*switchEmbedder) ID() string { return "embed" }

func (e *switchEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.down.Load() {
		return nil, errors.New("connection refused")
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out, nil
}

// cacheGateway serves "mock-model" from mock-jp (region jp), then mock-eu
// (region eu). testKey belongs to the first policy's tenant, otherKey to
// the second's.
type cacheGateway struct {
	URL      string
	JP, EU   *mockllm.Server
	Policies *policy.Store
	Embedder *switchEmbedder
	set      func(ymls ...string)
}

const (
	cachedTenantA = "tenant: a\nresidency:\n  allowed_regions: [jp, eu, local]\ncache:\n  exact: true\n  semantic: true\n"
	cachedTenantB = "tenant: b\nresidency:\n  allowed_regions: [jp, eu, local]\ncache:\n  exact: true\n  semantic: true\n"
)

func newCacheGateway(t *testing.T, budgets *limits.Budgets, ymls ...string) *cacheGateway {
	t.Helper()
	g := &cacheGateway{JP: mockllm.New(), EU: mockllm.New(), Policies: policy.NewStore(), Embedder: &switchEmbedder{}}
	var keys twoTenants
	g.set = func(ymls ...string) {
		t.Helper()
		var ps []*policy.Policy
		for _, y := range ymls {
			p, err := policy.Parse(strings.NewReader(y))
			if err != nil {
				t.Fatal(err)
			}
			ps = append(ps, p)
		}
		s, err := policy.NewSnapshot(ps...)
		if err != nil {
			t.Fatal(err)
		}
		g.Policies.Set(s)
		if keys.a == "" {
			keys.a = ps[0].Tenant
			if len(ps) > 1 {
				keys.b = ps[1].Tenant
			}
		}
	}
	g.set(ymls...)
	jp, eu := httptest.NewServer(g.JP), httptest.NewServer(g.EU)
	t.Cleanup(jp.Close)
	t.Cleanup(eu.Close)
	zero, off := 0, false
	ex := exec.New(map[string]exec.Model{"mock-model": {Strategy: config.StrategyOrdered, Targets: []exec.Target{
		{Candidate: router.Candidate{ID: "mock-jp", Price: testPrice}, Provider: openaicompat.New("mock-jp", jp.URL, "", jp.Client()), Region: "jp"},
		{Candidate: router.Candidate{ID: "mock-eu", Price: testPrice}, Provider: openaicompat.New("mock-eu", eu.URL, "", eu.Client()), Region: "eu"},
	}}}, exec.Options{Resilience: config.Resilience{MaxRetries: &zero, Breaker: config.Breaker{Enabled: &off}}})
	pm := policy.NewMetrics(nil)
	cfg := defaultConfig()
	cfg.Auth = auth.New(keys, auth.Options{TTL: time.Minute, NegativeTTL: time.Second, StaleTTL: time.Minute})
	cfg.Policies, cfg.PolicyMetrics = g.Policies, pm
	if budgets != nil {
		cfg.Budgets = budgets
	}
	cfg.Cache = cache.New(cache.Options{KV: cache.NewMemoryKV(nil), Vectors: cache.NewMemoryVectors(nil),
		Embedder: policy.GuardEmbedder(g.Embedder, "local", g.Policies, pm), EmbedderRegion: "local",
		Policies: g.Policies, PolicyMetrics: pm,
		Config: config.Cache{ExactTTL: time.Hour, SemanticTTL: time.Hour, SemanticThreshold: 0.9,
			EmbedTimeout: 100 * time.Millisecond, LookupTimeout: 100 * time.Millisecond}})
	srv := httptest.NewServer(api.New(cfg, ex, discardLog()).Handler())
	t.Cleanup(srv.Close)
	g.URL = srv.URL
	return g
}

func (g *cacheGateway) calls() int64 { return g.JP.Stats().Requests + g.EU.Stats().Requests }

func chatAt0(content string, stream bool) string {
	s := ""
	if stream {
		s = `,"stream":true`
	}
	return `{"model":"mock-model","temperature":0` + s + `,"messages":[{"role":"user","content":"` + content + `"}]}`
}

func postAs(t *testing.T, url, key, body string) (*http.Response, []byte) {
	t.Helper()
	resp := send(t, url, body, "Bearer "+key)
	defer resp.Body.Close()
	return resp, readBody(t, resp)
}

func requireCache(t *testing.T, resp *http.Response, body []byte, want string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Tollgate-Cache"); got != want {
		t.Fatalf("X-Tollgate-Cache = %q, want %q", got, want)
	}
}

func contentOfJSON(t *testing.T, body []byte) string {
	t.Helper()
	var r openai.ChatResponse
	if !decodeJSON(string(body), &r) || len(r.Choices) != 1 {
		t.Fatalf("not a chat completion: %s", body)
	}
	return r.Choices[0].Message.Content
}

func TestExactHitSkipsTheProvider(t *testing.T) {
	g := newCacheGateway(t, nil, cachedTenantA)
	resp, body := postAs(t, g.URL, testKey.Secret, chatAt0("capital of France?", false))
	requireCache(t, resp, body, "miss")
	first := contentOfJSON(t, body)
	resp, body = postAs(t, g.URL, testKey.Secret, chatAt0("capital of France?", false))
	requireCache(t, resp, body, "exact")
	if contentOfJSON(t, body) != first {
		t.Errorf("hit returned %q, want %q", contentOfJSON(t, body), first)
	}
	if g.calls() != 1 {
		t.Errorf("provider called %d times, want 1", g.calls())
	}
	// The residency evidence is the producing provider's (decision 39).
	if h := resp.Header; h.Get("X-Tollgate-Provider") != "mock-jp" || h.Get("X-Tollgate-Region") != "jp" || h.Get("X-Tollgate-Attempts") != "0" {
		t.Errorf("audit headers %v", h)
	}
}

// PLAN Stage 6: a cached streaming response replays as valid SSE ending
// in [DONE], whichever way the answer was first produced.
func TestCachedStreamReplaysAsSSE(t *testing.T) {
	for name, firstStream := range map[string]bool{"stored from a stream": true, "stored from JSON": false} {
		t.Run(name, func(t *testing.T) {
			g := newCacheGateway(t, nil, cachedTenantA)
			first := send(t, g.URL, chatAt0("tell me", firstStream), "Bearer "+testKey.Secret)
			var want string
			if firstStream {
				evs, err := readEvents(t, first)
				requireCleanEnd(t, err)
				want, _ = contentOf(evs)
			} else {
				want = contentOfJSON(t, readBody(t, first))
			}
			first.Body.Close()

			resp := send(t, g.URL, chatAt0("tell me", true), "Bearer "+testKey.Secret)
			defer resp.Body.Close()
			if resp.Header.Get("X-Tollgate-Cache") != "exact" {
				t.Fatalf("X-Tollgate-Cache = %q, want exact", resp.Header.Get("X-Tollgate-Cache"))
			}
			evs, err := readEvents(t, resp)
			requireCleanEnd(t, err)
			if len(evs) == 0 || !evs[len(evs)-1].isDone() {
				t.Fatalf("events %v, want the last to be [DONE]", evs)
			}
			var finish string
			for _, e := range evs[:len(evs)-1] {
				c, ok := e.chunk()
				if !ok {
					t.Fatalf("event %q is not a chat chunk", e.Data)
				}
				if c.Usage != nil {
					t.Error("usage chunk sent to a client that didn't ask for it")
				}
				for _, ch := range c.Choices {
					if ch.FinishReason != nil {
						finish = *ch.FinishReason
					}
				}
			}
			if got, _ := contentOf(evs); got != want || finish != "stop" {
				t.Errorf("replayed %q (finish %q), want %q (stop)", got, finish, want)
			}
			if g.calls() != 1 {
				t.Errorf("provider called %d times, want 1", g.calls())
			}
			// And the answer stored from a stream serves JSON too.
			r2, b2 := postAs(t, g.URL, testKey.Secret, chatAt0("tell me", false))
			requireCache(t, r2, b2, "exact")
		})
	}
}

// A client that asks for usage gets it on a replayed stream too.
func TestReplayIncludesUsageWhenAsked(t *testing.T) {
	g := newCacheGateway(t, nil, cachedTenantA)
	postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
	body := `{"model":"mock-model","temperature":0,"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"q"}]}`
	resp := send(t, g.URL, body, "Bearer "+testKey.Secret)
	defer resp.Body.Close()
	evs, err := readEvents(t, resp)
	requireCleanEnd(t, err)
	c, ok := evs[len(evs)-2].chunk()
	if !ok || c.Usage == nil || len(c.Choices) != 0 {
		t.Fatalf("second to last event %q, want the usage chunk", evs[len(evs)-2].Data)
	}
}

// PLAN Stage 6: tenant A's entry is never served to tenant B.
func TestCacheTenantIsolationOverHTTP(t *testing.T) {
	g := newCacheGateway(t, nil, cachedTenantA, cachedTenantB)
	postAs(t, g.URL, testKey.Secret, chatAt0("same question", false))
	// A's entry would match B's request exactly and semantically.
	resp, body := postAs(t, g.URL, otherKey.Secret, chatAt0("same question", false))
	requireCache(t, resp, body, "miss")
	if g.calls() != 2 {
		t.Errorf("provider called %d times, want 2", g.calls())
	}
	// Control: A itself does hit.
	resp, body = postAs(t, g.URL, testKey.Secret, chatAt0("same question", false))
	requireCache(t, resp, body, "exact")
}

// PLAN Stage 6: an entry produced by a provider the current policy
// forbids is not served; the request goes to an allowed provider, whose
// answer then replaces it.
func TestForbiddenEntryGoesToAllowedProvider(t *testing.T) {
	g := newCacheGateway(t, nil, cachedTenantA)
	postAs(t, g.URL, testKey.Secret, chatAt0("q", false)) // answered by mock-jp
	g.set(strings.Replace(cachedTenantA, "[jp, eu, local]", "[eu, local]", 1))
	resp, body := postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
	requireCache(t, resp, body, "miss")
	if resp.Header.Get("X-Tollgate-Provider") != "mock-eu" || g.EU.Stats().Requests != 1 {
		t.Fatalf("served by %q (eu calls %d), want a call to mock-eu", resp.Header.Get("X-Tollgate-Provider"), g.EU.Stats().Requests)
	}
	resp, body = postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
	requireCache(t, resp, body, "exact")
	if resp.Header.Get("X-Tollgate-Region") != "eu" {
		t.Errorf("then served eu's entry? region %q", resp.Header.Get("X-Tollgate-Region"))
	}
}

// PLAN Stage 6: temperature 0.7 is not cached unless the tenant opts in.
func TestSampledRequestsAreNotCached(t *testing.T) {
	g := newCacheGateway(t, nil, cachedTenantA)
	body := `{"model":"mock-model","temperature":0.7,"messages":[{"role":"user","content":"poem"}]}`
	for range 2 {
		resp, b := postAs(t, g.URL, testKey.Secret, body)
		requireCache(t, resp, b, "miss")
	}
	if g.calls() != 2 {
		t.Errorf("provider called %d times, want 2", g.calls())
	}
}

// PLAN Stage 6: embedder down → the request still succeeds via a
// provider, and the cache is bypassed.
func TestEmbedderDownRequestSucceeds(t *testing.T) {
	g := newCacheGateway(t, nil, strings.Replace(cachedTenantA, "  exact: true\n", "", 1)) // semantic only
	g.Embedder.down.Store(true)
	for range 4 { // the third failure opens the embedder's breaker; the fourth isn't sent to it
		resp, body := postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
		requireCache(t, resp, body, "miss")
	}
	if g.calls() != 4 || g.Embedder.calls.Load() != 3 {
		t.Errorf("provider called %d times (want 4), embedder %d (want 3)", g.calls(), g.Embedder.calls.Load())
	}
	// Recovery: after the cooldown one probe succeeds and closes the breaker.
	g.Embedder.down.Store(false)
	time.Sleep(1100 * time.Millisecond)
	postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
	resp, body := postAs(t, g.URL, testKey.Secret, chatAt0("q again", false))
	requireCache(t, resp, body, "semantic")
}

// A hit costs nothing: the budget isn't reserved or charged (decision 39).
func TestCacheHitIsNotCharged(t *testing.T) {
	url := testRedisURL(t)
	r := mustRedis(url)
	t.Cleanup(func() { r.Close() })
	b := limits.NewBudgets(r, time.Minute, nil)
	ten := uniqueTenant()
	yml := strings.Replace(cachedTenantA, "tenant: a", "tenant: "+ten, 1) + "budget:\n  monthly_usd: 1.00\n  default_max_tokens: 100\n"
	g := newCacheGateway(t, b, yml)
	postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
	spent, reserved, err := b.Spend(context.Background(), ten, time.Now())
	if err != nil || spent == 0 || reserved != 0 {
		t.Fatalf("after the miss: spent %d reserved %d err %v; want a charge", spent, reserved, err)
	}
	for range 3 {
		resp, body := postAs(t, g.URL, testKey.Secret, chatAt0("q", false))
		requireCache(t, resp, body, "exact")
	}
	after, reserved, err := b.Spend(context.Background(), ten, time.Now())
	if err != nil || after != spent || reserved != 0 {
		t.Errorf("after 3 hits: spent %d (was %d) reserved %d err %v; want unchanged", after, spent, reserved, err)
	}
}
