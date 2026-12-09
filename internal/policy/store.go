package policy

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// Store holds the live snapshot. Reading it is one atomic load, so every
// request and every guarded call can afford to look at it.
type Store struct {
	cur  atomic.Pointer[Snapshot]
	next atomic.Uint64
}

func NewStore() *Store { return &Store{} }

// Current returns the live snapshot, or nil if no valid policy was ever
// loaded (the gateway is then not ready and refuses requests).
func (st *Store) Current() *Snapshot { return st.cur.Load() }

// Set installs a copy of s as the live snapshot, numbered in install order.
func (st *Store) Set(s *Snapshot) {
	cp := *s
	cp.seq = st.next.Add(1)
	st.cur.Store(&cp)
}

// Metrics are the policy metrics. A nil *Metrics records nothing.
type Metrics struct {
	reloadFailed prometheus.Gauge
	blocked      *prometheus.CounterVec
	wouldDeny    *prometheus.CounterVec
	denials      *prometheus.CounterVec
}

// NewMetrics registers the metrics on reg; nil reg: no metrics.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		return nil
	}
	m := &Metrics{
		reloadFailed: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tollgate_policy_reload_failed",
			Help: "1 if the last policy load failed (the last known good snapshot stays live), else 0.",
		}),
		blocked: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_policy_egress_blocked_total",
			Help: "Calls the egress guard refused. Should stay 0: anything else is a reload mid-request or a bug.",
		}, []string{"provider"}),
		wouldDeny: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_policy_would_deny_total",
			Help: "Calls allowed only because the tenant's policy is in record mode.",
		}, []string{"provider"}),
		denials: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_policy_denials_total",
			Help: "Requests refused by policy, by reason.",
		}, []string{"reason"}),
	}
	reg.MustRegister(m.reloadFailed, m.blocked, m.wouldDeny, m.denials)
	return m
}

// Denied counts a request refused by policy; reason is a fixed word such as
// "no_policy" or "no_allowed_provider", never client input.
func (m *Metrics) Denied(reason string) {
	if m != nil {
		m.denials.WithLabelValues(reason).Inc()
	}
}

func (m *Metrics) setReloadFailed(failed bool) {
	if m != nil {
		v := 0.0
		if failed {
			v = 1
		}
		m.reloadFailed.Set(v)
	}
}

func (m *Metrics) egressBlocked(id string) {
	if m != nil {
		m.blocked.WithLabelValues(id).Inc()
	}
}

func (m *Metrics) recordOnly(id string) {
	if m != nil {
		m.wouldDeny.WithLabelValues(id).Inc()
	}
}

// Reloader loads the policy directory into a Store, and reloads it when it
// changes. An invalid directory never replaces a valid snapshot (decision 2).
type Reloader struct {
	dir   string
	store *Store
	m     *Metrics
	log   *slog.Logger

	mu       sync.Mutex
	lastGood [32]byte // fingerprint of the live snapshot's files
	lastBad  [32]byte // fingerprint of the last invalid files, to log each problem once
}

func NewReloader(dir string, st *Store, m *Metrics, log *slog.Logger) *Reloader {
	return &Reloader{dir: dir, store: st, m: m, log: log}
}

// Reload reads the directory and installs it if it changed and is valid.
func (r *Reloader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	files, err := readDir(r.dir)
	if err != nil {
		return r.failed(err, [32]byte{})
	}
	fp := fingerprint(files)
	if fp == r.lastGood && r.store.Current() != nil {
		r.m.setReloadFailed(false) // e.g. a bad edit was reverted
		return nil
	}
	s, err := build(r.dir, files)
	if err != nil {
		return r.failed(err, fp)
	}
	r.store.Set(s)
	r.lastGood = fp
	r.m.setReloadFailed(false)
	r.log.Info("policy loaded", "dir", r.dir, "version", s.Version())
	return nil
}

func (r *Reloader) failed(err error, fp [32]byte) error {
	r.m.setReloadFailed(true)
	if fp != r.lastBad || fp == ([32]byte{}) {
		r.lastBad = fp
		live := "none: requests are refused"
		if s := r.store.Current(); s != nil {
			live = s.Version() + " (last known good)"
		}
		r.log.Error("policy load failed", "dir", r.dir, "live_version", live, "err", err)
	}
	return fmt.Errorf("load policy: %w", err)
}

