package resilience_test

import (
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/resilience"
)

func cfg() config.Breaker {
	return config.Breaker{Window: 10 * time.Second, Buckets: 10, MinRequests: 4,
		FailureRate: 0.5, Cooldown: 30 * time.Second, HalfOpenProbes: 1}
}

func record(b *resilience.Breaker, o resilience.Outcome) {
	t, ok := b.Allow()
	if ok {
		b.Record(t, o)
	}
}

func TestBelowMinRequestsNeverOpens(t *testing.T) {
	b := resilience.NewBreaker(cfg(), clock.NewFake())
	for range 3 {
		record(b, resilience.Failure)
	}
	if b.State() != resilience.Closed {
		t.Errorf("opened after 3 failures with min_requests 4")
	}
}

func TestBelowFailureRateStaysClosed(t *testing.T) {
	b := resilience.NewBreaker(cfg(), clock.NewFake())
	for _, o := range []resilience.Outcome{resilience.Failure, resilience.Success, resilience.Success, resilience.Success, resilience.Failure, resilience.Success} {
		record(b, o) // 2 of 6 = 33% < 50%
	}
	if b.State() != resilience.Closed {
		t.Errorf("opened at a 33%% failure rate with threshold 50%%")
	}
}

func TestOldFailuresAgeOut(t *testing.T) {
	clk := clock.NewFake()
	b := resilience.NewBreaker(cfg(), clk)
	for range 3 {
		record(b, resilience.Failure)
	}
	clk.Advance(11 * time.Second) // past the 10s window
	record(b, resilience.Failure)
	if b.State() != resilience.Closed {
		t.Errorf("failures older than the window still counted")
	}
}

func TestIgnoredOutcomesDontCount(t *testing.T) {
	b := resilience.NewBreaker(cfg(), clock.NewFake())
	for range 10 {
		record(b, resilience.Ignore)
	}
	for range 3 {
		record(b, resilience.Failure)
	}
	if b.State() != resilience.Closed {
		t.Errorf("ignored outcomes were counted towards min_requests")
	}
}

// A slow call admitted while closed must not settle a later half-open probe.
func TestStaleTicketIsIgnored(t *testing.T) {
	clk := clock.NewFake()
	b := resilience.NewBreaker(cfg(), clk)
	slow, _ := b.Allow() // admitted while closed
	for range 4 {
		record(b, resilience.Failure)
	}
	clk.Advance(30 * time.Second) // half-open now
	probe, ok := b.Allow()
	if !ok {
		t.Fatal("probe refused")
	}
	b.Record(slow, resilience.Success) // the old call finishes: must be ignored
	if b.State() != resilience.HalfOpen {
		t.Fatalf("state = %v; the stale success settled the probe", b.State())
	}
	b.Record(probe, resilience.Success)
	if b.State() != resilience.Closed {
		t.Errorf("state = %v after the real probe succeeded, want closed", b.State())
	}
}

func TestBackoff(t *testing.T) {
	base, max := 100*time.Millisecond, time.Second
	cases := []struct {
		attempt int
		r       float64
		want    time.Duration
	}{
		{0, 1, 100 * time.Millisecond},
		{1, 1, 200 * time.Millisecond},
		{3, 1, 800 * time.Millisecond},
		{4, 1, time.Second}, // capped
		{100, 1, time.Second},
		{2, 0, 0},
		{2, 0.25, 100 * time.Millisecond},
	}
	for _, c := range cases {
		if got := resilience.Backoff(c.attempt, base, max, c.r); got != c.want {
			t.Errorf("Backoff(%d, r=%v) = %v, want %v", c.attempt, c.r, got, c.want)
		}
	}
}

func TestBudgetRefillsByRatio(t *testing.T) {
	b := resilience.NewBudget(0.5, 1)
	if !b.Withdraw() || b.Withdraw() {
		t.Fatal("a full budget of 1 should allow exactly one retry")
	}
	b.Deposit() // 0.5: not enough
	if b.Withdraw() {
		t.Fatal("half a token allowed a retry")
	}
	b.Deposit() // 1.0
	if !b.Withdraw() {
		t.Error("two deposits of 0.5 should allow one retry")
	}
}
