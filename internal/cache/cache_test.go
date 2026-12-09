package cache_test

// Stage 6 failure tests for the cache itself (DESIGN.md §6.7). The HTTP
// behaviour (headers, SSE replay, budgets) is tested in internal/api.

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// fakeEmbedder maps each text to a unit vector at an angle, so the cosine
// similarity of two texts is cos(difference of their angles).
type fakeEmbedder struct {
	mu     sync.Mutex
	angles map[string]float64 // degrees; unknown texts get 90 + a unique offset
	calls  atomic.Int64
	err    error
	delay  time.Duration
}

func (*fakeEmbedder) ID() string { return "embed" }

func (e *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.delay > 0 {
		select {
		case <-time.After(e.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if e.err != nil {
		return nil, e.err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		a, ok := e.angles[t]
		if !ok {
			a = 90 + float64(len(e.angles))*7
			e.angles[t] = a
		}
		r := a * math.Pi / 180
		out[i] = []float32{float32(math.Cos(r)), float32(math.Sin(r))}
	}
	return out, nil
}

// failingKV fails every call, like Redis down.
type failingKV struct{}

func (failingKV) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errors.New("redis down")
}
func (failingKV) Set(context.Context, string, []byte, time.Duration) error {
	return errors.New("redis down")
}

const threshold = 0.95 // cos(18°) ≈ 0.951: angles within 18° match

// policyFor is a tenant allowing jp and local (the embedder's region), with
// the given cache section.
func policyFor(tenant, cacheYAML string) string {
	return "tenant: " + tenant + "\nresidency:\n  allowed_regions: [jp, local]\n" + cacheYAML
}

const exactAndSemantic = "cache:\n  exact: true\n  semantic: true\n"

type env struct {
	t     *testing.T
	store *policy.Store
	emb   *fakeEmbedder
	reg   *prometheus.Registry
	c     *cache.Cache
	clk   *clock.Fake
}

func newEnv(t *testing.T, ymls ...string) *env {
	t.Helper()
	e := &env{t: t, store: policy.NewStore(), emb: &fakeEmbedder{angles: map[string]float64{}},
		reg: prometheus.NewRegistry(), clk: clock.NewFake()}
	e.setPolicies(ymls...)
	pm := policy.NewMetrics(e.reg)
	e.c = cache.New(cache.Options{
		KV: cache.NewMemoryKV(e.clk), Vectors: cache.NewMemoryVectors(e.clk),
		Embedder: policy.GuardEmbedder(e.emb, "local", e.store, pm), EmbedderRegion: "local",
		Policies: e.store, PolicyMetrics: pm, Metrics: cache.NewMetrics(e.reg), Clock: e.clk,
		Config: config.Cache{ExactTTL: time.Hour, SemanticTTL: time.Hour, SemanticThreshold: threshold,
			EmbedTimeout: 50 * time.Millisecond, LookupTimeout: 50 * time.Millisecond},
	})
	return e
}

func (e *env) setPolicies(ymls ...string) {
	e.t.Helper()
	var ps []*policy.Policy
	for _, y := range ymls {
		p, err := policy.Parse(strings.NewReader(y))
		if err != nil {
			e.t.Fatal(err)
		}
		ps = append(ps, p)
	}
	s, err := policy.NewSnapshot(ps...)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store.Set(s)
}

func (e *env) decision(tenant string) policy.Decision {
	e.t.Helper()
	d, err := e.store.Current().Evaluate(tenant)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) ctx(d policy.Decision) context.Context {
	return policy.WithDecision(context.Background(), d)
}

func (e *env) lookup(tenant string, req *openai.ChatRequest) (*cache.Hit, *cache.Pending) {
	d := e.decision(tenant)
	return e.c.Lookup(e.ctx(d), d, req)
}

// answer looks req up and, on a miss, stores an answer from provider in
// region, as the gateway does after a provider call.
func (e *env) answer(tenant string, req *openai.ChatRequest, provider, region, text string) {
	e.t.Helper()
	h, p := e.lookup(tenant, req)
	if h != nil {
		e.t.Fatalf("answer: unexpected hit %+v", h)
	}
	if p == nil {
		e.t.Fatal("answer: the request isn't cacheable")
	}
	e.c.Store(context.Background(), p, response(text, "stop"), provider, region)
}

func (e *env) metric(name string, labels map[string]string) float64 {
	e.t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	next:
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if v, ok := labels[lp.GetName()]; ok && v != lp.GetValue() {
					continue next
				}
			}
			sum += m.GetCounter().GetValue()
		}
	}
	return sum
}