// Run reloads every interval, and whenever trigger receives (SIGHUP),
// until ctx ends.
func (r *Reloader) Run(ctx context.Context, interval time.Duration, trigger <-chan os.Signal) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-trigger:
		}
		_ = r.Reload() // failures are logged and counted in Reload
	}
}

// Guard wraps p so that every call is checked against the request's pinned
// Decision and against the live snapshot (DESIGN.md §6.3): a provider must
// be allowed by both. Tightening a policy therefore applies at once, even
// to retries of requests in flight; loosening applies to new requests only.
func Guard(p provider.Provider, region string, st *Store, m *Metrics) provider.Provider {
	return &guard{inner: p, region: region, store: st, m: m}
}

type guard struct {
	inner  provider.Provider
	region string
	store  *Store
	m      *Metrics
}

func (g *guard) ID() string { return g.inner.ID() }

func (g *guard) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	if err := g.check(ctx); err != nil {
		return nil, err
	}
	return g.inner.Chat(ctx, req)
}

func (g *guard) ChatStream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	if err := g.check(ctx); err != nil {
		return nil, err
	}
	return g.inner.ChatStream(ctx, req)
}

func (g *guard) check(ctx context.Context) error {
	return checkEgress(ctx, g.store, g.m, g.inner.ID(), g.region)
}

// GuardEmbedder is Guard for an embedding model: computing an embedding
// sends the prompt to a model, so it is a data flow under the policy like
// any other (DESIGN.md §6.3, decision 37).
func GuardEmbedder(e provider.Embedder, region string, st *Store, m *Metrics) provider.Embedder {
	return &embedGuard{inner: e, region: region, store: st, m: m}
}

type embedGuard struct {
	inner  provider.Embedder
	region string
	store  *Store
	m      *Metrics
}

func (g *embedGuard) ID() string { return g.inner.ID() }

func (g *embedGuard) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := checkEgress(ctx, g.store, g.m, g.inner.ID(), g.region); err != nil {
		return nil, err
	}
	return g.inner.Embed(ctx, texts)
}

func checkEgress(ctx context.Context, st *Store, m *Metrics, id, region string) error {
	pinned, ok := DecisionFrom(ctx)
	if !ok {
		m.egressBlocked(id)
		return fmt.Errorf("%w: %w (provider %s)", ErrEgressBlocked, ErrNoDecision, id)
	}
	switch st.Verdict(pinned, id, region) {
	case Allowed:
		return nil
	case RecordOnly:
		m.recordOnly(id)
		return nil
	}
	m.egressBlocked(id)
	return fmt.Errorf("%w: provider %s (region %s) for tenant %q", ErrEgressBlocked, id, region, pinned.Tenant())
}

// Verdict is what the policy says about one provider for one request.
type Verdict int

const (
	Blocked    Verdict = iota // refused
	Allowed                   // allowed by the pinned Decision and the live policy
	RecordOnly                // not allowed, but every policy involved is in record mode
)

// Verdict applies the egress rule (DESIGN.md §6.3) to provider id in
// region: it must be allowed by the request's pinned Decision and by the
// live snapshot. The egress guard and the cache both use it (decision 34),
// so a cached answer is served under exactly the rule a call would be.
func (st *Store) Verdict(pinned Decision, id, region string) Verdict {
	var live Decision
	liveFound := false
	if s := st.Current(); s != nil {
		if d, err := s.Evaluate(pinned.Tenant()); err == nil {
			live, liveFound = d, true
		}
	}
	if pinned.Allows(id, region) && liveFound && live.Allows(id, region) {
		return Allowed
	}
	// Record mode lets it through only if both decisions are in record mode
	// or allow it. Without a live policy the mode is unknown, so it is
	// refused (DESIGN.md §6.4).
	permits := func(d Decision) bool { return d.Mode() == ModeRecord || d.Allows(id, region) }
	if liveFound && permits(pinned) && permits(live) {
		return RecordOnly
	}
	return Blocked
}

// RecordOnly counts something record mode let through that enforce mode
// would have refused (tollgate_policy_would_deny_total).
func (m *Metrics) RecordOnly(id string) { m.recordOnly(id) }
