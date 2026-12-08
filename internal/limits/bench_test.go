package limits_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// Latency the limits add to a request, against the Redis at
// TOLLGATE_TEST_REDIS_URL, reported as p50 and p99 per call.
//   go test -run x -bench Limits -benchtime 20000x ./internal/limits

func benchRedis(b *testing.B) *limits.Redis {
	u := os.Getenv("TOLLGATE_TEST_REDIS_URL")
	if u == "" {
		b.Skip("TOLLGATE_TEST_REDIS_URL not set")
	}
	r, err := limits.NewRedis(u, timeout, clock.Real{}, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { r.Close() })
	return r
}

func reportPercentiles(b *testing.B, d []time.Duration) {
	slices.Sort(d)
	p := func(q float64) float64 { return float64(d[int(q*float64(len(d)-1))].Microseconds()) }
	b.ReportMetric(p(0.50), "p50-µs")
	b.ReportMetric(p(0.99), "p99-µs")
	b.ReportMetric(0, "ns/op") // the percentiles are the result; ns/op includes timing overhead
}

func BenchmarkLimitsAllow(b *testing.B) {
	l := limits.NewLimiter(benchRedis(b), 1, nil, nil)
	ten := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	lim := policy.Limits{RequestsPerMinute: 1 << 30, Burst: 1 << 30} // always allowed: measure the call, not refusals
	d := make([]time.Duration, 0, b.N)
	for b.Loop() {
		t0 := time.Now()
		if res := l.Allow(context.Background(), ten, lim); !res.Allowed || res.Fallback {
			b.Fatalf("result %+v", res)
		}
		d = append(d, time.Since(t0))
	}
	reportPercentiles(b, d)
}

func BenchmarkLimitsReserveReconcile(b *testing.B) {
	bs := limits.NewBudgets(benchRedis(b), time.Minute, nil)
	ten := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	bud := policy.Budget{MonthlyUSD: 1 << 50, DefaultMaxTokens: 100}
	d := make([]time.Duration, 0, b.N)
	for b.Loop() {
		t0 := time.Now()
		res, err := bs.Reserve(context.Background(), ten, bud, 1000, time.Now())
		if err != nil {
			b.Fatal(err)
		}
		if err := bs.Reconcile(context.Background(), res, 400); err != nil {
			b.Fatal(err)
		}
		d = append(d, time.Since(t0))
	}
	reportPercentiles(b, d)
}