func zero() *float64 { v := 0.0; return &v }

func ask(system, user string) *openai.ChatRequest {
	r := &openai.ChatRequest{Model: "m", Temperature: zero()}
	if system != "" {
		r.Messages = append(r.Messages, openai.Message{Role: "system", Content: system})
	}
	r.Messages = append(r.Messages, openai.Message{Role: "user", Content: user})
	return r
}

func response(text, finish string) *openai.ChatResponse {
	return &openai.ChatResponse{ID: "orig", Object: "chat.completion", Created: 1, Model: "m",
		Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: text}, FinishReason: finish}},
		Usage:   &openai.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}
}

func requireHit(t *testing.T, h *cache.Hit, kind cache.Kind, text string) {
	t.Helper()
	if h == nil {
		t.Fatalf("miss, want a %s hit", kind)
	}
	if h.Kind != kind || h.Entry.Response.Choices[0].Message.Content != text {
		t.Fatalf("hit %s %q, want %s %q", h.Kind, h.Entry.Response.Choices[0].Message.Content, kind, text)
	}
}

func TestExactHit(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  exact: true\n"))
	e.answer("a", ask("", "capital of France?"), "mock-jp", "jp", "Paris")
	h, p := e.lookup("a", ask("", "capital of France?"))
	requireHit(t, h, cache.KindExact, "Paris")
	if p != nil {
		t.Error("a hit also returned something to store")
	}
	if h.Entry.Provider != "mock-jp" || h.Entry.Region != "jp" {
		t.Errorf("entry from %s/%s, want mock-jp/jp", h.Entry.Provider, h.Entry.Region)
	}
	// A new id for every hit (decision 39), the rest as stored.
	r1, r2 := h.Response(time.Unix(100, 0)), h.Response(time.Unix(100, 0))
	if r1.ID == r2.ID || r1.ID == "orig" || r1.Created != 100 || r1.Usage.TotalTokens != 5 {
		t.Errorf("responses %+v and %+v", r1, r2)
	}
}

// PLAN Stage 6: tenant A's entry is never served to tenant B, exact or
// semantic, even for the same request and the same policy.
func TestTenantIsolation(t *testing.T) {
	e := newEnv(t, policyFor("a", exactAndSemantic), policyFor("b", exactAndSemantic))
	e.answer("a", ask("", "capital of France?"), "mock-jp", "jp", "A's answer")
	if h, _ := e.lookup("b", ask("", "capital of France?")); h != nil {
		t.Fatalf("tenant b got tenant a's %s entry", h.Kind)
	}
	if h, _ := e.lookup("a", ask("", "capital of France?")); h == nil {
		t.Fatal("tenant a missed its own entry: the test proves nothing")
	}
}

