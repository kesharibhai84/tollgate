// Package exec is the failover executor (DESIGN.md §6.6): it takes a
// request for a model, asks the router for the order of its candidate
// providers, and tries them with retries, a retry budget and per-provider
// circuit breakers, all before the stream's commit point (ADR-0003).
package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/resilience"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// ErrAllUnavailable means every candidate's circuit breaker is open, so no
// provider was called at all. The API answers it with 503.
var ErrAllUnavailable = errors.New("no provider is currently available for this model")

// Target is one candidate provider of a model.
type Target struct {
	Candidate router.Candidate
	Provider  provider.Provider
	Region    string // declared region (decision 18), matched against the tenant's policy
}

// Trace records what the executor did for one request: the audit fields
// returned in response headers and logged (DESIGN.md §6.8).
type Trace struct {
	Provider, Region string // the provider that served the request
	Attempts         int    // upstream calls made, including failed ones
}

type traceKey struct{}

// WithTrace asks the executor to fill tr for the request running in ctx.
func WithTrace(ctx context.Context, tr *Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, tr)
}

// Model is a model name clients can request.
type Model struct {
	Strategy string
	Targets  []Target
}

// Options configures an Executor. Zero values get sensible defaults, so
// tests set only what they control.
type Options struct {
	Resilience config.Resilience
	Clock      clock.Clock           // default: the system clock
	Rand       func() float64        // jitter source in [0, 1); default: math/rand
	Latency    *router.Latency       // TTFT averages for the fastest strategy; default: a new tracker
	Registerer prometheus.Registerer // where to register metrics; nil: no metrics
}

// Executor runs requests against a model's candidates.
type Executor struct {
	models   map[string]Model
	opts     Options
	retries  int
	breakers map[string]*resilience.Breaker // per provider; empty when breakers are disabled
	budget   *resilience.Budget
	metrics  *metrics
}

// New builds an Executor.
func New(models map[string]Model, opts Options) *Executor {
	if opts.Clock == nil {
		opts.Clock = clock.Real{}
	}
	if opts.Rand == nil {
		opts.Rand = rand.Float64
	}
	if opts.Latency == nil {
		opts.Latency = router.NewLatency(0.3)
	}
	r := opts.Resilience
	e := &Executor{
		models:   models,
		opts:     opts,
		breakers: map[string]*resilience.Breaker{},
		budget:   resilience.NewBudget(r.RetryBudget.Ratio, r.RetryBudget.MaxTokens),
	}
	if r.MaxRetries != nil {
		e.retries = *r.MaxRetries
	}
	if r.Breaker.Enabled != nil && *r.Breaker.Enabled {
		for _, m := range models {
			for _, t := range m.Targets {
				if e.breakers[t.Candidate.ID] == nil {
					e.breakers[t.Candidate.ID] = resilience.NewBreaker(r.Breaker, opts.Clock)
				}
			}
		}
	}
	e.metrics = newMetrics(opts.Registerer, e.breakers)
	return e
}

// HasModel reports whether name can be requested.
func (e *Executor) HasModel(name string) bool {
	_, ok := e.models[name]
	return ok
}

// MaxPrice is the highest input and output price among the model's
// candidates the decision allows: the price a budget reservation must
// assume before the router has picked a provider (decision 24).
func (e *Executor) MaxPrice(model string, d policy.Decision) config.Price {
	var p config.Price
	for _, t := range e.models[model].Targets {
		if d.Mode() == policy.ModeRecord || d.Allows(t.Candidate.ID, t.Region) {
			p.InputPerMTok = max(p.InputPerMTok, t.Candidate.Price.InputPerMTok)
			p.OutputPerMTok = max(p.OutputPerMTok, t.Candidate.Price.OutputPerMTok)
		}
	}
	return p
}

// Price is a provider's configured price.
func (e *Executor) Price(providerID string) config.Price {
	for _, m := range e.models {
		for _, t := range m.Targets {
			if t.Candidate.ID == providerID {
				return t.Candidate.Price
			}
		}
	}
	return config.Price{}
}

// BreakerState returns a provider's breaker state: "closed", "open",
// "half_open", or "disabled".
func (e *Executor) BreakerState(providerID string) string {
	if b := e.breakers[providerID]; b != nil {
		return b.State().String()
	}
	return "disabled"
}

// Chat runs a non-streaming request.
func (e *Executor) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	resp, _, err := do(e, ctx, req, func(ctx context.Context, p provider.Provider) (*openai.ChatResponse, error) {
		return p.Chat(ctx, req)
	})
	return resp, err
}

// Stream runs a streaming request up to its commit point: it returns once a
// provider has produced the first content token (or finished without any),
// with the chunks read so far waiting at the front of the returned stream.
// An error means no content was produced, so the API can still answer with
// an ordinary HTTP error. After Stream returns, nothing is retried.
func (e *Executor) Stream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	st, served, err := do(e, ctx, req, func(ctx context.Context, p provider.Provider) (provider.Stream, error) {
		st, err := p.ChatStream(ctx, req)
		if err != nil {
			return nil, err
		}
		return prefetch(st)
	})
	if err != nil {
		return nil, err
	}
	// The breaker recorded this attempt as a success at the commit point. A
	// provider failure later in the stream still counts against it.
	return &reportingStream{Stream: st, breaker: e.breakers[served]}, nil
}

