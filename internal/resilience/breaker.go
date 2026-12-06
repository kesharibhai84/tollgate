// Package resilience holds the building blocks of the failover executor:
// a circuit breaker, a retry budget and full-jitter backoff (DESIGN.md §6.6).
package resilience

import (
	"sync"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
)

// State is a breaker's state.
type State int

const (
	Closed   State = iota // normal: calls go through, outcomes are counted
	Open                  // calls are refused until the cooldown has passed
	HalfOpen              // a limited number of probe calls test the provider
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// Outcome is how a call ended, from the provider's-health point of view.
type Outcome int

const (
	Success Outcome = iota
	Failure         // 5xx, timeout, connection error, 429, rejected credentials
	Ignore          // says nothing about the provider: a 4xx we caused, or the client leaving
)

// Ticket is handed out by Allow and given back to Record. It ties an
// outcome to the breaker state that admitted the call: an outcome arriving
// after the breaker has changed state (a slow call admitted while closed,
// finishing after it opened) is ignored instead of corrupting the new state.
type Ticket struct {
	gen   uint64
	probe bool
}

// Breaker is one provider's circuit breaker (decision 14). It opens when,
// over the rolling window, at least MinRequests calls were counted and the
// failure rate reached FailureRate. After Cooldown it lets HalfOpenProbes
// calls through: if all succeed it closes, if any fails it opens again.
//
// It is per provider and per gateway instance, with no shared state
// (ADR-0009). All time comes from the injected clock.
type Breaker struct {
	cfg   config.Breaker
	clock clock.Clock
	width time.Duration // of one bucket

	mu        sync.Mutex
	state     State
	gen       uint64 // incremented on every state change
	buckets   []bucket
	openedAt  time.Time
	inFlight  int // probes admitted and not yet recorded
	succeeded int // probes that succeeded in this half-open period
}

type bucket struct {
	start           time.Time
	total, failures int
}

// NewBreaker returns a closed breaker.
func NewBreaker(cfg config.Breaker, clk clock.Clock) *Breaker {
	return &Breaker{cfg: cfg, clock: clk, width: cfg.Window / time.Duration(cfg.Buckets),
		buckets: make([]bucket, cfg.Buckets)}
}

// Allow reports whether a call may be made now. When it returns true, the
// caller must call Record exactly once with the ticket.
func (b *Breaker) Allow() (Ticket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tick()
	switch b.state {
	case Open:
		return Ticket{}, false
	case HalfOpen:
		if b.inFlight+b.succeeded >= b.cfg.HalfOpenProbes {
			return Ticket{}, false // enough probes already; don't flood a recovering provider
		}
		b.inFlight++
		return Ticket{gen: b.gen, probe: true}, true
	default:
		return Ticket{gen: b.gen}, true
	}
}

// Record reports the outcome of a call admitted by Allow.
func (b *Breaker) Record(t Ticket, o Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.gen != b.gen {
		return // admitted under an earlier state
	}
	if t.probe {
		b.inFlight--
		switch o {
		case Failure:
			b.setState(Open)
		case Success:
			b.succeeded++
			if b.succeeded >= b.cfg.HalfOpenProbes {
				b.setState(Closed)
			}
		}
		return
	}
	b.count(o)
}

// Report counts an outcome that was not admitted by Allow: a stream that
// failed after it had already been recorded as a success at its commit
// point. It only affects a closed breaker's statistics.
func (b *Breaker) Report(o Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Closed {
		b.count(o)
	}
}

// State returns the current state (an open breaker whose cooldown has
// passed reports half_open).
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tick()
	return b.state
}

// count adds a closed-state outcome to the window, and opens the breaker if
// the window now crosses the threshold.
func (b *Breaker) count(o Outcome) {
	if o == Ignore || b.state != Closed {
		return
	}
	now := b.clock.Now()
	cur := &b.buckets[int(now.UnixNano()/int64(b.width))%len(b.buckets)]
	if start := now.Truncate(b.width); !cur.start.Equal(start) {
		*cur = bucket{start: start} // this slot last held an older period
	}
	cur.total++
	if o == Failure {
		cur.failures++
	}

	total, failures := 0, 0
	oldest := now.Add(-b.cfg.Window)
	for _, bk := range b.buckets {
		if bk.start.After(oldest) {
			total += bk.total
			failures += bk.failures
		}
	}
	if total >= b.cfg.MinRequests && float64(failures) >= b.cfg.FailureRate*float64(total) {
		b.setState(Open)
	}
}

// tick moves an open breaker to half-open once its cooldown has passed.
func (b *Breaker) tick() {
	if b.state == Open && !b.clock.Now().Before(b.openedAt.Add(b.cfg.Cooldown)) {
		b.setState(HalfOpen)
	}
}

func (b *Breaker) setState(s State) {
	b.state = s
	b.gen++
	b.inFlight, b.succeeded = 0, 0
	switch s {
	case Open:
		b.openedAt = b.clock.Now()
	case Closed:
		clear(b.buckets) // a fresh start: old failures don't count against the recovered provider
	}
}
