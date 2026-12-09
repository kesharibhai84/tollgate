// Package policy decides, per tenant, which providers a request may reach
// (DESIGN.md §6.3, §6.4), and guards every egress call against that
// decision.
//
// Everything here fails closed:
//   - Unknown fields are errors, so a typo can't become "no restriction".
//   - An empty allowed_regions allows nothing.
//   - A tenant without a policy is refused.
//   - A missing Decision blocks the call.
package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/kesharibhai84/tollgate/internal/config"
)

// Mode says whether a policy blocks or only records what it would block.
type Mode string

const (
	ModeEnforce Mode = "enforce" // refuse calls the policy doesn't allow
	ModeRecord  Mode = "record"  // shadow mode: allow them, but log and count them
)

// Policy is one tenant's policy file. Only fields that are enforced are
// accepted (decision 17).
type Policy struct {
	Tenant    string    `yaml:"tenant" json:"tenant"`
	Mode      Mode      `yaml:"mode" json:"mode"` // default enforce
	Residency Residency `yaml:"residency" json:"residency"`
	Limits    *Limits   `yaml:"limits" json:"limits,omitempty"` // nil: no rate limit (decision 23)
	Budget    *Budget   `yaml:"budget" json:"budget,omitempty"` // nil: no budget (decision 23)
	Cache     *Cache    `yaml:"cache" json:"cache,omitempty"`   // nil: no caching (decision 31)
}

// Cache says which caches may answer a tenant's requests (DESIGN.md §6.7).
// Everything is off unless switched on (decision 31).
type Cache struct {
	Exact    bool `yaml:"exact" json:"exact"`
	Semantic bool `yaml:"semantic" json:"semantic"`
	// Sampled also caches requests that aren't at temperature 0, whose
	// answers would normally vary (decision 32).
	Sampled bool `yaml:"sampled" json:"sampled"`
}

// Limits is a tenant's request rate limit, shared by all gateway instances
// (DESIGN.md §6.2): a token bucket refilled at RequestsPerMinute, holding
// at most Burst requests.
type Limits struct {
	RequestsPerMinute int `yaml:"requests_per_minute" json:"requests_per_minute"`
	Burst             int `yaml:"burst" json:"burst"`
}

// Budget is a tenant's monthly spend limit (DESIGN.md §6.2).
type Budget struct {
	MonthlyUSD config.MicroUSD `yaml:"monthly_usd" json:"monthly_usd"`
	// DefaultMaxTokens is sent upstream when a request has no max_tokens,
	// so every reservation is bounded.
	DefaultMaxTokens int `yaml:"default_max_tokens" json:"default_max_tokens"`
}

// Residency says where a tenant's prompts may be processed.
type Residency struct {
	// AllowedRegions are the provider regions allowed. Empty allows nothing.
	AllowedRegions []string `yaml:"allowed_regions" json:"allowed_regions"`
	// DenyProviders are refused whatever their region: deny wins over allow.
	DenyProviders []string `yaml:"deny_providers" json:"deny_providers"`
}

var (
	// ErrNoPolicy: the tenant has a key but no policy file. The API answers 403.
	ErrNoPolicy = errors.New("no policy for this tenant")
	// ErrDenied: none of the model's providers is allowed. The API answers 403.
	ErrDenied = errors.New("no provider of this model is allowed by the tenant's policy")
	// ErrEgressBlocked: the guard refused a call. It should never happen
	// unless a reload tightened the policy mid-request; anything else is a bug.
	ErrEgressBlocked = errors.New("egress blocked by policy")
	// ErrNoDecision: a call was made without a Decision in its context.
	ErrNoDecision = errors.New("no policy decision in the request context")
)