// do runs call against the model's candidates in router order, with
// retries and failover, and returns the result and the provider that
// produced it.
func do[T any](e *Executor, ctx context.Context, req *openai.ChatRequest,
	call func(context.Context, provider.Provider) (T, error)) (T, string, error) {
	var zero T
	m := e.models[req.Model]

	// Policy first (DESIGN.md §6.3, layer 1): only candidates the request's
	// pinned Decision allows are routed at all. No Decision is a bug, and
	// the fail-closed answer is to refuse. In record mode every candidate
	// stays, and the guard counts the calls the policy would have refused.
	d, ok := policy.DecisionFrom(ctx)
	if !ok {
		return zero, "", policy.ErrNoDecision
	}
	var cands []router.Candidate
	byID := make(map[string]Target, len(m.Targets))
	for _, t := range m.Targets {
		if d.Mode() == policy.ModeRecord || d.Allows(t.Candidate.ID, t.Region) {
			cands = append(cands, t.Candidate)
			byID[t.Candidate.ID] = t
		}
	}
	if len(cands) == 0 {
		return zero, "", policy.ErrDenied
	}
	e.budget.Deposit()
	tr, _ := ctx.Value(traceKey{}).(*Trace)
	if tr == nil {
		tr = &Trace{}
	}
	order := router.Order(m.Strategy, cands, estimate(req), e.opts.Latency.Snapshot())

	var lastErr error
	tried := false
	for _, c := range order {
		id, br := c.ID, e.breakers[c.ID]
		for attempt := 0; ; attempt++ {
			ticket, ok := allow(br)
			if !ok {
				e.metrics.skip(id)
				break // open (or out of probes): next candidate, with zero calls
			}
			tried = true
			tr.Attempts++
			start := time.Now()
			res, err := tryOnce(e, ctx, byID[id].Provider, call)
			if err == nil {
				record(br, ticket, resilience.Success)
				e.metrics.attempt(id, "ok")
				// Time to first token for streams (Stream returns at the
				// commit point); time to the full answer otherwise.
				e.opts.Latency.Observe(id, time.Since(start))
				tr.Provider, tr.Region = id, byID[id].Region
				return res, id, nil
			}
			if errors.Is(err, policy.ErrEgressBlocked) {
				// The guard refused: a reload tightened the policy since the
				// request started (decision 21). Like an open breaker: no
				// retry, no breaker count, next candidate.
				record(br, ticket, resilience.Ignore)
				e.metrics.attempt(id, "blocked")
				tr.Attempts-- // nothing was sent
				lastErr = err
				break
			}
			if errors.Is(err, context.Canceled) && !isProviderError(err) {
				record(br, ticket, resilience.Ignore)
				e.metrics.attempt(id, "canceled")
				return zero, "", err // the client left: nobody to answer
			}

			kind := kindOf(err)
			record(br, ticket, outcomeOf(kind))
			e.metrics.attempt(id, kind.String())
			lastErr = err
			if !kind.Retryable() || attempt >= e.retries {
				break // a 4xx or bad credentials: retrying can't help; or out of retries
			}

			wait := resilience.Backoff(attempt, e.opts.Resilience.BackoffBase, e.opts.Resilience.BackoffMax, e.opts.Rand())
			var pErr *provider.Error
			if errors.As(err, &pErr) && kind == provider.KindRateLimited && pErr.RetryAfter > 0 {
				wait = pErr.RetryAfter // the provider told us when to come back
			}
			if wait >= remaining(ctx) {
				// The retry can't finish in time: don't start a wait we can't
				// finish; try the next candidate, which needs no wait at all.
				if kind != provider.KindRateLimited {
					lastErr = &provider.Error{Provider: id, Kind: provider.KindTimeout,
						Err: fmt.Errorf("no time left to retry after: %w", err)}
				} // a 429 keeps its Retry-After, which tells the client when to come back
				break
			}
			if !e.budget.Withdraw() {
				break // retry budget spent: don't add load to a struggling provider
			}
			e.metrics.retry(id)
			if err := e.opts.Clock.Sleep(ctx, wait); err != nil {
				return zero, "", err
			}
		}
		if ctx.Err() != nil {
			break // the deadline passed or the client left: no point trying others
		}
	}
	if !tried {
		return zero, "", ErrAllUnavailable
	}
	return zero, "", lastErr
}

// errAttemptTimeout cancels an attempt whose first token didn't arrive in
// time. It wraps DeadlineExceeded, so adapters classify it as a timeout.
var errAttemptTimeout = fmt.Errorf("attempt timeout: %w", context.DeadlineExceeded)

