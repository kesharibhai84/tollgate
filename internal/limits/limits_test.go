package limits_test

// Stage 5 failure tests for rate limits and budgets. Most run against a
// real Redis (TOLLGATE_TEST_REDIS_URL; CI sets it, make test sets it to the
// local one) and are skipped without it. Faults are injected with a TCP
// proxy in front of Redis that can drop every connection or add latency.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

const timeout = 50 * time.Millisecond

func redisURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("TOLLGATE_TEST_REDIS_URL")
	if u == "" {
		t.Skip("TOLLGATE_TEST_REDIS_URL not set")
	}
	return u
}

func newRedis(t *testing.T, url string, m *limits.Metrics) *limits.Redis {
	t.Helper()
	r, err := limits.NewRedis(url, timeout, clock.Real{}, m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// tenant is a name no other test (or earlier run) uses, so tests sharing
// one Redis don't see each other's buckets.
func tenant(t *testing.T) string {
	return fmt.Sprintf("%s-%d", strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-")), time.Now().UnixNano())
}

// --- fault proxy ---

type proxy struct {
	ln     net.Listener
	target string
	delay  atomic.Int64 // added before forwarding each client write, ns
	down   atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn
}

// newProxy forwards to the Redis in url and returns the proxy and a URL
// for the same database through it.
func newProxy(t *testing.T, url string) (*proxy, string) {
	t.Helper()
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, target: opts.Addr}
	go p.serve()
	t.Cleanup(func() { ln.Close(); p.setDown(true) })
	return p, fmt.Sprintf("redis://%s/%d", ln.Addr(), opts.DB)
}

func (p *proxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if p.down.Load() {
			c.Close()
			continue
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			c.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, c, up)
		p.mu.Unlock()
		go func() { // client -> redis, with the injected delay
			buf := make([]byte, 32<<10)
			for {
				n, err := c.Read(buf)
				if err != nil {
					up.Close()
					return
				}
				time.Sleep(time.Duration(p.delay.Load()))
				if _, err := up.Write(buf[:n]); err != nil {
					c.Close()
					return
				}
			}
		}()
		go func() { _, _ = io.Copy(c, up); c.Close() }()
	}
}

// setDown drops every connection and refuses new ones (down), or lets
// them through again.
func (p *proxy) setDown(down bool) {
	p.down.Store(down)
	if down {
		p.mu.Lock()
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
		p.mu.Unlock()
	}
}

func gauge(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			m := mf.GetMetric()[0]
			return m.GetGauge().GetValue() + m.GetCounter().GetValue()
		}
	}
	return -1
}

// --- rate limits ---

// Three limiter instances (three gateways) share one bucket: together they
// admit exactly the burst, not three bursts.
func TestRateLimitIsSharedAcrossInstances(t *testing.T) {
	url := redisURL(t)
	lim := policy.Limits{RequestsPerMinute: 6, Burst: 5} // refills 1 every 10 s: nothing refills during the test
	ten := tenant(t)
	var ls []*limits.Limiter
	for range 3 {
		ls = append(ls, limits.NewLimiter(newRedis(t, url, nil), 3, nil, nil))
	}
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			r := ls[i%3].Allow(context.Background(), ten, lim)
			if r.Fallback {
				t.Error("fallback used with Redis up")
			}
			if r.Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := allowed.Load(); n != 5 {
		t.Errorf("3 instances admitted %d requests, want exactly the burst of 5", n)
	}
}

func TestRateLimitRetryAfter(t *testing.T) {
	l := limits.NewLimiter(newRedis(t, redisURL(t), nil), 1, nil, nil)
	ten, lim := tenant(t), policy.Limits{RequestsPerMinute: 60, Burst: 1}
	if r := l.Allow(context.Background(), ten, lim); !r.Allowed {
		t.Fatal("first request refused")
	}
	r := l.Allow(context.Background(), ten, lim)
	if r.Allowed || r.RetryAfter <= 0 || r.RetryAfter > time.Second {
		t.Fatalf("second request: %+v, want refused with 0 < RetryAfter <= 1s", r)
	}
}

// The fallback bucket, on its own: rate and burst divided by the expected
// number of instances. Redis points at a closed port.
func TestFallbackBucket(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := limits.NewMetrics(reg)
	clk := clock.NewFake()
	r, err := limits.NewRedis("redis://127.0.0.1:1/0", timeout, clk, m)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l := limits.NewLimiter(r, 2, clk, m)
	ten, lim := "fallback", policy.Limits{RequestsPerMinute: 120, Burst: 4} // per instance: 1/s, burst 2

	for i := range 2 {
		if res := l.Allow(context.Background(), ten, lim); !res.Allowed || !res.Fallback {
			t.Fatalf("request %d: %+v, want allowed by the fallback", i, res)
		}
	}
	res := l.Allow(context.Background(), ten, lim)
	if res.Allowed || res.RetryAfter != time.Second {
		t.Fatalf("third request: %+v, want refused with RetryAfter 1s", res)
	}
	clk.Advance(time.Second)
	if res := l.Allow(context.Background(), ten, lim); !res.Allowed {
		t.Fatalf("after 1s: %+v, want allowed", res)
	}
	if v := gauge(t, reg, "tollgate_redis_fallback_active"); v != 1 {
		t.Errorf("tollgate_redis_fallback_active = %v, want 1", v)
	}
}