// PLAN Stage 6: an entry produced by a provider the current policy forbids
// is not served (decision 34), however the policy got there.
func TestForbiddenProviderEntryNotServed(t *testing.T) {
	jpOnly := policyFor("a", exactAndSemantic)
	noJP := strings.Replace(jpOnly, "[jp, local]", "[local]", 1)
	t.Run("live tightening", func(t *testing.T) {
		e := newEnv(t, jpOnly)
		e.answer("a", ask("", "q"), "mock-jp", "jp", "from jp")
		e.setPolicies(noJP)
		if h, p := e.lookup("a", ask("", "q")); h != nil || p == nil {
			t.Fatalf("hit %v, pending %v; want a miss that the gateway can store a new answer for", h, p)
		}
		if v := e.metric("tollgate_cache_policy_skips_total", nil); v < 1 {
			t.Errorf("tollgate_cache_policy_skips_total = %v, want >= 1", v)
		}
	})
	t.Run("tightened after the request pinned its decision", func(t *testing.T) {
		e := newEnv(t, jpOnly)
		e.answer("a", ask("", "q"), "mock-jp", "jp", "from jp")
		d := e.decision("a") // pinned: allows jp
		e.setPolicies(noJP)  // live: doesn't
		if h, _ := e.c.Lookup(e.ctx(d), d, ask("", "q")); h != nil {
			t.Fatal("served an entry the live policy forbids")
		}
	})
	t.Run("denied provider", func(t *testing.T) {
		e := newEnv(t, jpOnly)
		e.answer("a", ask("", "q"), "mock-jp-2", "jp", "from jp-2")
		e.setPolicies(strings.Replace(jpOnly, "residency:\n", "residency:\n  deny_providers: [mock-jp-2]\n", 1))
		if h, _ := e.lookup("a", ask("", "q")); h != nil {
			t.Fatal("served an entry from a denied provider")
		}
	})
	t.Run("semantic: next allowed match is served", func(t *testing.T) {
		euOnly := strings.Replace(jpOnly, "[jp, local]", "[eu, local]", 1)
		e := newEnv(t, jpOnly)
		e.emb.angles = map[string]float64{"q from jp": 1, "q from eu": 5, "new q": 2}
		e.answer("a", ask("", "q from jp"), "mock-jp", "jp", "jp answer")
		e.setPolicies(euOnly) // the jp entry is skipped, so eu's answer is stored too
		e.answer("a", ask("", "q from eu"), "mock-eu", "eu", "eu answer")
		h, _ := e.lookup("a", ask("", "new q")) // nearest is jp's (1° away), forbidden now
		requireHit(t, h, cache.KindSemantic, "eu answer")
	})
}

// Record mode serves the entry and counts it as a would-be denial.
func TestRecordModeServesAndCounts(t *testing.T) {
	rec := "tenant: a\nmode: record\nresidency:\n  allowed_regions: [local]\n" + exactAndSemantic
	e := newEnv(t, rec)
	e.answer("a", ask("", "q"), "mock-us", "us", "from us")
	h, _ := e.lookup("a", ask("", "q"))
	requireHit(t, h, cache.KindExact, "from us")
	if v := e.metric("tollgate_policy_would_deny_total", map[string]string{"provider": "mock-us"}); v != 1 {
		t.Errorf("tollgate_policy_would_deny_total = %v, want 1", v)
	}
}

// PLAN Stage 6: temperature 0.7 is not cached unless the tenant opts in
// (decision 32).
func TestWhatIsCacheable(t *testing.T) {
	temp := func(v float64) *float64 { return &v }
	two := 2
	one := 1
	sampled := ask("", "q")
	sampled.Temperature = temp(0.7)
	noTemp := ask("", "q")
	noTemp.Temperature = nil
	nTwo := ask("", "q")
	nTwo.N = &two
	nOne := ask("", "q")
	nOne.N = &one

	e := newEnv(t, policyFor("a", "cache:\n  exact: true\n"), policyFor("s", "cache:\n  exact: true\n  sampled: true\n"))
	for name, c := range map[string]struct {
		tenant string
		req    *openai.ChatRequest
		want   bool
	}{
		"temperature 0":            {"a", ask("", "q"), true},
		"temperature 0.7":          {"a", sampled, false},
		"no temperature (sampled)": {"a", noTemp, false},
		"n = 2":                    {"a", nTwo, false},
		"n = 1":                    {"a", nOne, true},
		"0.7, tenant opted in":     {"s", sampled, true},
		"n = 2, tenant opted in":   {"s", nTwo, false},
	} {
		if _, p := e.lookup(c.tenant, c.req); (p != nil) != c.want {
			t.Errorf("%s: cacheable = %v, want %v", name, p != nil, c.want)
		}
	}
	// A tenant without a cache section: nothing is looked up at all.
	e2 := newEnv(t, policyFor("none", ""))
	if h, p := e2.lookup("none", ask("", "q")); h != nil || p != nil {
		t.Error("a tenant without caching got a lookup")
	}
	if e2.emb.calls.Load() != 0 {
		t.Error("a tenant without caching caused an embedding")
	}
}