// tryOnce makes one call bounded by the per-attempt timeout. The timer runs
// only until the call returns, which for a stream is its commit point
// (prefetch has the first token): after that only the API's idle timer
// judges the stream (decision 12). A stream keeps its attempt context, and
// releases it when closed.
func tryOnce[T any](e *Executor, ctx context.Context, p provider.Provider,
	call func(context.Context, provider.Provider) (T, error)) (T, error) {
	timeout := e.opts.Resilience.AttemptTimeout
	if timeout <= 0 {
		return call(ctx, p)
	}
	actx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(timeout, func() { cancel(errAttemptTimeout) })
	res, err := call(actx, p)
	timer.Stop()
	if st, ok := any(res).(provider.Stream); ok && err == nil {
		return any(&cancelOnClose{Stream: st, cancel: cancel}).(T), nil
	}
	cancel(nil)
	return res, err
}

// cancelOnClose releases a stream's attempt context when it is closed.
type cancelOnClose struct {
	provider.Stream
	cancel context.CancelCauseFunc
}

func (s *cancelOnClose) Close() error {
	err := s.Stream.Close()
	s.cancel(nil)
	return err
}

// remaining is the time left before the request's deadline: the context's
// own deadline, or the commit deadline set by WithCommitDeadline for
// streams, whichever is sooner.
func remaining(ctx context.Context) time.Duration {
	left := time.Duration(1<<63 - 1)
	if d, ok := ctx.Deadline(); ok {
		left = time.Until(d)
	}
	if d, ok := ctx.Value(commitDeadlineKey{}).(time.Time); ok {
		left = min(left, time.Until(d))
	}
	return left
}

type commitDeadlineKey struct{}

// WithCommitDeadline tells the executor when a stream's pre-commit phase
// must end. A stream's context can't carry it as a real deadline, because
// that would also end the stream after commit (decision 12); the executor
// only needs it to decide whether a retry still fits.
func WithCommitDeadline(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, commitDeadlineKey{}, t)
}

func allow(b *resilience.Breaker) (resilience.Ticket, bool) {
	if b == nil {
		return resilience.Ticket{}, true
	}
	return b.Allow()
}

func record(b *resilience.Breaker, t resilience.Ticket, o resilience.Outcome) {
	if b != nil {
		b.Record(t, o)
	}
}

func kindOf(err error) provider.Kind {
	var pErr *provider.Error
	if errors.As(err, &pErr) {
		return pErr.Kind
	}
	return provider.KindTransient // an adapter bug or unexpected error: treat as the provider's
}

func isProviderError(err error) bool {
	var pErr *provider.Error
	return errors.As(err, &pErr)
}

// outcomeOf decides what a failure says about the provider's health
// (DESIGN.md §6.6): a 4xx is our mistake and doesn't count; everything else
// (5xx, timeouts, connection errors, 429, rejected credentials) does.
func outcomeOf(k provider.Kind) resilience.Outcome {
	if k == provider.KindClient {
		return resilience.Ignore
	}
	return resilience.Failure
}

// estimate guesses the request's size for the cheapest strategy: about 4
// characters per input token, and max_tokens (or 256) output tokens. Only
// the comparison between providers matters, not the absolute number.
func estimate(req *openai.ChatRequest) router.Estimate {
	chars := 0
	for _, m := range req.Messages {
		chars += len(m.Content)
	}
	out := int64(256)
	if req.MaxCompletionTokens != nil {
		out = int64(*req.MaxCompletionTokens)
	} else if req.MaxTokens != nil {
		out = int64(*req.MaxTokens)
	}
	return router.Estimate{InputTokens: int64(chars/4 + 1), OutputTokens: out}
}

// reportingStream reports a provider failure after commit to the breaker.
type reportingStream struct {
	provider.Stream
	breaker *resilience.Breaker
}

func (s *reportingStream) Recv() (*openai.ChatChunk, error) {
	c, err := s.Stream.Recv()
	if err != nil && !errors.Is(err, io.EOF) && isProviderError(err) && s.breaker != nil {
		s.breaker.Report(outcomeOf(kindOf(err)))
	}
	return c, err
}

// maxHeldChunks bounds how many content-less chunks are held before commit,
// so a provider sending only empty chunks cannot grow our memory.
const maxHeldChunks = 64

// prefetch reads chunks until the first one with content. On failure it
// closes st and returns the error: nothing has reached the client.
func prefetch(st provider.Stream) (provider.Stream, error) {
	h := &heldStream{inner: st}
	for {
		chunk, err := st.Recv()
		if errors.Is(err, io.EOF) {
			h.ended = true // a complete answer with no content at all is still an answer
			return h, nil
		}
		if err != nil {
			st.Close()
			return nil, err
		}
		h.held = append(h.held, chunk)
		if chunk.HasContent() || len(h.held) >= maxHeldChunks {
			return h, nil
		}
	}
}

// heldStream replays the prefetched chunks, then continues from the provider.
type heldStream struct {
	inner provider.Stream
	held  []*openai.ChatChunk
	ended bool
}

func (h *heldStream) Recv() (*openai.ChatChunk, error) {
	if len(h.held) > 0 {
		c := h.held[0]
		h.held = h.held[1:]
		return c, nil
	}
	if h.ended {
		return nil, io.EOF
	}
	return h.inner.Recv()
}

func (h *heldStream) Close() error { return h.inner.Close() }
