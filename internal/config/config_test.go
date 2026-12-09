package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/config"
)

const minimal = `
providers:
  - id: mock-jp
    type: openai_compat
    base_url: http://127.0.0.1:8081
    region: jp
models:
  chat-default:
    candidates: [mock-jp]
policy:
  dir: tenants
`

func parse(t *testing.T, yml string) (*config.Config, error) {
	t.Helper()
	return config.Parse(strings.NewReader(yml))
}

func TestDefaults(t *testing.T) {
	cfg, err := parse(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Resilience
	if *r.MaxRetries != 1 || r.BackoffBase != 50*time.Millisecond || r.RetryBudget.Ratio != 0.1 ||
		!*r.Breaker.Enabled || r.Breaker.MinRequests != 10 || r.Breaker.Cooldown != 30*time.Second {
		t.Errorf("resilience defaults = %+v (breaker %+v)", r, r.Breaker)
	}
	if cfg.Policy.ReloadInterval != 5*time.Second || cfg.Auth.DatabaseURLEnv != "DATABASE_URL" || cfg.Auth.CacheTTL != 30*time.Second {
		t.Errorf("policy or auth defaults wrong: %+v %+v", cfg.Policy, cfg.Auth)
	}
	if cfg.Models["chat-default"].Strategy != config.StrategyOrdered || cfg.Server.RequestTimeout != 30*time.Second {
		t.Errorf("model or server defaults wrong: %+v %+v", cfg.Models, cfg.Server)
	}
}

// An explicit 0 must survive defaulting: "never retry" is a valid choice.
func TestExplicitZeroRetriesAndDisabledBreaker(t *testing.T) {
	cfg, err := parse(t, minimal+"resilience:\n  max_retries: 0\n  breaker:\n    enabled: false\n")
	if err != nil {
		t.Fatal(err)
	}
	if *cfg.Resilience.MaxRetries != 0 || *cfg.Resilience.Breaker.Enabled {
		t.Errorf("got max_retries=%d enabled=%v, want 0 and false", *cfg.Resilience.MaxRetries, *cfg.Resilience.Breaker.Enabled)
	}
}

func TestRejected(t *testing.T) {
	cases := map[string]struct{ yml, wantErr string }{
		"typo in a field name":       {minimal + "resilience:\n  max_retires: 3\n", "max_retires"},
		"unknown candidate":          {strings.Replace(minimal, "[mock-jp]", "[mock-jp, mock-xx]", 1), `"mock-xx" is not a provider id`},
		"duplicate candidate":        {strings.Replace(minimal, "[mock-jp]", "[mock-jp, mock-jp]", 1), "listed twice"},
		"bad strategy":               {strings.Replace(minimal, "    candidates: [mock-jp]\n", "    candidates: [mock-jp]\n    strategy: random\n", 1), "strategy must be"},
		"bad provider type":          {strings.Replace(minimal, "openai_compat", "openai", 1), "type must be"},
		"gemini without key env":     {strings.Replace(minimal, "models:", "  - id: g\n    type: gemini\n    model: m\n    region: global\nmodels:", 1), "api_key_env is required"},
		"provider without region":    {strings.Replace(minimal, "    region: jp\n", "", 1), "region is required"},
		"embedder without threshold": {minimal + "cache:\n  embedder: {id: e, base_url: http://x, model: m, region: local}\n", "semantic_threshold is required"},
		"threshold without embedder": {minimal + "cache:\n  semantic_threshold: 0.9\n", "no cache.embedder"},
		"embedder without region":    {minimal + "cache:\n  embedder: {id: e, base_url: http://x, model: m}\n  semantic_threshold: 0.9\n", "region are required"},
		"region with capitals":       {strings.Replace(minimal, "region: jp", "region: JP", 1), "region is required"},
		"no policy dir":              {strings.Replace(minimal, "policy:\n  dir: tenants\n", "", 1), "policy.dir is required"},
		"failure rate above 1":       {minimal + "resilience:\n  breaker:\n    failure_rate: 1.5\n", "failure_rate"},
		"two documents":              {minimal + "---\n" + minimal, "single YAML document"},
		"empty":                      {"", "empty"},
		"price with 7 decimals": {strings.Replace(minimal, "    base_url: http://127.0.0.1:8081\n",
			"    base_url: http://127.0.0.1:8081\n    price: {input_per_mtok: 0.0000001}\n", 1), "invalid price"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, tc.yml)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestPricesAreExact(t *testing.T) {
	cases := map[string]config.MicroUSD{"0": 0, "0.1": 100_000, "0.075": 75_000, "2.5": 2_500_000, "0.000001": 1, "15": 15_000_000}
	for in, want := range cases {
		got, err := config.ParseMicroUSD(in)
		if err != nil || got != want {
			t.Errorf("ParseMicroUSD(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"-1", "1e3", ".5", "abc", "1.2.3", "+1"} {
		if _, err := config.ParseMicroUSD(in); err == nil {
			t.Errorf("ParseMicroUSD(%q) accepted, want an error", in)
		}
	}
}

func TestPriceFromYAMLKeepsItsDecimalText(t *testing.T) {
	cfg, err := parse(t, strings.Replace(minimal, "    base_url: http://127.0.0.1:8081\n",
		"    base_url: http://127.0.0.1:8081\n    price: {input_per_mtok: 0.10, output_per_mtok: 0.40}\n", 1))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Providers[0].Price; p.InputPerMTok != 100_000 || p.OutputPerMTok != 400_000 {
		t.Errorf("price = %+v, want 100000 / 400000 micro-USD", p)
	}
}

func TestCostIsExactAndRoundsUp(t *testing.T) {
	p := config.Price{InputPerMTok: 150_000, OutputPerMTok: 600_000} // $0.15 and $0.60 per million
	cases := []struct {
		in, out int64
		want    config.MicroUSD
	}{
		{0, 0, 0},
		{1_000_000, 0, 150_000},
		{0, 1_000_000, 600_000},
		{1000, 500, 450}, // 1000 × 0.15 µ$ + 500 × 0.60 µ$
		{1, 0, 1},        // 0.15 µ$ rounds up to 1, never down to free
	}
	for _, c := range cases {
		if got := p.Cost(c.in, c.out); got != c.want {
			t.Errorf("Cost(%d, %d) = %d, want %d", c.in, c.out, got, c.want)
		}
	}
}
