package limits

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// Result is a rate limit decision.
type Result struct {
	Allowed    bool
	RetryAfter time.Duration // when Allowed is false: how long until a request would be allowed
	Fallback   bool          // decided by the in-process fallback, because Redis is unavailable
}

// Limiter is the shared rate limiter, with an in-process fallback.
type Limiter struct {
	redis     *Redis
	instances int // the fallback allows rate / instances
	clock     clock.Clock
	m         *Metrics

	mu    sync.Mutex
	local map[string]*bucket
}

// NewLimiter returns a limiter; expectedInstances divides the limits for
// the fallback (ADR-0007).
func NewLimiter(r *Redis, expectedInstances int, clk clock.Clock, m *Metrics) *Limiter {
	if clk == nil {
		clk = clock.Real{}
	}
	return &Limiter{redis: r, instances: max(1, expectedInstances), clock: clk, m: m, local: map[string]*bucket{}}
}

// Allow takes one request from the tenant's bucket. It never fails: when
// Redis is unavailable it decides with the local fallback (fail soft).
func (l *Limiter) Allow(ctx context.Context, tenant string, lim policy.Limits) Result {
	rate := float64(lim.RequestsPerMinute) / 60
	res, err := l.redis.run(ctx, l.redis.timeout, rateLimitScript, []string{"rl:{" + tenant + "}"}, rate, lim.Burst)
	if err == nil {
		if v, ok := res.([]any); ok && len(v) == 2 {
			l.m.setFallback(false)
			allowed, _ := v[0].(int64)
			waitUS, _ := v[1].(int64)
			r := Result{Allowed: allowed == 1, RetryAfter: time.Duration(waitUS) * time.Microsecond}
			if !r.Allowed {
				l.m.reject("rate_limit")
			}
			return r
		}
	}
	l.m.setFallback(true)
	r := l.allowLocal(tenant, rate/float64(l.instances), math.Ceil(float64(lim.Burst)/float64(l.instances)))
	if !r.Allowed {
		l.m.reject("rate_limit")
	}
	return r
}

// bucket is the in-process token bucket used while Redis is down.
type bucket struct {
	tokens float64
	ts     time.Time
}

func (l *Limiter) allowLocal(tenant string, rate, burst float64) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	b := l.local[tenant]
	if b == nil {
		b = &bucket{tokens: burst, ts: now}
		l.local[tenant] = b
	}
	if now.After(b.ts) {
		b.tokens = math.Min(burst, b.tokens+now.Sub(b.ts).Seconds()*rate)
		b.ts = now
	}
	b.tokens = math.Min(burst, b.tokens)
	if b.tokens >= 1 {
		b.tokens--
		return Result{Allowed: true, Fallback: true}
	}
	wait := time.Duration(math.Ceil((1 - b.tokens) / rate * float64(time.Second)))
	return Result{RetryAfter: wait, Fallback: true}
}