// --- budgets ---

const unit = config.MicroUSD(1000) // $0.001

func budget(units int) policy.Budget {
	return policy.Budget{MonthlyUSD: unit * config.MicroUSD(units), DefaultMaxTokens: 100}
}

func newBudgets(t *testing.T, ttl time.Duration) *limits.Budgets {
	return limits.NewBudgets(newRedis(t, redisURL(t), nil), ttl, nil)
}

// 200 concurrent requests against a budget that fits 50: exactly 50 get a
// reservation, and the committed spend never exceeds the budget.
func TestBudgetUnderConcurrency(t *testing.T) {
	b := newBudgets(t, time.Minute)
	ten, now := tenant(t), time.Now()
	var ok, exceeded atomic.Int64
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			r, err := b.Reserve(context.Background(), ten, budget(50), unit, now)
			switch {
			case err == nil:
				ok.Add(1)
				if err := b.Reconcile(context.Background(), r, unit); err != nil {
					t.Error(err)
				}
			case errors.Is(err, limits.ErrBudgetExceeded):
				exceeded.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 50 || exceeded.Load() != 150 {
		t.Errorf("reserved %d, refused %d; want 50 and 150", ok.Load(), exceeded.Load())
	}
	spent, reserved, err := b.Spend(context.Background(), ten, now)
	if err != nil {
		t.Fatal(err)
	}
	if spent != 50*unit || reserved != 0 {
		t.Errorf("spent %d reserved %d, want %d and 0", spent, reserved, 50*unit)
	}
}

// Reconcile refunds the difference: reserve the cost of 1024 tokens, use
// 10, and the budget reflects 10.
func TestReconcileRefundsTheDifference(t *testing.T) {
	b := newBudgets(t, time.Minute)
	ten, now := tenant(t), time.Now()
	price := config.Price{OutputPerMTok: 10_000_000} // $10 per million output tokens
	r, err := b.Reserve(context.Background(), ten, budget(1000), price.Cost(0, 1024), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Reconcile(context.Background(), r, price.Cost(0, 10)); err != nil {
		t.Fatal(err)
	}
	spent, reserved, _ := b.Spend(context.Background(), ten, now)
	if spent != price.Cost(0, 10) || reserved != 0 {
		t.Errorf("spent %d reserved %d, want %d and 0", spent, reserved, price.Cost(0, 10))
	}
	// The refunded amount is usable again: almost the whole budget fits.
	if _, err := b.Reserve(context.Background(), ten, budget(1000), 1000*unit-spent, now); err != nil {
		t.Errorf("the refund isn't available: %v", err)
	}
}

// An instance crashes after reserving and never reconciles: the
// reservation expires, and the budget is available again after the TTL.
func TestCrashedReservationExpires(t *testing.T) {
	b := newBudgets(t, 300*time.Millisecond)
	ten, now := tenant(t), time.Now()
	if _, err := b.Reserve(context.Background(), ten, budget(1), unit, now); err != nil { // never reconciled
		t.Fatal(err)
	}
	if _, err := b.Reserve(context.Background(), ten, budget(1), unit, now); !errors.Is(err, limits.ErrBudgetExceeded) {
		t.Fatalf("second reservation: err = %v, want ErrBudgetExceeded", err)
	}
	time.Sleep(350 * time.Millisecond) // Redis TIME can't be faked
	if _, err := b.Reserve(context.Background(), ten, budget(1), unit, now); err != nil {
		t.Fatalf("after the TTL: %v, want the budget back", err)
	}
}

// Spend that arrives after its reservation expired is still recorded.
func TestLateReconcileStillCounts(t *testing.T) {
	b := newBudgets(t, 100*time.Millisecond)
	ten, now := tenant(t), time.Now()
	r, err := b.Reserve(context.Background(), ten, budget(10), unit, now)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	_, _ = b.Reserve(context.Background(), ten, budget(10), unit, now) // sweeps the expired one
	if err := b.Reconcile(context.Background(), r, 3*unit); err != nil {
		t.Fatal(err)
	}
	spent, _, _ := b.Spend(context.Background(), ten, now)
	if spent != 3*unit {
		t.Errorf("spent %d, want %d", spent, 3*unit)
	}
}

// A new month is a new key: spend resets at the boundary.
func TestMonthBoundary(t *testing.T) {
	b := newBudgets(t, time.Minute)
	ten := tenant(t)
	nov := time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)
	dec := nov.Add(2 * time.Second)
	r, err := b.Reserve(context.Background(), ten, budget(1), unit, nov)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Reconcile(context.Background(), r, unit); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Reserve(context.Background(), ten, budget(1), unit, nov); !errors.Is(err, limits.ErrBudgetExceeded) {
		t.Fatalf("November: err = %v, want exceeded", err)
	}
	if _, err := b.Reserve(context.Background(), ten, budget(1), unit, dec); err != nil {
		t.Fatalf("December: %v, want a fresh budget", err)
	}
}

// --- Redis failures ---

// Redis stops mid-test: rate limits switch to the fallback (and the gauge
// says so), budgets fail closed. When Redis is back, both recover.
func TestRedisStoppedMidTest(t *testing.T) {
	p, url := newProxy(t, redisURL(t))
	reg := prometheus.NewRegistry()
	m := limits.NewMetrics(reg)
	r := newRedis(t, url, m)
	l := limits.NewLimiter(r, 1, nil, m)
	b := limits.NewBudgets(r, time.Minute, m)
	ten, lim := tenant(t), policy.Limits{RequestsPerMinute: 6000, Burst: 100}

	if res := l.Allow(context.Background(), ten, lim); !res.Allowed || res.Fallback {
		t.Fatalf("Redis up: %+v", res)
	}
	p.setDown(true)
	for range 5 {
		if res := l.Allow(context.Background(), ten, lim); !res.Allowed || !res.Fallback {
			t.Fatalf("Redis down: %+v, want allowed by the fallback", res)
		}
	}
	if v := gauge(t, reg, "tollgate_redis_fallback_active"); v != 1 {
		t.Errorf("tollgate_redis_fallback_active = %v, want 1", v)
	}
	if _, err := b.Reserve(context.Background(), ten, budget(10), unit, time.Now()); !errors.Is(err, limits.ErrBudgetUnavailable) {
		t.Errorf("budget with Redis down: err = %v, want ErrBudgetUnavailable", err)
	}

	p.setDown(false)
	deadline := time.Now().Add(5 * time.Second) // the breaker probes again after its 1 s cooldown
	for {
		if res := l.Allow(context.Background(), ten, lim); !res.Fallback {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still on the fallback 5 s after Redis came back")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if v := gauge(t, reg, "tollgate_redis_fallback_active"); v != 0 {
		t.Errorf("tollgate_redis_fallback_active = %v after recovery, want 0", v)
	}
	if _, err := b.Reserve(context.Background(), ten, budget(10), unit, time.Now()); err != nil {
		t.Errorf("budget after recovery: %v", err)
	}
}

// A slow Redis costs a request at most the timeout, never Redis's delay.
func TestSlowRedisIsBoundedByTimeout(t *testing.T) {
	p, url := newProxy(t, redisURL(t))
	r := newRedis(t, url, nil)
	l := limits.NewLimiter(r, 1, nil, nil)
	b := limits.NewBudgets(r, time.Minute, nil)
	ten, lim := tenant(t), policy.Limits{RequestsPerMinute: 6000, Burst: 100}
	l.Allow(context.Background(), ten, lim) // connect while fast

	p.delay.Store(int64(2 * time.Second))
	for i := range 5 {
		start := time.Now()
		res := l.Allow(context.Background(), ten, lim)
		if took := time.Since(start); took > timeout+100*time.Millisecond {
			t.Errorf("call %d took %v with a 2 s Redis delay, want about the %v timeout at most", i, took, timeout)
		}
		if !res.Allowed || !res.Fallback {
			t.Errorf("call %d: %+v, want allowed by the fallback", i, res)
		}
	}
	start := time.Now()
	_, err := b.Reserve(context.Background(), ten, budget(10), unit, time.Now())
	if took := time.Since(start); took > timeout+100*time.Millisecond || !errors.Is(err, limits.ErrBudgetUnavailable) {
		t.Errorf("budget: err %v after %v, want ErrBudgetUnavailable within the timeout", err, took)
	}
}

// The exact cache's Get and Set (Stage 6) share the timeout and breaker.
func TestGetSet(t *testing.T) {
	r := newRedis(t, redisURL(t), nil)
	key := "test:" + tenant(t)
	if _, found, err := r.Get(context.Background(), key); found || err != nil {
		t.Fatalf("missing key: found %v, err %v", found, err)
	}
	if err := r.Set(context.Background(), key, []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, found, err := r.Get(context.Background(), key); !found || err != nil || string(v) != "v" {
		t.Fatalf("got %q, %v, %v", v, found, err)
	}
	dead, err := limits.NewRedis("redis://127.0.0.1:1/0", timeout, clock.Real{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	if _, _, err := dead.Get(context.Background(), key); !errors.Is(err, limits.ErrRedisDown) {
		t.Errorf("dead Redis: err = %v, want ErrRedisDown", err)
	}
}
