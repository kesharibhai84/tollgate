// Package router decides the order in which a model's candidate providers
// are tried (DESIGN.md §6.5).
//
// Order is a pure function: the same inputs always give the same order, and
// it makes no calls and holds no state. That keeps routing trivially
// testable; health (circuit breakers) is applied by the executor when it
// actually tries a candidate.
package router

import (
	"slices"
	"sync"
	"time"

	"github.com/kesharibhai84/tollgate/internal/config"
)

// Candidate is one provider that can serve a model.
type Candidate struct {
	ID    string
	Price config.Price
}

// Estimate is the expected size of a request, used to compare costs.
type Estimate struct {
	InputTokens, OutputTokens int64
}

// Order returns the candidates in the order to try them. The input is not
// modified. Sorting is stable, so ties keep the config file's order.
//
//   - ordered: the config file's order.
//   - cheapest: lowest estimated cost first.
//   - fastest: lowest measured time to first token first. A candidate with
//     no measurement yet scores 0 (optimistic), so it gets tried and measured.
func Order(strategy string, cands []Candidate, est Estimate, ttft map[string]time.Duration) []Candidate {
	out := slices.Clone(cands)
	switch strategy {
	case config.StrategyCheapest:
		slices.SortStableFunc(out, func(a, b Candidate) int {
			return compare(cost(a, est), cost(b, est))
		})
	case config.StrategyFastest:
		slices.SortStableFunc(out, func(a, b Candidate) int {
			return compare(int64(ttft[a.ID]), int64(ttft[b.ID]))
		})
	}
	return out
}

// cost is the estimated price of the request in micro-USD × 1e6 (prices are
// per million tokens; dividing would only lose precision for the comparison).
func cost(c Candidate, est Estimate) int64 {
	return int64(c.Price.InputPerMTok)*est.InputTokens + int64(c.Price.OutputPerMTok)*est.OutputTokens
}

func compare(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Latency keeps an exponentially weighted moving average (EWMA) of each
// provider's time to first token, as measured by this instance. Each new
// sample moves the average by Alpha of the difference, so recent behaviour
// dominates without one outlier swinging the ranking.
type Latency struct {
	Alpha float64

	mu  sync.Mutex
	avg map[string]float64 // nanoseconds
}

// NewLatency returns a tracker with the given smoothing factor (0 < alpha <= 1).
func NewLatency(alpha float64) *Latency {
	return &Latency{Alpha: alpha, avg: map[string]float64{}}
}

// Observe records one time-to-first-token sample for a provider.
func (l *Latency) Observe(id string, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prev, ok := l.avg[id]
	if !ok {
		l.avg[id] = float64(d)
		return
	}
	l.avg[id] = prev + l.Alpha*(float64(d)-prev)
}

// Snapshot returns the current averages, for Order.
func (l *Latency) Snapshot() map[string]time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]time.Duration, len(l.avg))
	for id, v := range l.avg {
		out[id] = time.Duration(v)
	}
	return out
}