// validName is the shape of tenant and region names.
var validName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Parse decodes and validates one policy file.
func Parse(r io.Reader) (*Policy, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var p Policy
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("policy file is empty")
		}
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("a policy file must be a single YAML document")
	}
	if p.Mode == "" {
		p.Mode = ModeEnforce // the safe default
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func (p *Policy) validate() error {
	var errs []error
	switch {
	case p.Tenant == "":
		errs = append(errs, errors.New("tenant is required"))
	case !validName.MatchString(p.Tenant):
		errs = append(errs, fmt.Errorf("tenant %q: use lowercase letters, digits and dashes", p.Tenant))
	}
	if p.Mode != ModeEnforce && p.Mode != ModeRecord {
		errs = append(errs, fmt.Errorf("mode must be enforce or record, got %q", p.Mode))
	}
	for _, r := range p.Residency.AllowedRegions {
		if !validName.MatchString(r) {
			errs = append(errs, fmt.Errorf("residency.allowed_regions: invalid region %q", r))
		}
	}
	for _, id := range p.Residency.DenyProviders {
		if id == "" {
			errs = append(errs, errors.New("residency.deny_providers: empty provider id"))
		}
	}
	if l := p.Limits; l != nil && (l.RequestsPerMinute < 1 || l.Burst < 1) {
		errs = append(errs, errors.New("limits: requests_per_minute and burst are required and must be >= 1"))
	}
	if b := p.Budget; b != nil && b.DefaultMaxTokens < 1 {
		errs = append(errs, errors.New("budget: default_max_tokens is required and must be >= 1"))
	}
	if c := p.Cache; c != nil && c.Sampled && !c.Exact && !c.Semantic {
		errs = append(errs, errors.New("cache: sampled needs exact or semantic"))
	}
	return errors.Join(errs...)
}

// Snapshot is an immutable, validated set of policies: every request
// evaluates against exactly one snapshot (DESIGN.md §6.3).
type Snapshot struct {
	version   string
	seq       uint64 // set by Store.Set: the order in which snapshots went live
	decisions map[string]Decision
}

// NewSnapshot validates ps and builds a snapshot. The policies are copied:
// changing them afterwards changes nothing here.
func NewSnapshot(ps ...*Policy) (*Snapshot, error) {
	s := &Snapshot{decisions: make(map[string]Decision, len(ps))}
	canon := make([]Policy, 0, len(ps))
	for _, orig := range ps {
		p := *orig
		if p.Mode == "" {
			p.Mode = ModeEnforce // the safe default, as in Parse
		}
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("tenant %q: %w", p.Tenant, err)
		}
		if _, dup := s.decisions[p.Tenant]; dup {
			return nil, fmt.Errorf("tenant %q has more than one policy", p.Tenant)
		}
		mode := p.Mode
		d := Decision{tenant: p.Tenant, mode: mode, regions: set(p.Residency.AllowedRegions), deny: set(p.Residency.DenyProviders)}
		if p.Limits != nil {
			l := *p.Limits
			d.limits = &l
		}
		if p.Budget != nil {
			b := *p.Budget
			d.budget = &b
		}
		if p.Cache != nil {
			d.cache = *p.Cache
		}
		s.decisions[p.Tenant] = d
		var cache *Cache
		if d.cache != (Cache{}) {
			cache = &d.cache
		}
		canon = append(canon, Policy{Tenant: p.Tenant, Mode: mode, Residency: Residency{
			AllowedRegions: sorted(d.regions), DenyProviders: sorted(d.deny)}, Limits: d.limits, Budget: d.budget, Cache: cache})
	}
	slices.SortFunc(canon, func(a, b Policy) int { return cmpString(a.Tenant, b.Tenant) })
	b, err := json.Marshal(canon)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	s.version = hex.EncodeToString(sum[:6]) // 12 hex chars: enough to tell versions apart in logs
	for t, d := range s.decisions {
		d.version = s.version
		s.decisions[t] = d
	}
	return s, nil
}

// Version identifies the snapshot's content: the same policies always get
// the same version. It is logged with every request (the audit trail).
func (s *Snapshot) Version() string { return s.version }

// Seq is the order in which snapshots were installed by a Store; 0 for a
// snapshot that was never installed.
func (s *Snapshot) Seq() uint64 { return s.seq }

// Evaluate returns the tenant's Decision, or ErrNoPolicy.
func (s *Snapshot) Evaluate(tenant string) (Decision, error) {
	d, ok := s.decisions[tenant]
	if !ok {
		return Decision{}, fmt.Errorf("%w: %q", ErrNoPolicy, tenant)
	}
	return d, nil
}

// Decision is what a policy says about one tenant. It is a value with
// unexported fields that are never written after NewSnapshot, so it can't
// be changed by the code it is passed to. The zero Decision allows nothing.
type Decision struct {
	tenant, version string
	mode            Mode
	regions, deny   map[string]struct{}
	limits          *Limits // never written after NewSnapshot; returned by value
	budget          *Budget
	cache           Cache
}

func (d Decision) Tenant() string  { return d.tenant }
func (d Decision) Version() string { return d.version }
func (d Decision) Mode() Mode      { return d.mode }

// Limits returns the tenant's rate limit; false if it has none.
func (d Decision) Limits() (Limits, bool) {
	if d.limits == nil {
		return Limits{}, false
	}
	return *d.limits, true
}

// Budget returns the tenant's monthly budget; false if it has none.
func (d Decision) Budget() (Budget, bool) {
	if d.budget == nil {
		return Budget{}, false
	}
	return *d.budget, true
}

// Cache returns which caches the tenant has switched on (all off by default).
func (d Decision) Cache() Cache { return d.cache }

// Allows reports whether the policy allows a provider in region. In record
// mode the answer is the same; callers decide what record mode does with it.
func (d Decision) Allows(providerID, region string) bool {
	if _, denied := d.deny[providerID]; denied {
		return false // deny wins over allow
	}
	_, ok := d.regions[region]
	return ok
}

type decisionKey struct{}

// WithDecision attaches the request's pinned Decision to ctx.
func WithDecision(ctx context.Context, d Decision) context.Context {
	return context.WithValue(ctx, decisionKey{}, d)
}

// DecisionFrom returns the request's pinned Decision.
func DecisionFrom(ctx context.Context) (Decision, bool) {
	d, ok := ctx.Value(decisionKey{}).(Decision)
	return d, ok
}

func set(xs []string) map[string]struct{} {
	m := make(map[string]struct{}, len(xs))
	for _, x := range xs {
		m[x] = struct{}{}
	}
	return m
}

func sorted(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func cmpString(a, b string) int { return strings.Compare(a, b) }
