package limits_test

import (
	"context"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// The experiment behind ADR-0006: the same 30 concurrent requests from 3
// instances against a burst of 5, with a check-then-set limiter (read the
// tokens, then write them back minus one, as two commands) instead of the
// Lua script. Its result depends on scheduling, so it reports rather than
// asserts, and runs only when asked:
//
//	TOLLGATE_EXPERIMENTS=1 go test -count=20 -run Naive -v ./internal/limits
func TestNaiveCheckThenSetOvershoots(t *testing.T) {
	if os.Getenv("TOLLGATE_EXPERIMENTS") == "" {
		t.Skip("set TOLLGATE_EXPERIMENTS=1 to run")
	}
	opts, err := redis.ParseURL(redisURL(t))
	if err != nil {
		t.Fatal(err)
	}
	opts.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	var cs []*redis.Client
	for range 3 {
		c := redis.NewClient(opts)
		t.Cleanup(func() { c.Close() })
		cs = append(cs, c)
	}
	const burst = 5
	key := "naive:" + tenant(t)
	ctx := context.Background()
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			c := cs[i%3]
			tokens := burst
			if v, err := c.Get(ctx, key).Result(); err == nil {
				tokens, _ = strconv.Atoi(v)
			}
			if tokens >= 1 {
				c.Set(ctx, key, tokens-1, 0)
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	cs[0].Del(ctx, key)
	t.Logf("check-then-set admitted %d against a burst of %d: overshoot %d", allowed.Load(), burst, allowed.Load()-burst)
}