// The exact key ignores what doesn't change the answer, and nothing else
// (decision 33).
func TestExactKey(t *testing.T) {
	base := ask("sys", "q")
	key := func(mut func(r *openai.ChatRequest)) string {
		r := *base
		r.Messages = append([]openai.Message(nil), base.Messages...)
		mut(&r)
		return cache.ExactKey("a", &r)
	}
	same := map[string]func(*openai.ChatRequest){
		"stream":     func(r *openai.ChatRequest) { r.Stream = true },
		"user":       func(r *openai.ChatRequest) { r.User = "u1" },
		"empty stop": func(r *openai.ChatRequest) { r.Stop = openai.Stop{} },
	}
	ten := 10
	differ := map[string]func(*openai.ChatRequest){
		"model":          func(r *openai.ChatRequest) { r.Model = "m2" },
		"system prompt":  func(r *openai.ChatRequest) { r.Messages[0].Content = "sys2" },
		"no temperature": func(r *openai.ChatRequest) { r.Temperature = nil },
		"max_tokens":     func(r *openai.ChatRequest) { r.MaxTokens = &ten },
		"stop":           func(r *openai.ChatRequest) { r.Stop = openai.Stop{"\n"} },
		"role":           func(r *openai.ChatRequest) { r.Messages[0].Role = "user" },
	}
	k0 := key(func(*openai.ChatRequest) {})
	for name, m := range same {
		if key(m) != k0 {
			t.Errorf("%s changed the key", name)
		}
	}
	for name, m := range differ {
		if key(m) == k0 {
			t.Errorf("%s didn't change the key", name)
		}
	}
	// max_completion_tokens and max_tokens are the same limit.
	if key(func(r *openai.ChatRequest) { r.MaxTokens = &ten }) != key(func(r *openai.ChatRequest) { r.MaxCompletionTokens = &ten }) {
		t.Error("max_tokens and max_completion_tokens gave different keys")
	}
	if cache.ExactKey("a", base) == cache.ExactKey("b", base) {
		t.Error("two tenants share a key")
	}
}

func TestSemanticHitWithinThreshold(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  semantic: true\n"))
	e.emb.angles = map[string]float64{"capital of France?": 0, "France's capital city?": 10, "capital of Germany?": 30}
	e.answer("a", ask("", "capital of France?"), "mock-jp", "jp", "Paris")
	requireHit(t, func() *cache.Hit { h, _ := e.lookup("a", ask("", "France's capital city?")); return h }(), cache.KindSemantic, "Paris")
	if h, _ := e.lookup("a", ask("", "capital of Germany?")); h != nil { // cos 30° ≈ 0.87 < 0.95
		t.Fatal("a question below the threshold was answered from the cache")
	}
}

// PLAN Stage 6: the same message with a different system prompt is a
// semantic miss (decision 35).
func TestDifferentSystemPromptIsASemanticMiss(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  semantic: true\n"))
	e.answer("a", ask("Answer in French.", "capital of France?"), "mock-jp", "jp", "Paris (fr)")
	if h, _ := e.lookup("a", ask("Answer in English.", "capital of France?")); h != nil {
		t.Fatal("hit across system prompts")
	}
	if h, _ := e.lookup("a", ask("Answer in French.", "capital of France?")); h == nil {
		t.Fatal("miss within the same system prompt: the test proves nothing")
	}
}

// Multi-turn conversations are never semantic hits (decision 35), but are
// still exact hits.
func TestMultiTurnIsNotSemantic(t *testing.T) {
	e := newEnv(t, policyFor("a", exactAndSemantic))
	conv := func(last string) *openai.ChatRequest {
		r := ask("", "hi")
		r.Messages = append(r.Messages, openai.Message{Role: "assistant", Content: "hello"}, openai.Message{Role: "user", Content: last})
		return r
	}
	e.emb.angles = map[string]float64{"and France?": 0, "what about France?": 1}
	e.answer("a", conv("and France?"), "mock-jp", "jp", "Paris")
	if h, _ := e.lookup("a", conv("what about France?")); h != nil {
		t.Fatalf("multi-turn %s hit", h.Kind)
	}
	if e.emb.calls.Load() != 0 {
		t.Errorf("%d embeddings for multi-turn requests, want 0", e.emb.calls.Load())
	}
	requireHit(t, func() *cache.Hit { h, _ := e.lookup("a", conv("and France?")); return h }(), cache.KindExact, "Paris")
}

