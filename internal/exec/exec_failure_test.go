package exec_test

// Stage 3 failure tests: retries, failover, the retry budget and circuit
// breakers (DESIGN.md §6.6). They run the executor against real mock
// servers, with a fake clock (no test sleeps for real) and a fixed jitter
// value, so every wait the executor chooses is exact and checkable.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// testResilience: 2 retries, backoff from 100ms, a budget too large to
// matter, and a breaker that opens after 4 calls with >= 50% failures, cools
// down for 30s and then lets 2 probes through.
func testResilience() config.Resilience {
	retries, on := 2, true
	return config.Resilience{
		MaxRetries:  &retries,
		BackoffBase: 100 * time.Millisecond,
		BackoffMax:  time.Second,
		RetryBudget: config.RetryBudget{Ratio: 1, MaxTokens: 1000},
		Breaker: config.Breaker{Enabled: &on, Window: 10 * time.Second, Buckets: 10,
			MinRequests: 4, FailureRate: 0.5, Cooldown: 30 * time.Second, HalfOpenProbes: 2},
	}
}

func withRetries(r config.Resilience, n int) config.Resilience {
	r.MaxRetries = &n
	return r
}

type env struct {
	ex    *exec.Executor
	clk   *clock.Fake
	mocks map[string]*mockllm.Server
}

// newEnv starts one mock per id and an executor serving model "m" from
// them, tried in the given order. Jitter is fixed at 0.5, so a backoff of
// base*2^n is always exactly half of that.
func newEnv(t *testing.T, res config.Resilience, ids ...string) *env {
	t.Helper()
	e := &env{clk: clock.NewFake(), mocks: map[string]*mockllm.Server{}}
	var targets []exec.Target
	for _, id := range ids {
		m := mockllm.New()
		srv := httptest.NewServer(m)
		t.Cleanup(srv.Close)
		e.mocks[id] = m
		targets = append(targets, exec.Target{Candidate: router.Candidate{ID: id},
			Provider: openaicompat.New(id, srv.URL, "", srv.Client())})
	}
	e.ex = exec.New(map[string]exec.Model{"m": {Strategy: config.StrategyOrdered, Targets: targets}},
		exec.Options{Resilience: res, Clock: e.clk, Rand: func() float64 { return 0.5 }})
	return e
}

func (e *env) calls(id string) int64 { return e.mocks[id].Stats().Requests }

func req() *openai.ChatRequest {
	return &openai.ChatRequest{Model: "m", Messages: []openai.Message{{Role: "user", Content: "hi"}}}
}

func (e *env) chat(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := e.ex.Chat(ctx, req())
	return err
}

func kindOf(err error) provider.Kind {
	var pErr *provider.Error
	if errors.As(err, &pErr) {
		return pErr.Kind
	}
	return 0
}

// 1. A 4xx means we built a bad request: sending it again gives the same
// answer, and it says nothing about the provider's health.
func TestClientErrorIsNeverRetriedAndNeverTripsBreaker(t *testing.T) {
	e := newEnv(t, testResilience(), "a")
	e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusBadRequest})

	for range 10 {
		if err := e.chat(t); kindOf(err) != provider.KindClient {
			t.Fatalf("err = %v, want a Client error", err)
		}
	}

	if got := e.calls("a"); got != 10 {
		t.Errorf("provider called %d times for 10 requests, want 10 (no retries)", got)
	}
	if got := e.ex.BreakerState("a"); got != "closed" {
		t.Errorf("breaker = %s after 10 client errors, want closed", got)
	}
	if s := e.clk.Sleeps(); len(s) != 0 {
		t.Errorf("executor waited %v, want no backoff at all", s)
	}
}

// 2. A 5xx may be momentary: retried max_retries times with growing,
// jittered waits, then the next candidate is tried.
func TestServerErrorIsRetriedThenFailsOver(t *testing.T) {
	e := newEnv(t, testResilience(), "a", "b")
	e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})

	if err := e.chat(t); err != nil {
		t.Fatalf("err = %v, want success from the second candidate", err)
	}

	if a, b := e.calls("a"), e.calls("b"); a != 3 || b != 1 {
		t.Errorf("calls a=%d b=%d, want a=3 (1 + 2 retries) and b=1", a, b)
	}
	// Full jitter with the random value fixed at 0.5: 0.5*100ms, then 0.5*200ms.
	if s := e.clk.Sleeps(); !slices.Equal(s, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond}) {
		t.Errorf("backoff waits = %v, want [50ms 100ms]", s)
	}
}

// 3. After the first content token the stream is committed: a failure then
// is never retried or failed over (ADR-0003).
func TestNoRetryOrFailoverAfterCommit(t *testing.T) {
	e := newEnv(t, testResilience(), "a", "b")
	e.mocks["a"].SetScenario(mockllm.Scenario{FailAfterChunks: mockllm.Chunks(1)})

	st, err := e.ex.Stream(context.Background(), req())
	if err != nil {
		t.Fatalf("Stream = %v, want it to commit on a's first token", err)
	}
	defer st.Close()
	text, err := drain(st)

	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want the mid-stream failure", err)
	}
	if text != "mock " {
		t.Errorf("content = %q, want only a's first chunk", text)
	}
	if a, b := e.calls("a"), e.calls("b"); a != 1 || b != 0 {
		t.Errorf("calls a=%d b=%d, want exactly one upstream attempt in total", a, b)
	}
}

