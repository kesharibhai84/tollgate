// Package provider defines the contract every LLM provider adapter implements,
// and the error taxonomy adapters translate provider failures into.
//
// Retry, failover and HTTP status mapping only ever look at an error's Kind,
// never at which provider produced it. That is what lets one failover
// executor work across Ollama, Gemini and the mock.
package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

// Provider is one upstream LLM API. Streaming (ChatStream) is added in Stage 2.
type Provider interface {
	// ID is the provider's configured name, e.g. "mock-jp" or "ollama".
	ID() string
	// Chat sends a non-streaming request. It must honour ctx: when ctx is
	// cancelled or its deadline passes, the upstream call is abandoned.
	Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error)
}

// Kind classifies a provider failure. See DESIGN.md §5.1 for how each Kind
// maps to the HTTP status the client receives.
type Kind int

const (
	// KindTransient: 5xx, connection refused or reset, unparseable response.
	KindTransient Kind = iota + 1
	// KindTimeout: our deadline expired before the provider answered.
	KindTimeout
	// KindRateLimited: the provider returned 429.
	KindRateLimited
	// KindClient: the provider rejected a request we built (400-class).
	KindClient
	// KindFatal: the provider rejected our credentials (401/403).
	KindFatal
)

func (k Kind) String() string {
	switch k {
	case KindTransient:
		return "transient"
	case KindTimeout:
		return "timeout"
	case KindRateLimited:
		return "rate_limited"
	case KindClient:
		return "client"
	case KindFatal:
		return "fatal"
	default:
		return fmt.Sprintf("kind(%d)", int(k))
	}
}

// Retryable reports whether the same request may succeed if tried again.
func (k Kind) Retryable() bool {
	return k == KindTransient || k == KindTimeout || k == KindRateLimited
}

// Error is the only error type adapters return for upstream failures
// (client cancellation is returned as the context's own error instead).
type Error struct {
	Provider   string
	Kind       Kind
	StatusCode int           // upstream HTTP status, 0 if there was no response
	RetryAfter time.Duration // set for KindRateLimited when the provider sent Retry-After
	Err        error         // underlying cause; logged, never shown to clients
}

func (e *Error) Error() string {
	return fmt.Sprintf("provider %s: %s: %v", e.Provider, e.Kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }
