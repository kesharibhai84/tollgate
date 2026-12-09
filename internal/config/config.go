// Package config loads the gateway's YAML configuration (decision 13).
//
// Parsing is strict, for the same reason as the policy file (DESIGN.md
// §6.4): an unknown field is an error, so a typo such as "max_retires" can't
// silently fall back to a default. Defaults are applied after parsing, then
// the whole file is validated; a config that loads is a config that runs.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the whole file.
type Config struct {
	Server     Server           `yaml:"server"`
	Providers  []Provider       `yaml:"providers"`
	Models     map[string]Model `yaml:"models"`
	Resilience Resilience       `yaml:"resilience"`
	Policy     Policy           `yaml:"policy"`
	Auth       Auth             `yaml:"auth"`
	Redis      Redis            `yaml:"redis"`
	Limits     Limits           `yaml:"limits"`
	Cache      Cache            `yaml:"cache"`
}

// Cache configures the exact and semantic caches (DESIGN.md §6.7). Which
// tenants use them is set in their policy files (decision 31).
type Cache struct {
	ExactTTL    time.Duration `yaml:"exact_ttl"`    // how long an exact entry lives in Redis
	SemanticTTL time.Duration `yaml:"semantic_ttl"` // how long a semantic entry lives in Postgres
	// Embedder is the model for the semantic cache; without one there is no
	// semantic cache, whatever the policies say.
	Embedder *Embedder `yaml:"embedder"`
	// SemanticThreshold is the cosine similarity at or above which a stored
	// answer is served. Required with an embedder, with no default: it is
	// chosen from eval/semantic-cache, for this embedder.
	SemanticThreshold float64       `yaml:"semantic_threshold"`
	EmbedTimeout      time.Duration `yaml:"embed_timeout"`  // a slower embedder counts as down (decision 38)
	LookupTimeout     time.Duration `yaml:"lookup_timeout"` // per Postgres lookup or insert
}

// Embedder is an Ollama embedding model (decision 37).
type Embedder struct {
	ID      string `yaml:"id"`
	BaseURL string `yaml:"base_url"`
	Model   string `yaml:"model"`
	Region  string `yaml:"region"` // declared, like a provider's (decision 18)
	Prefix  string `yaml:"prefix"` // put before every text, e.g. "clustering: "
}

// Redis is where rate limits and budgets are shared (DESIGN.md §6.2).
type Redis struct {
	URLEnv  string        `yaml:"url_env"` // environment variable holding the Redis URL
	Timeout time.Duration `yaml:"timeout"` // per call; a slower Redis counts as down (decision 29)
}

// Limits configures rate limiting and budgets.
type Limits struct {
	// ExpectedInstances divides a tenant's rate limit for the in-process
	// fallback used while Redis is down (ADR-0007), so N instances together
	// still allow about the configured rate.
	ExpectedInstances int `yaml:"expected_instances"`
	// BudgetReservationTTL is how long a budget reservation lives if its
	// request never reconciles it, for example because the instance crashed.
	BudgetReservationTTL time.Duration `yaml:"budget_reservation_ttl"`
}

// Policy says where the tenant policy files are (decision 16).
type Policy struct {
	// Dir holds one <tenant>.yaml per tenant. A relative path is relative to
	// the config file's directory, so the gateway can be started from anywhere.
	Dir string `yaml:"dir"`
	// ReloadInterval is how often the directory is checked for changes
	// (SIGHUP also triggers a reload).
	ReloadInterval time.Duration `yaml:"reload_interval"`
}

// Auth configures API key checks (decision 19).
type Auth struct {
	DatabaseURLEnv   string        `yaml:"database_url_env"`   // environment variable holding the Postgres URL; never the URL itself
	CacheTTL         time.Duration `yaml:"cache_ttl"`          // how long a valid key is trusted without asking Postgres
	NegativeCacheTTL time.Duration `yaml:"negative_cache_ttl"` // how long an unknown or revoked key is remembered
	StaleTTL         time.Duration `yaml:"stale_ttl"`          // how long a cached valid key keeps working while Postgres fails
}

type Server struct {
	Addr              string        `yaml:"addr"`
	RequestTimeout    time.Duration `yaml:"request_timeout"`
	StreamIdleTimeout time.Duration `yaml:"stream_idle_timeout"`
	MaxBodyBytes      int64         `yaml:"max_body_bytes"`
}

