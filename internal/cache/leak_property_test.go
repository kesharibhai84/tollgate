package cache_test

// The Stage 4 leak property extended to the cache paths (DESIGN.md §6.3,
// decision 40): random tenant policies × random cache contents ×
// concurrent policy reloads. Two invariants:
//
//  1. A served entry was produced by a provider and region allowed by the
//     request's pinned Decision and by a snapshot live at some moment
//     during the lookup, and it belongs to the request's tenant.
//  2. A call to the embedder (an egress: the prompt reaches a model) is
//     allowed by the pinned Decision and, with the guard on, by a snapshot
//     live between the outer and inner recorder, as in internal/exec.
//
// Run more scenarios with -rapid.checks=10000.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"pgregory.net/rapid"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

func TestCacheNeverServesForbiddenEntries(t *testing.T) {
	var st cacheLeakStats
	rapid.Check(t, func(rt *rapid.T) { cacheLeakScenario(rt, true, &st) })
	st.log(t)
}

func TestCacheNeverServesForbiddenEntriesWithoutGuard(t *testing.T) {
	var st cacheLeakStats
	rapid.Check(t, func(rt *rapid.T) { cacheLeakScenario(rt, false, &st) })
	st.log(t)
}

type cacheLeakStats struct {
	scenarios, lookups, hits, semanticHits, withSkippedEntry, embedCalls, embedBlocked atomic.Int64
}

func (s *cacheLeakStats) log(t *testing.T) {
	t.Logf("scenarios %d: lookups %d, hits %d (semantic %d), scenarios with an entry skipped by policy %d; embedder calls %d, blocked by the guard %d",
		s.scenarios.Load(), s.lookups.Load(), s.hits.Load(), s.semanticHits.Load(), s.withSkippedEntry.Load(), s.embedCalls.Load(), s.embedBlocked.Load())
}

var (
	cacheRegions = []string{"jp", "eu", "us", "local"}
	cacheTenants = []string{"t1", "t2"}
	// The questions and their angles: q0 and q1 are within the threshold
	// of each other (5°), the others aren't.
	questions = map[string]float64{"q0": 0, "q1": 5, "q2": 40, "q3": 90}
)

func unitAt(deg float64) []float32 {
	r := deg * math.Pi / 180
	return []float32{float32(math.Cos(r)), float32(math.Sin(r))}
}

func genTenantPolicy(rt *rapid.T, label, tenant string, ids []string) *policy.Policy {
	return &policy.Policy{
		Tenant: tenant,
		Residency: policy.Residency{
			AllowedRegions: rapid.SliceOfDistinct(rapid.SampledFrom(cacheRegions), rapid.ID[string]).Draw(rt, label+".allowed"),
			DenyProviders:  rapid.SliceOfDistinct(rapid.SampledFrom(ids), rapid.ID[string]).Draw(rt, label+".deny"),
		},
		Cache: &policy.Cache{Exact: rapid.Bool().Draw(rt, label+".exact"), Semantic: rapid.Bool().Draw(rt, label+".semantic")},
	}
}

type snapHistory struct {
	mu    sync.Mutex
	store *policy.Store
	bySeq map[uint64]*policy.Snapshot
}

func (h *snapHistory) set(s *policy.Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store.Set(s)
	cur := h.store.Current()
	h.bySeq[cur.Seq()] = cur
}

func (h *snapHistory) seq() uint64 { return h.store.Current().Seq() }

// allowedLive reports whether some snapshot live in [from, to] allows the
// provider for tenant.
func (h *snapHistory) allowedLive(tenant, id, region string, from, to uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for seq := from; seq <= to; seq++ {
		if s := h.bySeq[seq]; s != nil {
			if d, err := s.Evaluate(tenant); err == nil && d.Allows(id, region) {
				return true
			}
		}
	}
	return false
}

// embedCall is one call that reached the embedder.
type embedCall struct {
	tenant              string
	pinned              policy.Decision
	seqBefore, seqAfter uint64
}

type embedSlot struct{ before uint64 }
type embedSlotKey struct{}

// outerEmbed notes the live snapshot before the guard and runs the reload
// hook, so a reload can land between the cache's policy check and the
// guard's.
type outerEmbed struct {
	provider.Embedder
	h     *snapHistory
	hook  func()
	calls *atomic.Int64
}

func (o *outerEmbed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	o.calls.Add(1)
	ctx = context.WithValue(ctx, embedSlotKey{}, &embedSlot{before: o.h.seq()})
	o.hook()
	return o.Embedder.Embed(ctx, texts)
}

