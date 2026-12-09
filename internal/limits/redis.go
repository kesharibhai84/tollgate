// Package limits enforces per-tenant rate limits and monthly budgets,
// shared by every gateway instance through Redis (DESIGN.md §6.2).
//
// When Redis is down, the two concerns behave differently (ADR-0007):
//   - Rate limits fail soft: each instance falls back to an in-process
//     bucket at rate / expected_instances.
//   - Budgets fail closed: a budgeted request is refused.
package limits

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/resilience"
)

var (
	//go:embed lua/ratelimit.lua
	rateLimitLua string
	//go:embed lua/reserve.lua
	reserveLua string
	//go:embed lua/reconcile.lua
	reconcileLua string

	rateLimitScript = redis.NewScript(rateLimitLua)
	reserveScript   = redis.NewScript(reserveLua)
	reconcileScript = redis.NewScript(reconcileLua)
)

// ErrRedisDown means Redis didn't answer in time, failed, or its breaker
// is open.
var ErrRedisDown = errors.New("redis unavailable")

// Redis is a client with a hard per-call timeout and a breaker, so a dead
// or slow Redis costs a request at most one timeout, and none at all once
// the breaker has opened (decision 29).
type Redis struct {
	c       *redis.Client
	timeout time.Duration
	br      *resilience.Breaker
	m       *Metrics
}

// redisBreaker opens quickly and probes again after a second: Redis is on
// the path of every request, so a dead one must stop costing time fast.
var redisBreaker = config.Breaker{Window: 5 * time.Second, Buckets: 5, MinRequests: 3,
	FailureRate: 0.5, Cooldown: time.Second, HalfOpenProbes: 1}

// NewRedis parses url (redis://host:port/db) and returns a client. It
// doesn't connect: a Redis that is down at startup is handled like one
// that goes down later.
func NewRedis(url string, timeout time.Duration, clk clock.Clock, m *Metrics) (*Redis, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout, opts.PoolTimeout = timeout, timeout, timeout, timeout
	opts.ContextTimeoutEnabled = true
	opts.MaxRetries = -1 // no hidden retries: they would multiply the timeout
	// Maintenance notifications are a Redis Cloud/Enterprise feature. Left on
	// ("auto"), each new connection sends one more command, and each client
	// runs a background goroutine.
	opts.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	if clk == nil {
		clk = clock.Real{}
	}
	return &Redis{c: redis.NewClient(opts), timeout: timeout, br: resilience.NewBreaker(redisBreaker, clk), m: m}, nil
}

func (r *Redis) Close() error { return r.c.Close() }

// run executes a script within the timeout and through the breaker.
func (r *Redis) run(ctx context.Context, timeout time.Duration, s *redis.Script, keys []string, args ...any) (any, error) {
	ticket, ok := r.br.Allow()
	if !ok {
		return nil, fmt.Errorf("%w: breaker open", ErrRedisDown)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := s.Run(ctx, r.c, keys, args...).Result()
	if err != nil {
		r.br.Record(ticket, resilience.Failure)
		r.m.redisError()
		return nil, fmt.Errorf("%w: %w", ErrRedisDown, err)
	}
	r.br.Record(ticket, resilience.Success)
	return res, nil
}

// Metrics are the limiter and budget metrics. A nil *Metrics records nothing.
type Metrics struct {
	fallback        prometheus.Gauge
	rejections      *prometheus.CounterVec
	redisErrors     prometheus.Counter
	reconcileFailed prometheus.Counter
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		return nil
	}
	m := &Metrics{
		fallback: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tollgate_redis_fallback_active",
			Help: "1 while rate limits use the in-process fallback because Redis is unavailable.",
		}),
		rejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_limit_rejections_total",
			Help: "Requests refused by a rate limit or budget, by reason.",
		}, []string{"reason"}),
		redisErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tollgate_redis_errors_total",
			Help: "Redis calls that failed or timed out.",
		}),
		reconcileFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tollgate_budget_reconcile_failed_total",
			Help: "Budget reconciliations that couldn't reach Redis; the reservation then expires instead.",
		}),
	}
	reg.MustRegister(m.fallback, m.rejections, m.redisErrors, m.reconcileFailed)
	return m
}

func (m *Metrics) setFallback(on bool) {
	if m != nil {
		v := 0.0
		if on {
			v = 1
		}
		m.fallback.Set(v)
	}
}

func (m *Metrics) reject(reason string) {
	if m != nil {
		m.rejections.WithLabelValues(reason).Inc()
	}
}

func (m *Metrics) redisError() {
	if m != nil {
		m.redisErrors.Inc()
	}
}

func (m *Metrics) reconcileFail() {
	if m != nil {
		m.reconcileFailed.Inc()
	}
}

// Get returns the value at key, through the same timeout and breaker as
// the limits (decision 29); found is false if there is none. It is the
// exact cache's store.
func (r *Redis) Get(ctx context.Context, key string) (val []byte, found bool, err error) {
	err = r.do(ctx, func(ctx context.Context) error {
		v, err := r.c.Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		val, found = v, err == nil
		return err
	})
	return val, found, err
}

// Set stores val at key for ttl, through the timeout and breaker.
func (r *Redis) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return r.do(ctx, func(ctx context.Context) error { return r.c.Set(ctx, key, val, ttl).Err() })
}

func (r *Redis) do(ctx context.Context, fn func(context.Context) error) error {
	ticket, ok := r.br.Allow()
	if !ok {
		return fmt.Errorf("%w: breaker open", ErrRedisDown)
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if err := fn(ctx); err != nil {
		r.br.Record(ticket, resilience.Failure)
		r.m.redisError()
		return fmt.Errorf("%w: %w", ErrRedisDown, err)
	}
	r.br.Record(ticket, resilience.Success)
	return nil
}
