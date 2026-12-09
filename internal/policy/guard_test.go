package policy_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// countingProvider stands in for the network: every call that reaches it
// is an egress call.
type countingProvider struct {
	id    string
	calls atomic.Int64
}

func (p *countingProvider) ID() string { return p.id }

func (p *countingProvider) Chat(context.Context, *openai.ChatRequest) (*openai.ChatResponse, error) {
	p.calls.Add(1)
	return &openai.ChatResponse{Object: "chat.completion"}, nil
}

func (p *countingProvider) ChatStream(context.Context, *openai.ChatRequest) (provider.Stream, error) {
	p.calls.Add(1)
	return eofStream{}, nil
}

type eofStream struct{}

func (eofStream) Recv() (*openai.ChatChunk, error) { return nil, io.EOF }
func (eofStream) Close() error                     { return nil }

type guardEnv struct {
	store *policy.Store
	reg   *prometheus.Registry
	inner *countingProvider
	guard provider.Provider
}

// newGuardEnv guards a provider with id and region; the live policy is acme.
func newGuardEnv(t *testing.T, id, region string) *guardEnv {
	t.Helper()
	e := &guardEnv{store: policy.NewStore(), reg: prometheus.NewRegistry(), inner: &countingProvider{id: id}}
	e.store.Set(mustSnapshot(t, acme))
	e.guard = policy.Guard(e.inner, region, e.store, policy.NewMetrics(e.reg))
	return e
}

// call makes one Chat and one ChatStream call through the guard and
// returns their errors.
func (e *guardEnv) call(ctx context.Context) (chatErr, streamErr error) {
	req := &openai.ChatRequest{Model: "m"}
	_, chatErr = e.guard.Chat(ctx, req)
	st, streamErr := e.guard.ChatStream(ctx, req)
	if st != nil {
		st.Close()
	}
	return chatErr, streamErr
}

func (e *guardEnv) requireBlocked(t *testing.T, ctx context.Context) {
	t.Helper()
	chatErr, streamErr := e.call(ctx)
	for name, err := range map[string]error{"Chat": chatErr, "ChatStream": streamErr} {
		if !errors.Is(err, policy.ErrEgressBlocked) {
			t.Errorf("%s: err = %v, want ErrEgressBlocked", name, err)
		}
	}
	if n := e.inner.calls.Load(); n != 0 {
		t.Errorf("%d calls reached the provider, want 0", n)
	}
	if v := metricValue(t, e.reg, "tollgate_policy_egress_blocked_total", map[string]string{"provider": e.inner.id}); v != 2 {
		t.Errorf("tollgate_policy_egress_blocked_total = %v, want 2", v)
	}
}

func pinned(t *testing.T, yml string) context.Context {
	t.Helper()
	return policy.WithDecision(context.Background(), decide(t, mustSnapshot(t, yml), "acme-jp"))
}

func TestGuardAllowsPermittedCall(t *testing.T) {
	e := newGuardEnv(t, "mock-jp", "jp")
	chatErr, streamErr := e.call(pinned(t, acme))
	if chatErr != nil || streamErr != nil {
		t.Fatalf("errors %v, %v for a permitted provider", chatErr, streamErr)
	}
	if n := e.inner.calls.Load(); n != 2 {
		t.Errorf("%d calls reached the provider, want 2", n)
	}
}

// A missing Decision is a bug, and the fail-closed answer is to refuse.
func TestGuardRefusesWithoutDecision(t *testing.T) {
	e := newGuardEnv(t, "mock-jp", "jp")
	e.requireBlocked(t, context.Background())
	if _, err := e.guard.Chat(context.Background(), &openai.ChatRequest{}); !errors.Is(err, policy.ErrNoDecision) {
		t.Errorf("err = %v, want it to also say ErrNoDecision", err)
	}
}

func TestGuardRefusesProviderOutsidePinnedDecision(t *testing.T) {
	newGuardEnv(t, "mock-us", "us").requireBlocked(t, pinned(t, acme))
}

func TestGuardRefusesDeniedProvider(t *testing.T) {
	newGuardEnv(t, "mock-jp-2", "jp").requireBlocked(t, pinned(t, acme))
}

// Tightening applies at once, even to a request that started under the old
// policy: the live snapshot no longer allows jp.
func TestGuardAppliesLiveTightening(t *testing.T) {
	e := newGuardEnv(t, "mock-jp", "jp")
	ctx := pinned(t, acme)
	e.store.Set(mustSnapshot(t, strings.Replace(acme, "[jp, local]", "[local]", 1)))
	e.requireBlocked(t, ctx)
}

// Loosening applies only to new requests: the request's pinned decision
// still refuses us, although the live policy allows it now.
func TestGuardIgnoresLiveLoosening(t *testing.T) {
	e := newGuardEnv(t, "mock-us", "us")
	ctx := pinned(t, acme)
	e.store.Set(mustSnapshot(t, strings.Replace(acme, "[jp, local]", "[jp, local, us]", 1)))
	e.requireBlocked(t, ctx)
}

