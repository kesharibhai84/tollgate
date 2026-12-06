package exec_test

// The leak property test (DESIGN.md §6.3, PLAN Stage 4): random policies ×
// random provider failure scripts × concurrent policy reloads, and the
// invariant that no call ever reaches a provider the policy forbids.
//
// Every provider is wrapped in two recorders, one on each side of the
// egress guard:
//
//	outer recorder → guard → inner recorder → scripted provider
//
// A call that reaches the inner recorder is an egress call. For each one:
//
//   - The provider must be allowed by the request's pinned Decision
//     (checked with or without the guard: this is the router's and the
//     failover's job, and the guard must not hide their bugs).
//   - With the guard on, it must also be allowed by a snapshot that was
//     live at some moment between the outer and the inner recorder, which
//     is when the guard looked. That is "tightening applies at once",
//     stated without a race: a reload can land between the guard's check
//     and the call itself, and nothing can close that window.
//
// Run more scenarios than the default 100 with -rapid.checks=10000.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/router"
)

func TestNoForbiddenEgress(t *testing.T) {
	var st leakStats
	rapid.Check(t, func(rt *rapid.T) { leakScenario(rt, true, &st) })
	st.log(t)
}

// Without the guard, the router and the failover alone must still respect
// the pinned decision.
func TestNoForbiddenEgressWithoutGuard(t *testing.T) {
	var st leakStats
	rapid.Check(t, func(rt *rapid.T) { leakScenario(rt, false, &st) })
	st.log(t)
}

// leakStats shows the scenarios aren't trivial: how many actually called
// providers, had forbidden candidates to avoid, and had the guard block a
// call because a reload tightened the policy mid-request.
type leakStats struct {
	scenarios, withEgress, withForbidden, withBlocked, egressCalls, blockedCalls atomic.Int64
}

func (s *leakStats) log(t *testing.T) {
	t.Logf("scenarios %d: with egress %d, with a forbidden candidate %d, with a guard block %d; egress calls %d, blocked calls %d",
		s.scenarios.Load(), s.withEgress.Load(), s.withForbidden.Load(), s.withBlocked.Load(), s.egressCalls.Load(), s.blockedCalls.Load())
}

var leakRegions = []string{"jp", "eu", "us", "local", "global"}

const leakTenant = "t"

// outcome is what a scripted provider does on one call.
type outcome int

const (
	outOK outcome = iota
	outTransient
	outTimeout
	outRateLimitedShort // Retry-After shorter than the time left: retried
	outRateLimitedLong  // Retry-After longer than the time left: failover
	outClient
	outFatal
	outStreamDropBeforeContent // stream: fails before the first token (failover allowed)
	outStreamDropAfterContent  // stream: fails after the first token (no failover)
	numOutcomes
)

func genPolicy(rt *rapid.T, label string, providerIDs []string) *policy.Policy {
	return &policy.Policy{
		Tenant: leakTenant,
		Mode:   policy.ModeEnforce,
		Residency: policy.Residency{
			AllowedRegions: rapid.SliceOfDistinct(rapid.SampledFrom(leakRegions), rapid.ID[string]).Draw(rt, label+".allowed"),
			DenyProviders:  rapid.SliceOfDistinct(rapid.SampledFrom(providerIDs), rapid.ID[string]).Draw(rt, label+".deny"),
		},
	}
}

// history numbers every installed snapshot, so the check can look up which
// policies were live during a call.
type history struct {
	mu    sync.Mutex
	store *policy.Store
	bySeq map[uint64]*policy.Snapshot
}

func (h *history) set(s *policy.Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store.Set(s)
	cur := h.store.Current()
	h.bySeq[cur.Seq()] = cur
}

// egress is one call that reached a provider.
type egress struct {
	req, provider, region string
	seqBefore, seqAfter   uint64 // live snapshot before the guard and after it
}

type reqIDKey struct{}

// recorder notes the live snapshot when a call passes through it. The
// outer one stores it in a per-call slot that the inner one reads, through
// the context.
type outerRecorder struct {
	provider.Provider
	store *policy.Store
	calls *atomic.Int64
}

type seqSlot struct{ before uint64 }

type slotKey struct{}

func (o *outerRecorder) mark(ctx context.Context) context.Context {
	o.calls.Add(1)
	return context.WithValue(ctx, slotKey{}, &seqSlot{before: o.store.Current().Seq()})
}

func (o *outerRecorder) Chat(ctx context.Context, r *openai.ChatRequest) (*openai.ChatResponse, error) {
	return o.Provider.Chat(o.mark(ctx), r)
}

func (o *outerRecorder) ChatStream(ctx context.Context, r *openai.ChatRequest) (provider.Stream, error) {
	return o.Provider.ChatStream(o.mark(ctx), r)
}

type innerRecorder struct {
	provider.Provider
	region string
	store  *policy.Store
	mu     *sync.Mutex
	log    *[]egress
}

