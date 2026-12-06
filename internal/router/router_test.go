package router_test

import (
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/router"
)

func ids(cs []router.Candidate) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.ID
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func cand(id string, in, out config.MicroUSD) router.Candidate {
	return router.Candidate{ID: id, Price: config.Price{InputPerMTok: in, OutputPerMTok: out}}
}

func TestOrdered(t *testing.T) {
	cs := []router.Candidate{cand("b", 1, 1), cand("a", 0, 0), cand("c", 9, 9)}
	if got := ids(router.Order(config.StrategyOrdered, cs, router.Estimate{}, nil)); !eq(got, []string{"b", "a", "c"}) {
		t.Errorf("ordered = %v, want the config order", got)
	}
}

func TestCheapestWeighsInputAndOutput(t *testing.T) {
	// "in" is cheap on input, "out" is cheap on output; which wins depends on the request.
	cs := []router.Candidate{cand("in", 100_000, 10_000_000), cand("out", 1_000_000, 1_000_000)}

	longAnswer := router.Order(config.StrategyCheapest, cs, router.Estimate{InputTokens: 100, OutputTokens: 1000}, nil)
	longPrompt := router.Order(config.StrategyCheapest, cs, router.Estimate{InputTokens: 100_000, OutputTokens: 10}, nil)

	if got := ids(longAnswer); !eq(got, []string{"out", "in"}) {
		t.Errorf("long answer: %v, want the cheaper-output provider first", got)
	}
	if got := ids(longPrompt); !eq(got, []string{"in", "out"}) {
		t.Errorf("long prompt: %v, want the cheaper-input provider first", got)
	}
}

func TestCheapestTiesKeepConfigOrder(t *testing.T) {
	cs := []router.Candidate{cand("x", 5, 5), cand("y", 5, 5), cand("z", 1, 1)}
	if got := ids(router.Order(config.StrategyCheapest, cs, router.Estimate{InputTokens: 1, OutputTokens: 1}, nil)); !eq(got, []string{"z", "x", "y"}) {
		t.Errorf("got %v, want z then x, y in config order", got)
	}
}

func TestFastestTriesUnmeasuredFirst(t *testing.T) {
	cs := []router.Candidate{cand("slow", 0, 0), cand("fast", 0, 0), cand("new", 0, 0)}
	ttft := map[string]time.Duration{"slow": 900 * time.Millisecond, "fast": 100 * time.Millisecond}
	if got := ids(router.Order(config.StrategyFastest, cs, router.Estimate{}, ttft)); !eq(got, []string{"new", "fast", "slow"}) {
		t.Errorf("got %v, want the unmeasured provider first, then by TTFT", got)
	}
}

func TestOrderDoesNotModifyInput(t *testing.T) {
	cs := []router.Candidate{cand("b", 2, 2), cand("a", 1, 1)}
	router.Order(config.StrategyCheapest, cs, router.Estimate{InputTokens: 1}, nil)
	if cs[0].ID != "b" {
		t.Errorf("input was reordered: %v", ids(cs))
	}
}

func TestLatencyEWMA(t *testing.T) {
	l := router.NewLatency(0.5)
	l.Observe("p", 100*time.Millisecond) // first sample is taken as is
	l.Observe("p", 300*time.Millisecond) // 100 + 0.5*(300-100) = 200
	if got := l.Snapshot()["p"]; got != 200*time.Millisecond {
		t.Errorf("EWMA = %v, want 200ms", got)
	}
}