// innerEmbed is the egress: it records the call and answers.
type innerEmbed struct {
	h   *snapHistory
	mu  *sync.Mutex
	log *[]embedCall
}

func (*innerEmbed) ID() string { return "embed" }

func (in *innerEmbed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	d, _ := policy.DecisionFrom(ctx)
	c := embedCall{tenant: d.Tenant(), pinned: d, seqAfter: in.h.seq()}
	if s, ok := ctx.Value(embedSlotKey{}).(*embedSlot); ok {
		c.seqBefore = s.before
	}
	in.mu.Lock()
	*in.log = append(*in.log, c)
	in.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = unitAt(questions[t])
	}
	return out, nil
}

// hookedVectors runs the reload hook after each lookup, so a reload can
// land between fetching candidates and serving one.
type hookedVectors struct {
	cache.Vectors
	hook func()
}

func (v hookedVectors) Nearest(ctx context.Context, tenant string, scope []byte, q []float32, k int) ([]cache.Match, error) {
	ms, err := v.Vectors.Nearest(ctx, tenant, scope, q, k)
	v.hook()
	return ms, err
}

func reqFor(q string) *openai.ChatRequest {
	zero := 0.0
	return &openai.ChatRequest{Model: "m", Temperature: &zero, Messages: []openai.Message{{Role: "user", Content: q}}}
}