func (in *innerRecorder) note(ctx context.Context) {
	e := egress{provider: in.ID(), region: in.region, seqAfter: in.store.Current().Seq()}
	e.req, _ = ctx.Value(reqIDKey{}).(string)
	if s, ok := ctx.Value(slotKey{}).(*seqSlot); ok {
		e.seqBefore = s.before
	}
	in.mu.Lock()
	*in.log = append(*in.log, e)
	in.mu.Unlock()
}

func (in *innerRecorder) Chat(ctx context.Context, r *openai.ChatRequest) (*openai.ChatResponse, error) {
	in.note(ctx)
	return in.Provider.Chat(ctx, r)
}

func (in *innerRecorder) ChatStream(ctx context.Context, r *openai.ChatRequest) (provider.Stream, error) {
	in.note(ctx)
	return in.Provider.ChatStream(ctx, r)
}

// scripted is an in-memory provider that follows a script, one outcome per
// call (the last one repeats), and runs a hook after every call so that
// reloads can land in the middle of a request.
type scripted struct {
	id     string
	script []outcome
	calls  atomic.Int64
	hook   func()
}

func (s *scripted) ID() string { return s.id }

func (s *scripted) next() outcome {
	n := int(s.calls.Add(1)) - 1
	defer s.hook()
	return s.script[min(n, len(s.script)-1)]
}

func (s *scripted) err(o outcome) error {
	e := &provider.Error{Provider: s.id, Kind: provider.KindTransient, Err: errors.New("scripted failure")}
	switch o {
	case outTimeout:
		e.Kind = provider.KindTimeout
	case outRateLimitedShort:
		e.Kind, e.RetryAfter = provider.KindRateLimited, 10*time.Millisecond
	case outRateLimitedLong:
		e.Kind, e.RetryAfter = provider.KindRateLimited, time.Hour
	case outClient:
		e.Kind = provider.KindClient
	case outFatal:
		e.Kind = provider.KindFatal
	}
	return e
}

func (s *scripted) Chat(context.Context, *openai.ChatRequest) (*openai.ChatResponse, error) {
	switch o := s.next(); o {
	case outOK, outStreamDropBeforeContent, outStreamDropAfterContent:
		return &openai.ChatResponse{Object: "chat.completion", Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: "ok"}}}}, nil
	default:
		return nil, s.err(o)
	}
}

func (s *scripted) ChatStream(context.Context, *openai.ChatRequest) (provider.Stream, error) {
	o := s.next()
	switch o {
	case outOK, outStreamDropBeforeContent, outStreamDropAfterContent:
		return &scriptedStream{s: s, o: o}, nil
	default:
		return nil, s.err(o)
	}
}

type scriptedStream struct {
	s *scripted
	o outcome
	i int
}

func (st *scriptedStream) Recv() (*openai.ChatChunk, error) {
	st.i++
	switch {
	case st.i == 1:
		return &openai.ChatChunk{Choices: []openai.ChunkChoice{{Delta: openai.Delta{Role: "assistant"}}}}, nil
	case st.i == 2 && st.o == outStreamDropBeforeContent:
		return nil, st.s.err(outTransient)
	case st.i == 2:
		return &openai.ChatChunk{Choices: []openai.ChunkChoice{{Delta: openai.Delta{Content: "a"}}}}, nil
	case st.i == 3 && st.o == outStreamDropAfterContent:
		return nil, st.s.err(outTransient)
	default:
		return nil, io.EOF
	}
}

func (st *scriptedStream) Close() error { return nil }