// 3b. Before the first token nothing has reached the client, so a stream
// that dies there is failed over, and the client sees only b's answer.
func TestStreamFailureBeforeCommitFailsOver(t *testing.T) {
	e := newEnv(t, withRetries(testResilience(), 0), "a", "b")
	e.mocks["a"].SetScenario(mockllm.Scenario{FailAfterChunks: mockllm.Chunks(0)}) // role chunk, then dies

	st, err := e.ex.Stream(context.Background(), req())
	if err != nil {
		t.Fatalf("Stream = %v, want b's stream", err)
	}
	defer st.Close()
	text, err := drain(st)

	if !errors.Is(err, io.EOF) || text != "mock reply to: hi" {
		t.Errorf("got %q, %v; want b's complete answer", text, err)
	}
	if a, b := e.calls("a"), e.calls("b"); a != 1 || b != 1 {
		t.Errorf("calls a=%d b=%d, want 1 and 1", a, b)
	}
}

// 4. A retry is only worth it if it can finish in time. When the backoff
// alone would outlast the request's deadline, the executor stops at once.
func TestRetryWaitBeyondDeadlineGivesUp(t *testing.T) {
	res := withRetries(testResilience(), 3)
	res.BackoffBase, res.BackoffMax = 10*time.Second, 10*time.Second // jitter 0.5 → a 5s wait
	e := newEnv(t, res, "a")
	e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := e.ex.Chat(ctx, req())

	if kindOf(err) != provider.KindTimeout {
		t.Errorf("err = %v, want a Timeout error (the API answers 504)", err)
	}
	if got := e.calls("a"); got != 1 {
		t.Errorf("provider called %d times, want 1: the retry could not fit in the deadline", got)
	}
	if s := e.clk.Sleeps(); len(s) != 0 {
		t.Errorf("executor waited %v; it must not start a wait it can't finish", s)
	}
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Errorf("took %v, want an immediate answer, not one at the deadline", took)
	}
}

// 5. A provider asking us to come back later is honoured if the wait fits
// in the deadline; otherwise the next candidate is tried immediately.
func TestRetryAfter(t *testing.T) {
	t.Run("too long for the deadline: fail over without waiting", func(t *testing.T) {
		e := newEnv(t, testResilience(), "a", "b")
		e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusTooManyRequests, RetryAfter: "30"})

		if err := e.chat(t); err != nil { // 5s deadline
			t.Fatalf("err = %v, want success from b", err)
		}
		if a, b := e.calls("a"), e.calls("b"); a != 1 || b != 1 {
			t.Errorf("calls a=%d b=%d, want 1 and 1", a, b)
		}
		if s := e.clk.Sleeps(); len(s) != 0 {
			t.Errorf("executor waited %v, want no wait at all", s)
		}
	})
	t.Run("short enough: wait as asked, then retry", func(t *testing.T) {
		e := newEnv(t, withRetries(testResilience(), 1), "a", "b")
		e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusTooManyRequests, RetryAfter: "1"})

		if err := e.chat(t); err != nil {
			t.Fatalf("err = %v, want success from b", err)
		}
		if a := e.calls("a"); a != 2 {
			t.Errorf("a called %d times, want 2 (one retry after the requested wait)", a)
		}
		if s := e.clk.Sleeps(); !slices.Equal(s, []time.Duration{time.Second}) {
			t.Errorf("waits = %v, want exactly the 1s the provider asked for", s)
		}
	})
}

// openBreaker sends requests until a's breaker opens: with no retries and
// min_requests 4, four failed calls to a (each request then served by b).
func openBreaker(t *testing.T, e *env) {
	t.Helper()
	e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})
	for range 4 {
		if err := e.chat(t); err != nil {
			t.Fatalf("err = %v, want b to serve while a fails", err)
		}
	}
	if got := e.ex.BreakerState("a"); got != "open" {
		t.Fatalf("breaker = %s after 4 failures out of 4, want open", got)
	}
}

