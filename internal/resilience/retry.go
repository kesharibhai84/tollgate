package resilience

import (
	"sync"
	"time"
)

// Backoff returns the wait before retry number attempt (0 for the first
// retry), using full jitter: a uniformly random duration between 0 and
// min(max, base * 2^attempt). r is a random number in [0, 1).
//
// Plain exponential backoff makes every client that failed at the same
// moment retry at the same moment, hitting a recovering provider in waves;
// full jitter spreads those retries over the whole interval.
func Backoff(attempt int, base, max time.Duration, r float64) time.Duration {
	ceiling := max
	if attempt < 62 {
		if d := base << attempt; d > 0 && d < max {
			ceiling = d
		}
	}
	return time.Duration(r * float64(ceiling))
}

// Budget limits retries to a fraction of the request rate (DESIGN.md §6.6).
// Every request deposits Ratio tokens, every retry withdraws one, and the
// balance is capped at MaxTokens. Over time retries can add at most Ratio
// extra load (plus a burst of MaxTokens), so a struggling provider isn't
// buried under a retry storm. One budget per gateway instance.
type Budget struct {
	mu     sync.Mutex
	ratio  float64
	max    float64
	tokens float64
}

// NewBudget returns a full budget.
func NewBudget(ratio, maxTokens float64) *Budget {
	return &Budget{ratio: ratio, max: maxTokens, tokens: maxTokens}
}

// Deposit is called once per request.
func (b *Budget) Deposit() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(b.max, b.tokens+b.ratio)
}

// Withdraw takes one retry from the budget, reporting false if none is left.
func (b *Budget) Withdraw() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
