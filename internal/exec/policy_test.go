package exec_test

// Stage 4: the executor and the tenant policy (DESIGN.md §6.3). The
// executor routes only to candidates the request's pinned Decision allows,
// refuses to run without a Decision, and treats a call refused by the
// egress guard like an open breaker (decision 21).

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// testRegion is the region of every provider in the Stage 3 tests, and
// allowAll's decision allows it.
const testRegion = "test"

func snapshot(t testing.TB, yml string) *policy.Snapshot {
	t.Helper()
	p, err := policy.Parse(strings.NewReader(yml))
	if err != nil {
		t.Fatal(err)
	}
	s, err := policy.NewSnapshot(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func decisionFor(t testing.TB, yml string) context.Context {
	t.Helper()
	d, err := snapshot(t, yml).Evaluate("t")
	if err != nil {
		t.Fatal(err)
	}
	return policy.WithDecision(context.Background(), d)
}

// allowAll is a request context whose decision allows the test region.
func allowAll() context.Context {
	s, err := policy.NewSnapshot(&policy.Policy{Tenant: "t", Residency: policy.Residency{AllowedRegions: []string{testRegion}}})
	if err != nil {
		panic(err)
	}
	d, _ := s.Evaluate("t")
	return policy.WithDecision(context.Background(), d)
}

// regionEnv serves model "m" from mocks in the given regions, in order:
// mock "jp" is in region jp, and so on. With a store, every provider is
// wrapped in the egress guard, like in the gateway.
type regionEnv struct {
	ex    *exec.Executor
	mocks map[string]*mockllm.Server
}

func newRegionEnv(t *testing.T, res config.Resilience, store *policy.Store, hook func(id string), regions ...string) *regionEnv {
	t.Helper()
	e := &regionEnv{mocks: map[string]*mockllm.Server{}}
	var targets []exec.Target
	for _, r := range regions {
		m := mockllm.New()
		srv := httptest.NewServer(m)
		t.Cleanup(srv.Close)
		e.mocks[r] = m
		var p provider.Provider = openaicompat.New(r, srv.URL, "", srv.Client())
		if hook != nil {
			p = &hooked{Provider: p, after: hook}
		}
		if store != nil {
			p = policy.Guard(p, r, store, nil)
		}
		targets = append(targets, exec.Target{Candidate: router.Candidate{ID: r}, Region: r, Provider: p})
	}
	e.ex = exec.New(map[string]exec.Model{"m": {Strategy: config.StrategyOrdered, Targets: targets}},
		exec.Options{Resilience: res, Clock: clock.NewFake(), Rand: func() float64 { return 0.5 }})
	return e
}

func (e *regionEnv) calls(id string) int64 { return e.mocks[id].Stats().Requests }

// hooked runs after once a call to the provider has returned.
type hooked struct {
	provider.Provider
	after func(id string)
}

func (h *hooked) Chat(ctx context.Context, r *openai.ChatRequest) (*openai.ChatResponse, error) {
	defer h.after(h.ID())
	return h.Provider.Chat(ctx, r)
}

const jpEU = "tenant: t\nresidency:\n  allowed_regions: [jp, eu]\n"

func TestNoDecisionIsRefused(t *testing.T) {
	e := newRegionEnv(t, testResilience(), nil, nil, "jp")
	for name, call := range map[string]func() error{
		"chat":   func() error { _, err := e.ex.Chat(context.Background(), req()); return err },
		"stream": func() error { _, err := e.ex.Stream(context.Background(), req()); return err },
	} {
		if err := call(); !errors.Is(err, policy.ErrNoDecision) {
			t.Errorf("%s: err = %v, want ErrNoDecision", name, err)
		}
	}
	if n := e.calls("jp"); n != 0 {
		t.Errorf("%d upstream calls without a decision, want 0", n)
	}
}

// The first candidate is in a region the policy doesn't allow: it is never
// called, not even tried first.
func TestOnlyAllowedCandidatesAreRouted(t *testing.T) {
	e := newRegionEnv(t, testResilience(), nil, nil, "us", "eu")
	tr := &exec.Trace{}
	ctx := exec.WithTrace(decisionFor(t, jpEU), tr)
	if _, err := e.ex.Chat(ctx, req()); err != nil {
		t.Fatal(err)
	}
	if e.calls("us") != 0 || e.calls("eu") != 1 {
		t.Errorf("calls us=%d eu=%d, want 0 and 1", e.calls("us"), e.calls("eu"))
	}
	if tr.Provider != "eu" || tr.Region != "eu" || tr.Attempts != 1 {
		t.Errorf("trace = %+v, want eu/eu/1", *tr)
	}
}

// Failover stays inside the allowed set: the allowed provider fails, and
// the forbidden one is still not called.
func TestFailoverNeverLeavesAllowedSet(t *testing.T) {
	e := newRegionEnv(t, withRetries(testResilience(), 0), nil, nil, "jp", "us")
	e.mocks["jp"].SetScenario(mockllm.Scenario{Status: 500})
	if err := chatWith(e.ex, decisionFor(t, jpEU)); kindOf(err) != provider.KindTransient {
		t.Fatalf("err = %v, want the allowed provider's error", err)
	}
	if n := e.calls("us"); n != 0 {
		t.Errorf("forbidden provider called %d times during failover", n)
	}
}

func TestNothingAllowedIsDenied(t *testing.T) {
	e := newRegionEnv(t, testResilience(), nil, nil, "us")
	if err := chatWith(e.ex, decisionFor(t, jpEU)); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("err = %v, want ErrDenied", err)
	}
	if n := e.calls("us"); n != 0 {
		t.Errorf("%d upstream calls, want 0", n)
	}
}

// Record mode routes to every candidate; the guard only counts.
func TestRecordModeRoutesEverywhere(t *testing.T) {
	e := newRegionEnv(t, testResilience(), nil, nil, "us")
	if err := chatWith(e.ex, decisionFor(t, "tenant: t\nmode: record\nresidency:\n  allowed_regions: [jp]\n")); err != nil {
		t.Fatal(err)
	}
	if n := e.calls("us"); n != 1 {
		t.Errorf("%d calls in record mode, want 1", n)
	}
}

// PLAN Stage 4: a request is retrying on provider jp, and a policy reload
// removes jp. The next attempt is blocked by the guard: jp gets no second
// call, the request fails over to eu, and the blocked attempt isn't
// counted as an upstream call.
func TestTighteningReloadMidRequest(t *testing.T) {
	store := policy.NewStore()
	store.Set(snapshot(t, jpEU))
	reloaded := false
	e := newRegionEnv(t, testResilience(), store, func(id string) {
		if id == "jp" && !reloaded {
			reloaded = true
			store.Set(snapshot(t, "tenant: t\nresidency:\n  allowed_regions: [eu]\n"))
		}
	}, "jp", "eu")
	e.mocks["jp"].SetScenario(mockllm.Scenario{Status: 500}) // retryable: the executor would retry jp

	tr := &exec.Trace{}
	ctx := exec.WithTrace(decisionFor(t, jpEU), tr) // pinned: jp still allowed
	if _, err := e.ex.Chat(ctx, req()); err != nil {
		t.Fatalf("err = %v, want failover to eu", err)
	}
	if e.calls("jp") != 1 || e.calls("eu") != 1 {
		t.Errorf("calls jp=%d eu=%d, want 1 and 1", e.calls("jp"), e.calls("eu"))
	}
	if tr.Provider != "eu" || tr.Attempts != 2 {
		t.Errorf("trace = %+v, want provider eu after 2 upstream calls", *tr)
	}
}

// If the tightening leaves nothing, the request is refused as denied.
func TestTighteningReloadLeavingNothingIsDenied(t *testing.T) {
	store := policy.NewStore()
	store.Set(snapshot(t, jpEU))
	e := newRegionEnv(t, testResilience(), store, func(string) {
		store.Set(snapshot(t, "tenant: t\nresidency:\n  allowed_regions: []\n"))
	}, "jp")
	e.mocks["jp"].SetScenario(mockllm.Scenario{Status: 500})
	if err := chatWith(e.ex, decisionFor(t, jpEU)); !errors.Is(err, policy.ErrEgressBlocked) {
		t.Fatalf("err = %v, want ErrEgressBlocked", err)
	}
	if n := e.calls("jp"); n != 1 {
		t.Errorf("jp called %d times, want 1", n)
	}
}

func chatWith(ex *exec.Executor, ctx context.Context) error {
	_, err := ex.Chat(ctx, req())
	return err
}

// A budget reservation must assume the most expensive provider the policy
// allows (decision 24), and only those: a forbidden provider's price is
// irrelevant, since it will never be called.
func TestMaxPriceOfAllowedCandidates(t *testing.T) {
	price := func(in, out config.MicroUSD) config.Price { return config.Price{InputPerMTok: in, OutputPerMTok: out} }
	ex := exec.New(map[string]exec.Model{"m": {Strategy: config.StrategyOrdered, Targets: []exec.Target{
		{Candidate: router.Candidate{ID: "jp", Price: price(100, 900)}, Region: "jp"},
		{Candidate: router.Candidate{ID: "eu", Price: price(300, 200)}, Region: "eu"},
		{Candidate: router.Candidate{ID: "us", Price: price(9999, 9999)}, Region: "us"}, // forbidden
	}}}, exec.Options{Resilience: testResilience()})
	d, _ := snapshot(t, jpEU).Evaluate("t")
	if got := ex.MaxPrice("m", d); got != price(300, 900) {
		t.Errorf("MaxPrice = %+v, want the highest allowed input (300) and output (900) prices", got)
	}
	if got := ex.Price("us"); got != price(9999, 9999) {
		t.Errorf("Price(us) = %+v", got)
	}
}