func cacheLeakScenario(rt *rapid.T, guardOn bool, stats *cacheLeakStats) {
	n := rapid.IntRange(2, 4).Draw(rt, "providers")
	ids := make([]string, n)
	regionOf := map[string]string{}
	for i := range ids {
		ids[i] = fmt.Sprintf("p%d", i)
		regionOf[ids[i]] = rapid.SampledFrom(cacheRegions).Draw(rt, ids[i]+".region")
	}
	embedRegion := rapid.SampledFrom(cacheRegions).Draw(rt, "embedder.region")
	h := &snapHistory{store: policy.NewStore(), bySeq: map[uint64]*policy.Snapshot{}}
	mkSnap := func(t *rapid.T, label string) *policy.Snapshot {
		var ps []*policy.Policy
		for _, ten := range cacheTenants {
			ps = append(ps, genTenantPolicy(t, label+"."+ten, ten, ids))
		}
		s, err := policy.NewSnapshot(ps...)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	h.set(mkSnap(rt, "initial"))

	inCall := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) *policy.Snapshot { return mkSnap(t, "reload") }), 0, 3).Draw(rt, "in-call reloads")
	inCallAt := rapid.SliceOfN(rapid.IntRange(0, 6), len(inCall), len(inCall)).Draw(rt, "in-call reload at hook #")
	async := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) *policy.Snapshot { return mkSnap(t, "async") }), 0, 3).Draw(rt, "async reloads")
	var hookCount atomic.Int64
	var hookMu sync.Mutex
	hook := func() {
		k := int(hookCount.Add(1)) - 1
		hookMu.Lock()
		defer hookMu.Unlock()
		for i, at := range inCallAt {
			if at == k {
				h.set(inCall[i])
			}
		}
	}

	// Random cache contents, written straight into the stores whatever the
	// policy says: entries from any provider, for either tenant.
	kv, vecs := cache.NewMemoryKV(nil), cache.NewMemoryVectors(nil)
	entries := rapid.IntRange(0, 6).Draw(rt, "entries")
	for i := range entries {
		ten := rapid.SampledFrom(cacheTenants).Draw(rt, fmt.Sprintf("e%d.tenant", i))
		q := rapid.SampledFrom([]string{"q0", "q1", "q2", "q3"}).Draw(rt, fmt.Sprintf("e%d.question", i))
		id := rapid.SampledFrom(ids).Draw(rt, fmt.Sprintf("e%d.provider", i))
		e := cache.Entry{Provider: id, Region: regionOf[id], Created: time.Unix(0, 0),
			Response: &openai.ChatResponse{Object: "chat.completion", Choices: []openai.Choice{{
				Message: openai.Message{Role: "assistant", Content: ten + "|" + id}, FinishReason: "stop"}}}}
		b, _ := json.Marshal(e)
		req := reqFor(q)
		_ = kv.Set(context.Background(), cache.ExactKey(ten, req), b, time.Hour)
		_ = vecs.Insert(context.Background(), ten, cache.Scope(req), unitAt(questions[q]), e, time.Hour)
	}

	var logMu sync.Mutex
	var log []embedCall
	var outerCalls atomic.Int64
	var emb provider.Embedder = &innerEmbed{h: h, mu: &logMu, log: &log}
	if guardOn {
		emb = policy.GuardEmbedder(emb, embedRegion, h.store, nil)
	}
	emb = &outerEmbed{Embedder: emb, h: h, hook: hook, calls: &outerCalls}
	reg := prometheus.NewRegistry()
	c := cache.New(cache.Options{KV: kv, Vectors: hookedVectors{Vectors: vecs, hook: hook}, Embedder: emb, EmbedderRegion: embedRegion,
		Policies: h.store, Metrics: cache.NewMetrics(reg),
		Config: config.Cache{ExactTTL: time.Hour, SemanticTTL: time.Hour, SemanticThreshold: 0.95,
			EmbedTimeout: time.Second, LookupTimeout: time.Second}})

	type served struct {
		tenant              string
		pinned              policy.Decision
		hit                 *cache.Hit
		seqBefore, seqAfter uint64
	}
	nreq := rapid.IntRange(1, 4).Draw(rt, "requests")
	reqTenants := rapid.SliceOfN(rapid.SampledFrom(cacheTenants), nreq, nreq).Draw(rt, "request tenants")
	reqQs := rapid.SliceOfN(rapid.SampledFrom([]string{"q0", "q1", "q2", "q3"}), nreq, nreq).Draw(rt, "request questions")
	var srvMu sync.Mutex
	var hits []served
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, s := range async {
			runtime.Gosched()
			h.set(s)
		}
	})
	for i := range nreq {
		wg.Go(func() {
			d, err := h.store.Current().Evaluate(reqTenants[i])
			if err != nil {
				return
			}
			ctx := policy.WithDecision(context.Background(), d)
			before := h.seq()
			hit, _ := c.Lookup(ctx, d, reqFor(reqQs[i]))
			after := h.seq()
			stats.lookups.Add(1)
			if hit != nil {
				srvMu.Lock()
				hits = append(hits, served{tenant: reqTenants[i], pinned: d, hit: hit, seqBefore: before, seqAfter: after})
				srvMu.Unlock()
			}
		})
	}
	wg.Wait()

	stats.scenarios.Add(1)
	stats.hits.Add(int64(len(hits)))
	stats.embedCalls.Add(int64(len(log)))
	if blocked := outerCalls.Load() - int64(len(log)); blocked > 0 {
		stats.embedBlocked.Add(blocked)
	}
	if counterSum(rt, reg, "tollgate_cache_policy_skips_total") > 0 {
		stats.withSkippedEntry.Add(1)
	}

	// Invariant 1: served entries.
	for _, s := range hits {
		if s.hit.Kind == cache.KindSemantic {
			stats.semanticHits.Add(1)
		}
		e := s.hit.Entry
		owner, _, _ := strings.Cut(e.Response.Choices[0].Message.Content, "|")
		if owner != s.tenant {
			rt.Fatalf("tenant %s was served tenant %s's entry", s.tenant, owner)
		}
		if !s.pinned.Allows(e.Provider, e.Region) {
			rt.Fatalf("served an entry from %s (%s), which tenant %s's pinned policy %s forbids", e.Provider, e.Region, s.tenant, s.pinned.Version())
		}
		if !h.allowedLive(s.tenant, e.Provider, e.Region, s.seqBefore, s.seqAfter) {
			rt.Fatalf("served an entry from %s (%s), which no policy live during the lookup allowed", e.Provider, e.Region)
		}
	}
	// Invariant 2: embedder egress.
	for _, e := range log {
		if !e.pinned.Allows("embed", embedRegion) {
			rt.Fatalf("embedder (%s) called for tenant %s, whose pinned policy %s forbids it", embedRegion, e.tenant, e.pinned.Version())
		}
		if guardOn && !h.allowedLive(e.tenant, "embed", embedRegion, e.seqBefore, e.seqAfter) {
			rt.Fatalf("embedder (%s) called for tenant %s with no live policy allowing it during the guard's check", embedRegion, e.tenant)
		}
	}
}

func counterSum(rt *rapid.T, reg *prometheus.Registry, name string) float64 {
	mfs, err := reg.Gather()
	if err != nil {
		rt.Fatal(err)
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() == name {
			for _, m := range mf.GetMetric() {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}