// 6. The breaker's whole cycle, on the fake clock.
func TestBreakerCycle(t *testing.T) {
	newOpen := func(t *testing.T) *env {
		e := newEnv(t, withRetries(testResilience(), 0), "a", "b")
		openBreaker(t, e)
		return e
	}

	t.Run("open: the provider is skipped with zero calls", func(t *testing.T) {
		e := newOpen(t)
		before := e.calls("a")
		for range 5 {
			if err := e.chat(t); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.calls("a") - before; got != 0 {
			t.Errorf("a called %d times while open, want 0", got)
		}
	})

	t.Run("after the cooldown, successful probes close it", func(t *testing.T) {
		e := newOpen(t)
		e.mocks["a"].SetScenario(mockllm.Scenario{}) // a has recovered
		e.clk.Advance(30 * time.Second)
		if got := e.ex.BreakerState("a"); got != "half_open" {
			t.Fatalf("breaker = %s after the cooldown, want half_open", got)
		}
		before := e.calls("a")
		for range 2 { // the 2 probes
			if err := e.chat(t); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.ex.BreakerState("a"); got != "closed" {
			t.Errorf("breaker = %s after 2 successful probes, want closed", got)
		}
		if err := e.chat(t); err != nil {
			t.Fatal(err)
		}
		if got := e.calls("a") - before; got != 3 {
			t.Errorf("a called %d times, want 3 (2 probes, then normal traffic)", got)
		}
	})

	t.Run("after the cooldown, a failed probe reopens it", func(t *testing.T) {
		e := newOpen(t) // a still failing
		e.clk.Advance(30 * time.Second)
		before := e.calls("a")
		if err := e.chat(t); err != nil { // the probe fails, b serves
			t.Fatal(err)
		}
		if got := e.ex.BreakerState("a"); got != "open" {
			t.Errorf("breaker = %s after a failed probe, want open again", got)
		}
		if err := e.chat(t); err != nil {
			t.Fatal(err)
		}
		if got := e.calls("a") - before; got != 1 {
			t.Errorf("a called %d times, want 1 (the probe), then skipped again", got)
		}
	})

	t.Run("half-open lets exactly half_open_probes through at once", func(t *testing.T) {
		e := newOpen(t)
		e.mocks["a"].SetScenario(mockllm.Scenario{LatencyMS: 200}) // slow, so the probes overlap
		e.clk.Advance(30 * time.Second)
		before := e.calls("a")

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if err := e.chat(t); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()

		if got := e.calls("a") - before; got != 2 {
			t.Errorf("a received %d of 5 concurrent requests while half-open, want exactly 2 probes", got)
		}
	})
}

// 7. When every candidate is open, the executor answers at once without
// calling anyone.
func TestAllBreakersOpenFailsFast(t *testing.T) {
	e := newEnv(t, withRetries(testResilience(), 0), "a", "b")
	for _, id := range []string{"a", "b"} {
		e.mocks[id].SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})
	}
	for range 4 {
		_ = e.chat(t) // each request fails on a, then on b
	}
	a, b := e.calls("a"), e.calls("b")

	start := time.Now()
	err := e.chat(t)
	took := time.Since(start)

	if !errors.Is(err, exec.ErrAllUnavailable) {
		t.Errorf("err = %v, want ErrAllUnavailable (the API answers 503)", err)
	}
	if e.calls("a") != a || e.calls("b") != b {
		t.Errorf("providers were called; want zero upstream calls when all are open")
	}
	if took > 20*time.Millisecond {
		t.Errorf("took %v, want a fast answer", took)
	}
}

// 8. Retries may add only a bounded amount of extra load: once the budget is
// spent, retryable errors are no longer retried.
func TestRetryBudgetExhausted(t *testing.T) {
	res := withRetries(testResilience(), 5)
	res.RetryBudget = config.RetryBudget{Ratio: 0, MaxTokens: 2} // 2 retries in total, never refilled
	off := false
	res.Breaker.Enabled = &off // keep the breaker out of this test
	e := newEnv(t, res, "a")
	e.mocks["a"].SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})

	for range 3 {
		_ = e.chat(t)
	}

	if got := e.calls("a"); got != 5 {
		t.Errorf("provider called %d times for 3 requests, want 5 (3 first attempts + the 2 budgeted retries)", got)
	}
}

// 9. The executor tries candidates in the router's order, not the file's.
func TestCheapestCandidateIsTriedFirst(t *testing.T) {
	var targets []exec.Target
	mocks := map[string]*mockllm.Server{}
	// Listed most expensive first, so only the router can put "cheap" first.
	for _, c := range []struct {
		id    string
		price config.MicroUSD
	}{{"pricey", 900_000}, {"mid", 500_000}, {"cheap", 100_000}} {
		id, price := c.id, c.price
		m := mockllm.New()
		srv := httptest.NewServer(m)
		t.Cleanup(srv.Close)
		mocks[id] = m
		targets = append(targets, exec.Target{
			Candidate: router.Candidate{ID: id, Price: config.Price{InputPerMTok: price, OutputPerMTok: price}},
			Provider:  openaicompat.New(id, srv.URL, "", srv.Client())})
	}
	ex := exec.New(map[string]exec.Model{"m": {Strategy: config.StrategyCheapest, Targets: targets}},
		exec.Options{Resilience: testResilience(), Clock: clock.NewFake()})

	if _, err := ex.Chat(context.Background(), req()); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]int64{"cheap": 1, "mid": 0, "pricey": 0} {
		if got := mocks[id].Stats().Requests; got != want {
			t.Errorf("%s called %d times, want %d", id, got, want)
		}
	}
}

func drain(st provider.Stream) (string, error) {
	var b strings.Builder
	for {
		c, err := st.Recv()
		if err != nil {
			return b.String(), err
		}
		for _, ch := range c.Choices {
			b.WriteString(ch.Delta.Content)
		}
	}
}