// PLAN Stage 6: embedder down → no error, the request goes on to a
// provider, and the answer is still stored in the exact cache.
func TestEmbedderDownIsAMiss(t *testing.T) {
	e := newEnv(t, policyFor("a", exactAndSemantic))
	e.emb.err = errors.New("connection refused")
	h, p := e.lookup("a", ask("", "q"))
	if h != nil || p == nil {
		t.Fatalf("hit %v, pending %v; want a storable miss", h, p)
	}
	e.c.Store(context.Background(), p, response("a", "stop"), "mock-jp", "jp")
	requireHit(t, func() *cache.Hit { h, _ := e.lookup("a", ask("", "q")); return h }(), cache.KindExact, "a")
	if v := e.metric("tollgate_cache_errors_total", map[string]string{"op": "embed"}); v < 1 {
		t.Errorf("tollgate_cache_errors_total{op=embed} = %v, want >= 1", v)
	}
}

// A slow embedder costs at most the embed timeout; once its breaker opens,
// it isn't called at all.
func TestSlowEmbedderIsBoundedThenSkipped(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  semantic: true\n"))
	e.emb.delay = time.Second
	start := time.Now()
	for i := range 3 {
		e.lookup("a", ask("", "q"+string(rune('a'+i))))
	}
	if d := time.Since(start); d > 3*50*time.Millisecond+150*time.Millisecond {
		t.Fatalf("3 lookups took %v; each should stop at the 50ms timeout", d)
	}
	calls := e.emb.calls.Load()
	start = time.Now()
	e.lookup("a", ask("", "another"))
	if e.emb.calls.Load() != calls || time.Since(start) > 10*time.Millisecond {
		t.Error("the embedder was called again with its breaker open")
	}
}

// A tenant whose policy doesn't allow the embedder's region gets no
// semantic cache, and the embedder is never asked (decision 37): no
// blocked call, so the egress alarm stays at 0.
func TestEmbedderNotAllowedByPolicy(t *testing.T) {
	e := newEnv(t, "tenant: a\nresidency:\n  allowed_regions: [jp]\n"+exactAndSemantic)
	if h, p := e.lookup("a", ask("", "q")); h != nil || p == nil {
		t.Fatalf("hit %v, pending %v", h, p)
	}
	if e.emb.calls.Load() != 0 {
		t.Error("the embedder was called for a tenant whose policy doesn't allow it")
	}
	if v := e.metric("tollgate_policy_egress_blocked_total", nil); v != 0 {
		t.Errorf("tollgate_policy_egress_blocked_total = %v, want 0", v)
	}
}

// Redis down: a miss, never an error (decision 38).
func TestKVDownIsAMiss(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  exact: true\n"))
	pm := policy.NewMetrics(prometheus.NewRegistry())
	c := cache.New(cache.Options{KV: failingKV{}, Policies: e.store, PolicyMetrics: pm,
		Config: config.Cache{ExactTTL: time.Hour}})
	d := e.decision("a")
	h, p := c.Lookup(e.ctx(d), d, ask("", "q"))
	if h != nil || p == nil {
		t.Fatalf("hit %v, pending %v", h, p)
	}
	c.Store(context.Background(), p, response("x", "stop"), "mock-jp", "jp") // must not panic or block
}

// Only complete answers are stored.
func TestOnlyCompleteAnswersAreStored(t *testing.T) {
	e := newEnv(t, policyFor("a", "cache:\n  exact: true\n"))
	for _, fr := range []string{"tool_calls", "content_filter", ""} {
		_, p := e.lookup("a", ask("", fr))
		e.c.Store(context.Background(), p, response("x", fr), "mock-jp", "jp")
		if h, _ := e.lookup("a", ask("", fr)); h != nil {
			t.Errorf("finish_reason %q was stored", fr)
		}
	}
	_, p := e.lookup("a", ask("", "length"))
	e.c.Store(context.Background(), p, response("trunc", "length"), "mock-jp", "jp")
	if h, _ := e.lookup("a", ask("", "length")); h == nil {
		t.Error("a length-limited answer wasn't stored: the same request gets the same limit")
	}
}

func TestEntriesExpire(t *testing.T) {
	e := newEnv(t, policyFor("a", exactAndSemantic))
	e.answer("a", ask("", "q"), "mock-jp", "jp", "x")
	e.clk.Advance(time.Hour + time.Second)
	if h, _ := e.lookup("a", ask("", "q")); h != nil {
		t.Fatalf("expired %s entry served", h.Kind)
	}
}
