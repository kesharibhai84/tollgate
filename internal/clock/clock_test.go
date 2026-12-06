package clock_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
)

func TestFakeSleepAdvancesInstantly(t *testing.T) {
	f := clock.NewFake()
	start := f.Now()
	real := time.Now()

	if err := f.Sleep(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	f.Advance(time.Minute)

	if got := f.Now().Sub(start); got != time.Hour+time.Minute {
		t.Errorf("clock moved %v, want 1h1m", got)
	}
	if time.Since(real) > 100*time.Millisecond {
		t.Errorf("Fake.Sleep blocked for real")
	}
	if s := f.Sleeps(); len(s) != 1 || s[0] != time.Hour {
		t.Errorf("Sleeps() = %v, want [1h]", s)
	}
}

func TestSleepStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, c := range map[string]clock.Clock{"real": clock.Real{}, "fake": clock.NewFake()} {
		if err := c.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: Sleep on a cancelled ctx = %v, want context.Canceled", name, err)
		}
	}
}