// Provider types.
const (
	TypeOpenAICompat = "openai_compat"
	TypeOllama       = "ollama"
	TypeGemini       = "gemini"
)

// Provider is one upstream endpoint.
type Provider struct {
	ID        string `yaml:"id"`
	Type      string `yaml:"type"`
	BaseURL   string `yaml:"base_url"`    // gemini: optional, defaults to the public API
	Model     string `yaml:"model"`       // upstream model name; required for ollama and gemini
	APIKeyEnv string `yaml:"api_key_env"` // name of the environment variable holding the key; never the key itself
	// Region is where the provider processes requests, as declared by the
	// operator (decision 18). Residency policies match on it.
	Region string `yaml:"region"`
	Price  Price  `yaml:"price"`
}

// Price is what a provider charges, per million tokens.
type Price struct {
	InputPerMTok  MicroUSD `yaml:"input_per_mtok"`
	OutputPerMTok MicroUSD `yaml:"output_per_mtok"`
}

// Routing strategies.
const (
	StrategyOrdered  = "ordered"  // the candidates' order in the file
	StrategyCheapest = "cheapest" // by price
	StrategyFastest  = "fastest"  // by measured time to first token
)

// Model is a name clients can request, and the providers that can serve it.
// "auto:<task>" names are the task-based routes (DESIGN.md §6.5).
type Model struct {
	Strategy   string   `yaml:"strategy"`
	Candidates []string `yaml:"candidates"` // provider IDs
}

type Resilience struct {
	MaxRetries *int `yaml:"max_retries"` // per candidate; a pointer so an explicit 0 isn't replaced by the default
	// AttemptTimeout bounds one attempt's wait for its first token (the whole
	// answer, for non-streaming requests). When it fires, the attempt counts
	// as a timeout and the executor retries or fails over (DESIGN.md §6.1).
	AttemptTimeout time.Duration `yaml:"attempt_timeout"`
	BackoffBase    time.Duration `yaml:"backoff_base"`
	BackoffMax     time.Duration `yaml:"backoff_max"`
	RetryBudget    RetryBudget   `yaml:"retry_budget"`
	Breaker        Breaker       `yaml:"breaker"`
}

// RetryBudget caps retries at Ratio of the request rate, plus a burst of
// MaxTokens (DESIGN.md §6.6).
type RetryBudget struct {
	Ratio     float64 `yaml:"ratio"`
	MaxTokens float64 `yaml:"max_tokens"`
}

