// Package exec is the failover executor (DESIGN.md §6.6): it takes a
// request for a model, asks the router for the order of its candidate
// providers, and tries them with retries, a retry budget and per-provider
// circuit breakers, all before the stream's commit point (ADR-0003).
//
// STAGE 3 (in progress): this is the naive executor. It tries only the
// first candidate, once. Retries, failover, the retry budget and the circuit
// breakers are implemented after the failure tests in
// exec_failure_test.go, so that those tests are seen to fail first.
package exec

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/router"
)

// ErrAllUnavailable means every candidate's circuit breaker is open, so no
// provider was called at all. The API answers it with 503.
var ErrAllUnavailable = errors.New("no provider is currently available for this model")

// Target is one candidate provider of a model.
type Target struct {
	Candidate router.Candidate
	Provider  provider.Provider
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
	Clock      clock.Clock     // default: the system clock
	Rand       func() float64  // jitter source in [0, 1); default: math/rand
	Latency    *router.Latency // TTFT averages for the fastest strategy; default: a new tracker
}

// Executor runs requests against a model's candidates.
type Executor struct {
	models map[string]Model
	opts   Options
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
	return &Executor{models: models, opts: opts}
}

// HasModel reports whether name can be requested.
func (e *Executor) HasModel(name string) bool {
	_, ok := e.models[name]
	return ok
}

// BreakerState returns a provider's breaker state: "closed", "open" or
// "half_open".
func (e *Executor) BreakerState(providerID string) string { return "closed" }

// Chat runs a non-streaming request.
func (e *Executor) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	t := e.models[req.Model].Targets[0]
	return t.Provider.Chat(ctx, req)
}

// Stream runs a streaming request up to its commit point: it returns once a
// provider has produced the first content token (or finished without any),
// with the chunks read so far waiting at the front of the returned stream.
// An error means no content was produced, so the API can still answer with
// an ordinary HTTP error. After Stream returns, nothing is retried.
func (e *Executor) Stream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	t := e.models[req.Model].Targets[0]
	st, err := t.Provider.ChatStream(ctx, req)
	if err != nil {
		return nil, err
	}
	return prefetch(st)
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