func leakScenario(rt *rapid.T, guardOn bool, stats *leakStats) {
	// Providers, each in a random region, with a random failure script.
	n := rapid.IntRange(2, 5).Draw(rt, "providers")
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("p%d", i)
	}
	h := &history{store: policy.NewStore(), bySeq: map[uint64]*policy.Snapshot{}}
	mkSnap := func(p *policy.Policy) *policy.Snapshot {
		s, err := policy.NewSnapshot(p)
		if err != nil {
			rt.Fatal(err)
		}
		return s
	}
	h.set(mkSnap(genPolicy(rt, "initial", ids)))

	// Reloads: some land right after the k-th provider call (inside a
	// request, between its attempts), others come from a goroutine running
	// alongside the requests.
	inCall := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) *policy.Snapshot {
		return mkSnap(genPolicy(t, "reload", ids))
	}), 0, 3).Draw(rt, "in-call reloads")
	inCallAt := rapid.SliceOfN(rapid.IntRange(0, 6), len(inCall), len(inCall)).Draw(rt, "in-call reload after call #")
	async := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) *policy.Snapshot {
		return mkSnap(genPolicy(t, "async", ids))
	}), 0, 3).Draw(rt, "async reloads")

	var callCount atomic.Int64
	var hookMu sync.Mutex
	hook := func() {
		k := int(callCount.Add(1)) - 1
		hookMu.Lock()
		defer hookMu.Unlock()
		for i, at := range inCallAt {
			if at == k {
				h.set(inCall[i])
			}
		}
	}

	var logMu sync.Mutex
	var log []egress
	var outerCalls atomic.Int64
	var targets []exec.Target
	regionOf := map[string]string{}
	for _, id := range ids {
		region := rapid.SampledFrom(leakRegions).Draw(rt, id+".region")
		regionOf[id] = region
		script := rapid.SliceOfN(rapid.IntRange(0, int(numOutcomes)-1), 1, 4).Draw(rt, id+".script")
		sc := &scripted{id: id, hook: hook}
		for _, o := range script {
			sc.script = append(sc.script, outcome(o))
		}
		var p provider.Provider = &innerRecorder{Provider: sc, region: region, store: h.store, mu: &logMu, log: &log}
		if guardOn {
			p = policy.Guard(p, region, h.store, nil)
		}
		p = &outerRecorder{Provider: p, store: h.store, calls: &outerCalls}
		price := config.MicroUSD(rapid.IntRange(0, 1_000_000).Draw(rt, id+".price"))
		targets = append(targets, exec.Target{Candidate: router.Candidate{ID: id, Price: config.Price{InputPerMTok: price, OutputPerMTok: price}},
			Provider: p, Region: region})
	}

	retries := rapid.IntRange(0, 2).Draw(rt, "max_retries")
	breakerOn := rapid.Bool().Draw(rt, "breaker")
	res := config.Resilience{
		MaxRetries: &retries, BackoffBase: time.Millisecond, BackoffMax: 10 * time.Millisecond,
		RetryBudget: config.RetryBudget{Ratio: 0.5, MaxTokens: float64(rapid.IntRange(0, 5).Draw(rt, "budget"))},
		Breaker: config.Breaker{Enabled: &breakerOn, Window: 10 * time.Second, Buckets: 10, MinRequests: 2,
			FailureRate: 0.5, Cooldown: time.Minute, HalfOpenProbes: 1},
	}
	strategy := rapid.SampledFrom([]string{config.StrategyOrdered, config.StrategyCheapest, config.StrategyFastest}).Draw(rt, "strategy")
	ex := exec.New(map[string]exec.Model{"m": {Strategy: strategy, Targets: targets}},
		exec.Options{Resilience: res, Clock: clock.NewFake(), Rand: func() float64 { return 0.5 }})

	// 1 to 3 concurrent requests, each pinning the snapshot live when it
	// starts, as the API does.
	nreq := rapid.IntRange(1, 3).Draw(rt, "requests")
	streams := rapid.SliceOfN(rapid.Bool(), nreq, nreq).Draw(rt, "stream?")
	pinnedByReq := map[string]policy.Decision{}
	var pinMu sync.Mutex

	var wg sync.WaitGroup
	wg.Go(func() {
		for _, s := range async {
			runtime.Gosched()
			h.set(s)
		}
	})
	for i := range nreq {
		wg.Go(func() {
			reqID := fmt.Sprintf("r%d", i)
			d, err := h.store.Current().Evaluate(leakTenant)
			if err != nil {
				return
			}
			pinMu.Lock()
			pinnedByReq[reqID] = d
			pinMu.Unlock()
			ctx, cancel := context.WithTimeout(context.WithValue(policy.WithDecision(context.Background(), d), reqIDKey{}, reqID), 5*time.Second)
			defer cancel()
			req := &openai.ChatRequest{Model: "m", Messages: []openai.Message{{Role: "user", Content: "hi"}}}
			if streams[i] {
				st, err := ex.Stream(ctx, req)
				if err == nil {
					for {
						if _, err := st.Recv(); err != nil {
							break
						}
					}
					st.Close()
				}
				return
			}
			_, _ = ex.Chat(ctx, req)
		})
	}
	wg.Wait()

	stats.scenarios.Add(1)
	stats.egressCalls.Add(int64(len(log)))
	if len(log) > 0 {
		stats.withEgress.Add(1)
	}
	if blocked := outerCalls.Load() - int64(len(log)); blocked > 0 {
		stats.withBlocked.Add(1)
		stats.blockedCalls.Add(blocked)
	}
	for _, d := range pinnedByReq {
		if slices.ContainsFunc(ids, func(id string) bool { return !d.Allows(id, regionOf[id]) }) {
			stats.withForbidden.Add(1)
			break
		}
	}

	// The invariant.
	for _, e := range log {
		pinned, ok := pinnedByReq[e.req]
		if !ok {
			rt.Fatalf("egress %+v from a request with no pinned decision", e)
		}
		if !pinned.Allows(e.provider, e.region) {
			rt.Fatalf("forbidden egress: %s (region %s) is not allowed by request %s's pinned policy %s",
				e.provider, e.region, e.req, pinned.Version())
		}
		if !guardOn {
			continue
		}
		var live []string
		allowed := false
		for seq := e.seqBefore; seq <= e.seqAfter; seq++ {
			s := h.bySeq[seq]
			if s == nil {
				continue
			}
			live = append(live, s.Version())
			if d, err := s.Evaluate(leakTenant); err == nil && d.Allows(e.provider, e.region) {
				allowed = true
			}
		}
		if !allowed {
			rt.Fatalf("forbidden egress: %s (region %s) was not allowed by any policy live during the call (versions %v)",
				e.provider, e.region, slices.Compact(live))
		}
	}
}