// A tenant whose policy was removed by a reload can't reach anything.
func TestGuardRefusesWhenTenantRemovedLive(t *testing.T) {
	e := newGuardEnv(t, "mock-jp", "jp")
	ctx := pinned(t, acme)
	e.store.Set(mustSnapshot(t, globex))
	e.requireBlocked(t, ctx)
}

// Record mode lets the call through and counts it as a would-be denial.
func TestGuardRecordModeCountsButAllows(t *testing.T) {
	recordAcme := strings.Replace(acme, "mode: enforce", "mode: record", 1)
	e := newGuardEnv(t, "mock-us", "us")
	e.store.Set(mustSnapshot(t, recordAcme))
	chatErr, streamErr := e.call(pinned(t, recordAcme))
	if chatErr != nil || streamErr != nil {
		t.Fatalf("record mode blocked a call: %v, %v", chatErr, streamErr)
	}
	if n := e.inner.calls.Load(); n != 2 {
		t.Errorf("%d calls reached the provider, want 2", n)
	}
	if v := metricValue(t, e.reg, "tollgate_policy_would_deny_total", map[string]string{"provider": "mock-us"}); v != 2 {
		t.Errorf("tollgate_policy_would_deny_total = %v, want 2", v)
	}
	if v := metricValue(t, e.reg, "tollgate_policy_egress_blocked_total", nil); v > 0 {
		t.Errorf("tollgate_policy_egress_blocked_total = %v in record mode, want 0", v)
	}
}

type countingEmbedder struct{ calls atomic.Int64 }

func (*countingEmbedder) ID() string { return "embed" }

func (e *countingEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	return make([][]float32, len(texts)), nil
}

// The embedder is guarded like any provider (decision 37): the prompt
// reaches it, so the policy decides.
func TestGuardEmbedder(t *testing.T) {
	st := policy.NewStore()
	st.Set(mustSnapshot(t, acme)) // allows jp and local
	inner := &countingEmbedder{}
	reg := prometheus.NewRegistry()
	local := policy.GuardEmbedder(inner, "local", st, policy.NewMetrics(reg))
	if _, err := local.Embed(pinned(t, acme), []string{"x"}); err != nil || inner.calls.Load() != 1 {
		t.Fatalf("allowed region: err %v, %d calls", err, inner.calls.Load())
	}
	us := policy.GuardEmbedder(inner, "us", st, policy.NewMetrics(prometheus.NewRegistry()))
	for name, ctx := range map[string]context.Context{"outside the policy": pinned(t, acme), "no decision": context.Background()} {
		if _, err := us.Embed(ctx, []string{"x"}); !errors.Is(err, policy.ErrEgressBlocked) {
			t.Errorf("%s: err = %v, want ErrEgressBlocked", name, err)
		}
	}
	if inner.calls.Load() != 1 {
		t.Errorf("%d calls reached the embedder, want 1", inner.calls.Load())
	}
	// Live tightening applies to the embedder too.
	ctx := pinned(t, acme)
	st.Set(mustSnapshot(t, strings.Replace(acme, "[jp, local]", "[jp]", 1)))
	if _, err := local.Embed(ctx, []string{"x"}); !errors.Is(err, policy.ErrEgressBlocked) {
		t.Errorf("after tightening: err = %v, want ErrEgressBlocked", err)
	}
}

// Verdict is the rule both the guard and the cache use (decision 34).
func TestVerdict(t *testing.T) {
	st := policy.NewStore()
	st.Set(mustSnapshot(t, acme))
	d := decide(t, mustSnapshot(t, acme), "acme-jp")
	for _, c := range []struct {
		id, region string
		want       policy.Verdict
	}{
		{"mock-jp", "jp", policy.Allowed},
		{"mock-us", "us", policy.Blocked},
		{"mock-jp-2", "jp", policy.Blocked},
	} {
		if got := st.Verdict(d, c.id, c.region); got != c.want {
			t.Errorf("Verdict(%s, %s) = %v, want %v", c.id, c.region, got, c.want)
		}
	}
	rec := strings.Replace(acme, "mode: enforce", "mode: record", 1)
	st.Set(mustSnapshot(t, rec))
	if got := st.Verdict(decide(t, mustSnapshot(t, rec), "acme-jp"), "mock-us", "us"); got != policy.RecordOnly {
		t.Errorf("record mode: Verdict = %v, want RecordOnly", got)
	}
	st.Set(mustSnapshot(t, globex)) // tenant removed live
	if got := st.Verdict(d, "mock-jp", "jp"); got != policy.Blocked {
		t.Errorf("tenant removed live: Verdict = %v, want Blocked", got)
	}
}