// Breaker configures every provider's circuit breaker (decision 14).
type Breaker struct {
	Enabled        *bool         `yaml:"enabled"`
	Window         time.Duration `yaml:"window"`
	Buckets        int           `yaml:"buckets"`
	MinRequests    int           `yaml:"min_requests"`
	FailureRate    float64       `yaml:"failure_rate"`
	Cooldown       time.Duration `yaml:"cooldown"`
	HalfOpenProbes int           `yaml:"half_open_probes"`
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, err := Parse(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !filepath.IsAbs(cfg.Policy.Dir) {
		cfg.Policy.Dir = filepath.Join(filepath.Dir(path), cfg.Policy.Dir)
	}
	return cfg, nil
}

// Parse decodes, applies defaults and validates.
func Parse(r io.Reader) (*Config, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("config must be a single YAML document")
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	if c.Server.Addr == "" {
		c.Server.Addr = ":8080"
	}
	def(&c.Server.RequestTimeout, 30*time.Second)
	def(&c.Server.StreamIdleTimeout, 30*time.Second)
	if c.Server.MaxBodyBytes == 0 {
		c.Server.MaxBodyBytes = 1 << 20
	}
	for name, m := range c.Models {
		if m.Strategy == "" {
			m.Strategy = StrategyOrdered
			c.Models[name] = m
		}
	}
	r := &c.Resilience
	if r.MaxRetries == nil {
		one := 1
		r.MaxRetries = &one
	}
	def(&r.AttemptTimeout, 10*time.Second)
	def(&r.BackoffBase, 50*time.Millisecond)
	def(&r.BackoffMax, time.Second)
	if r.RetryBudget.Ratio == 0 {
		r.RetryBudget.Ratio = 0.1
	}
	if r.RetryBudget.MaxTokens == 0 {
		r.RetryBudget.MaxTokens = 10
	}
	def(&c.Policy.ReloadInterval, 5*time.Second)
	if c.Auth.DatabaseURLEnv == "" {
		c.Auth.DatabaseURLEnv = "DATABASE_URL"
	}
	def(&c.Auth.CacheTTL, 30*time.Second)
	def(&c.Auth.NegativeCacheTTL, 5*time.Second)
	def(&c.Auth.StaleTTL, 5*time.Minute)
	if c.Redis.URLEnv == "" {
		c.Redis.URLEnv = "REDIS_URL"
	}
	def(&c.Redis.Timeout, 50*time.Millisecond)
	if c.Limits.ExpectedInstances == 0 {
		c.Limits.ExpectedInstances = 1
	}
	def(&c.Limits.BudgetReservationTTL, 10*time.Minute)
	def(&c.Cache.ExactTTL, time.Hour)
	def(&c.Cache.SemanticTTL, 24*time.Hour)
	def(&c.Cache.EmbedTimeout, 500*time.Millisecond)
	def(&c.Cache.LookupTimeout, 200*time.Millisecond)
	b := &r.Breaker
	if b.Enabled == nil {
		on := true
		b.Enabled = &on
	}
	def(&b.Window, 10*time.Second)
	if b.Buckets == 0 {
		b.Buckets = 10
	}
	if b.MinRequests == 0 {
		b.MinRequests = 10
	}
	if b.FailureRate == 0 {
		b.FailureRate = 0.5
	}
	def(&b.Cooldown, 30*time.Second)
	if b.HalfOpenProbes == 0 {
		b.HalfOpenProbes = 3
	}
}

func (c *Config) validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.Server.RequestTimeout < 0 || c.Server.StreamIdleTimeout < 0 || c.Server.MaxBodyBytes < 0 {
		bad("server: timeouts and max_body_bytes must not be negative")
	}

	ids := map[string]bool{}
	if len(c.Providers) == 0 {
		bad("providers: at least one is required")
	}
	for i, p := range c.Providers {
		where := fmt.Sprintf("providers[%d] (%s)", i, p.ID)
		switch {
		case p.ID == "":
			bad("providers[%d]: id is required", i)
		case ids[p.ID]:
			bad("%s: duplicate id", where)
		}
		ids[p.ID] = true
		switch p.Type {
		case TypeOpenAICompat, TypeOllama:
			if p.BaseURL == "" {
				bad("%s: base_url is required for type %s", where, p.Type)
			}
		case TypeGemini:
		default:
			bad("%s: type must be %s, %s or %s, got %q", where, TypeOpenAICompat, TypeOllama, TypeGemini, p.Type)
		}
		if (p.Type == TypeOllama || p.Type == TypeGemini) && p.Model == "" {
			bad("%s: model is required for type %s", where, p.Type)
		}
		if p.Type == TypeGemini && p.APIKeyEnv == "" {
			bad("%s: api_key_env is required for type gemini", where)
		}
		if !validName.MatchString(p.Region) {
			bad("%s: region is required: lowercase letters, digits and dashes, like jp or us-east (got %q)", where, p.Region)
		}
	}

	if len(c.Models) == 0 {
		bad("models: at least one is required")
	}
	names := make([]string, 0, len(c.Models))
	for name := range c.Models {
		names = append(names, name)
	}
	slices.Sort(names) // errors in a stable order
	for _, name := range names {
		m := c.Models[name]
		if !slices.Contains([]string{StrategyOrdered, StrategyCheapest, StrategyFastest}, m.Strategy) {
			bad("models.%s: strategy must be ordered, cheapest or fastest, got %q", name, m.Strategy)
		}
		if len(m.Candidates) == 0 {
			bad("models.%s: at least one candidate is required", name)
		}
		seen := map[string]bool{}
		for _, id := range m.Candidates {
			if !ids[id] {
				bad("models.%s: candidate %q is not a provider id", name, id)
			}
			if seen[id] {
				bad("models.%s: candidate %q is listed twice", name, id)
			}
			seen[id] = true
		}
	}

	r := c.Resilience
	if *r.MaxRetries < 0 {
		bad("resilience.max_retries must not be negative")
	}
	if r.AttemptTimeout < 0 {
		bad("resilience.attempt_timeout must not be negative")
	}
	if r.BackoffBase < 0 || r.BackoffMax < r.BackoffBase {
		bad("resilience: need 0 <= backoff_base <= backoff_max")
	}
	if r.RetryBudget.Ratio < 0 || r.RetryBudget.Ratio > 1 || r.RetryBudget.MaxTokens < 0 {
		bad("resilience.retry_budget: ratio must be in [0, 1] and max_tokens >= 0")
	}
	b := r.Breaker
	if b.Window <= 0 || b.Buckets < 1 || b.Window < time.Duration(b.Buckets)*time.Millisecond {
		bad("resilience.breaker: window must be positive and at least 1ms per bucket")
	}
	if b.MinRequests < 1 || b.HalfOpenProbes < 1 || b.Cooldown <= 0 {
		bad("resilience.breaker: min_requests and half_open_probes must be >= 1, cooldown > 0")
	}
	if b.FailureRate <= 0 || b.FailureRate > 1 {
		bad("resilience.breaker.failure_rate must be in (0, 1]")
	}

	if c.Policy.Dir == "" {
		bad("policy.dir is required: without policies no request can be served")
	}
	if c.Policy.ReloadInterval < time.Second {
		bad("policy.reload_interval must be at least 1s")
	}
	a := c.Auth
	if a.CacheTTL < 0 || a.NegativeCacheTTL < 0 || a.StaleTTL < a.CacheTTL {
		bad("auth: TTLs must not be negative, and stale_ttl must be >= cache_ttl")
	}
	if c.Redis.Timeout <= 0 {
		bad("redis.timeout must be positive")
	}
	if c.Limits.ExpectedInstances < 1 || c.Limits.BudgetReservationTTL <= 0 {
		bad("limits: expected_instances must be >= 1 and budget_reservation_ttl positive")
	}
	cc := c.Cache
	if cc.ExactTTL <= 0 || cc.SemanticTTL <= 0 || cc.EmbedTimeout <= 0 || cc.LookupTimeout <= 0 {
		bad("cache: TTLs and timeouts must be positive")
	}
	if e := cc.Embedder; e != nil {
		if e.ID == "" || e.BaseURL == "" || e.Model == "" || e.Region == "" {
			bad("cache.embedder: id, base_url, model and region are required")
		}
		if cc.SemanticThreshold <= 0 || cc.SemanticThreshold > 1 {
			bad("cache.semantic_threshold is required with an embedder, in (0, 1]: choose it with eval/semantic-cache")
		}
	} else if cc.SemanticThreshold != 0 {
		bad("cache.semantic_threshold is set but there is no cache.embedder")
	}
	return errors.Join(errs...)
}

// Cost is the price of a call, rounded up to the next micro-dollar so that
// many small calls can't each round down to free. Prices are per million
// tokens; the arithmetic stays in integers (ADR-0012).
func (p Price) Cost(inputTokens, outputTokens int64) MicroUSD {
	n := int64(p.InputPerMTok)*inputTokens + int64(p.OutputPerMTok)*outputTokens
	return MicroUSD((n + 999_999) / 1_000_000)
}

// validName is the shape of region names (and tenant names in policies).
var validName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// MicroUSD is an amount of money in millionths of a US dollar (ADR-0012:
// money is an integer, never a float). In YAML it is written as a decimal
// such as 0.075, and parsed exactly from its text.
type MicroUSD int64

// UnmarshalYAML parses the node's literal text, so 0.1 stays exactly
// 100000 instead of passing through a float64.
func (m *MicroUSD) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseMicroUSD(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*m = v
	return nil
}

// ParseMicroUSD parses a non-negative decimal with at most 6 decimal places.
func ParseMicroUSD(s string) (MicroUSD, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 6 || strings.ContainsAny(whole+frac, "+-eE") {
		return 0, fmt.Errorf("invalid price %q: want a decimal like 0.075, at most 6 decimal places", s)
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid price %q", s)
	}
	f := int64(0)
	if frac != "" {
		f, err = strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid price %q", s)
		}
	}
	if w > (1<<62)/1_000_000 {
		return 0, fmt.Errorf("price %q is too large", s)
	}
	return MicroUSD(w*1_000_000 + f), nil
}
