// Package cache answers repeated requests without calling a provider
// (DESIGN.md §6.7): an exact cache in Redis, and a semantic cache that
// matches a new question to a stored one by embedding similarity.
//
// Two rules hold on every path:
//   - An entry is served only if the provider and region that produced it
//     are allowed for the request now (decision 34), by the same verdict
//     the egress guard uses.
//   - A cache failure is a miss (decision 38). The cache never fails a
//     request.
package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/resilience"
)

// Entry is a stored answer with where it was produced: the residency
// evidence, checked again every time it is served.
type Entry struct {
	Response *openai.ChatResponse `json:"response"`
	Provider string               `json:"provider"`
	Region   string               `json:"region"`
	Created  time.Time            `json:"created"`
}

// KV stores exact entries (Redis, through limits.Redis).
type KV interface {
	Get(ctx context.Context, key string) (val []byte, found bool, err error)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
}

// Match is a stored entry and its cosine similarity to the query.
type Match struct {
	Entry      Entry
	Similarity float64
}

// Vectors stores semantic entries (Postgres with pgvector).
type Vectors interface {
	// Nearest returns up to k unexpired entries of (tenant, scope), most
	// similar first.
	Nearest(ctx context.Context, tenant string, scope []byte, v []float32, k int) ([]Match, error)
	Insert(ctx context.Context, tenant string, scope []byte, v []float32, e Entry, ttl time.Duration) error
}

// Kind says which cache answered.
type Kind string

const (
	KindExact    Kind = "exact"
	KindSemantic Kind = "semantic"
)

// Options configures a Cache. KV, Vectors and Embedder may be nil: that
// cache is then off for everyone.
type Options struct {
	KV       KV
	Vectors  Vectors
	Embedder provider.Embedder // already wrapped in policy.GuardEmbedder
	// EmbedderRegion is the embedder's declared region, checked against the
	// tenant's policy before calling it (decision 37).
	EmbedderRegion string
	Policies       *policy.Store
	PolicyMetrics  *policy.Metrics
	Config         config.Cache
	Metrics        *Metrics
	Clock          clock.Clock
}

// Cache is safe for concurrent use.
type Cache struct {
	o       Options
	embedBr *resilience.Breaker
	vecBr   *resilience.Breaker
}

// nearestK is how many semantic candidates are fetched: the best match may
// be from a provider the policy forbids now, and then the next is tried.
const nearestK = 5

// Like the Redis breaker (decision 29): a dead dependency costs a request
// at most its timeout, and once the breaker opens, nothing.
var depBreaker = config.Breaker{Window: 5 * time.Second, Buckets: 5, MinRequests: 3,
	FailureRate: 0.5, Cooldown: time.Second, HalfOpenProbes: 1}

func New(o Options) *Cache {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	return &Cache{o: o, embedBr: resilience.NewBreaker(depBreaker, o.Clock), vecBr: resilience.NewBreaker(depBreaker, o.Clock)}
}

// Hit is an answer from the cache.
type Hit struct {
	Entry Entry
	Kind  Kind
}

// Response is the stored answer with a new id and creation time, so two
// clients never see the same id (decision 39).
func (h *Hit) Response(now time.Time) *openai.ChatResponse {
	r := *h.Entry.Response
	r.ID = "chatcmpl-" + randomHex(12)
	r.Created = now.Unix()
	return &r
}

// Pending is what Store needs to keep a request's answer. A nil *Pending
// means the request is not cached.
type Pending struct {
	tenant   string
	settings policy.Cache
	exactKey string
	scope    []byte
	vector   []float32
}

// Lookup looks for a stored answer to req that the request's policy
// allows. It returns the hit, or nil and what Store needs to keep the
// answer once a provider has given it. Errors are counted, never returned.
func (c *Cache) Lookup(ctx context.Context, d policy.Decision, req *openai.ChatRequest) (*Hit, *Pending) {
	s := d.Cache()
	if c == nil || !s.Exact && !s.Semantic { // a nil *Cache is no cache
		return nil, nil
	}
	if !cacheable(req, s) {
		c.o.Metrics.result("uncacheable")
		return nil, nil
	}
	p := &Pending{tenant: d.Tenant(), settings: s}
	if s.Exact && c.o.KV != nil {
		p.exactKey = ExactKey(d.Tenant(), req)
		if h := c.exact(ctx, d, p.exactKey); h != nil {
			return h, nil
		}
	}
	if s.Semantic && c.o.Vectors != nil && c.o.Embedder != nil {
		if user, ok := singleTurn(req); ok {
			if h := c.semantic(ctx, d, req, user, p); h != nil {
				return h, nil
			}
		}
	}
	c.o.Metrics.result("miss")
	return nil, p
}

func (c *Cache) exact(ctx context.Context, d policy.Decision, key string) *Hit {
	b, found, err := c.o.KV.Get(ctx, key)
	if err != nil {
		c.o.Metrics.failed("exact_get")
		return nil
	}
	if !found {
		return nil
	}
	var e Entry
	if err := json.Unmarshal(b, &e); err != nil || e.Response == nil {
		c.o.Metrics.failed("decode")
		return nil
	}
	if !c.servable(d, e, KindExact) {
		return nil
	}
	c.o.Metrics.result("hit_exact")
	return &Hit{Entry: e, Kind: KindExact}
}

func (c *Cache) semantic(ctx context.Context, d policy.Decision, req *openai.ChatRequest, user string, p *Pending) *Hit {
	// Ask the policy first: a tenant whose policy doesn't allow the
	// embedder gets no semantic cache, rather than a blocked call that
	// would set off the egress alarm (decision 37).
	if c.o.Policies.Verdict(d, c.o.Embedder.ID(), c.o.EmbedderRegion) == policy.Blocked {
		c.o.Metrics.result("embedder_not_allowed")
		return nil
	}
	var vs [][]float32
	err := call(ctx, c.embedBr, c.o.Config.EmbedTimeout, func(ctx context.Context) (err error) {
		vs, err = c.o.Embedder.Embed(ctx, []string{user})
		return err
	})
	if err != nil || len(vs) != 1 {
		c.o.Metrics.failed("embed")
		return nil
	}
	p.scope, p.vector = Scope(req), vs[0]
	var ms []Match
	err = call(ctx, c.vecBr, c.o.Config.LookupTimeout, func(ctx context.Context) (err error) {
		ms, err = c.o.Vectors.Nearest(ctx, d.Tenant(), p.scope, p.vector, nearestK)
		return err
	})
	if err != nil {
		c.o.Metrics.failed("vector_lookup")
		return nil
	}
	if len(ms) > 0 {
		c.o.Metrics.similarity(ms[0].Similarity)
	}
	for _, m := range ms {
		if m.Similarity < c.o.Config.SemanticThreshold {
			break // most similar first: the rest are below too
		}
		if c.servable(d, m.Entry, KindSemantic) {
			c.o.Metrics.result("hit_semantic")
			return &Hit{Entry: m.Entry, Kind: KindSemantic}
		}
	}
	return nil
}

// servable applies decision 34: the producing provider must be allowed by
// the pinned Decision and the live policy, as for a call.
func (c *Cache) servable(d policy.Decision, e Entry, k Kind) bool {
	switch c.o.Policies.Verdict(d, e.Provider, e.Region) {
	case policy.Allowed:
		return true
	case policy.RecordOnly:
		c.o.PolicyMetrics.RecordOnly(e.Provider)
		return true
	}
	c.o.Metrics.policySkip(k)
	return false
}

// Store keeps resp, produced by providerID in region, for the request
// Lookup returned p for. Only complete answers are kept.
func (c *Cache) Store(ctx context.Context, p *Pending, resp *openai.ChatResponse, providerID, region string) {
	if c == nil || p == nil || resp == nil || len(resp.Choices) != 1 {
		return
	}
	if fr := resp.Choices[0].FinishReason; fr != "stop" && fr != "length" {
		return // tool calls, content filters, errors: not an answer to repeat
	}
	e := Entry{Response: resp, Provider: providerID, Region: region, Created: c.o.Clock.Now().UTC()}
	if p.exactKey != "" {
		b, err := json.Marshal(e)
		if err == nil {
			err = c.o.KV.Set(ctx, p.exactKey, b, c.o.Config.ExactTTL)
		}
		if err != nil {
			c.o.Metrics.failed("exact_set")
		}
	}
	if p.vector != nil {
		err := call(ctx, c.vecBr, c.o.Config.LookupTimeout, func(ctx context.Context) error {
			return c.o.Vectors.Insert(ctx, p.tenant, p.scope, p.vector, e, c.o.Config.SemanticTTL)
		})
		if err != nil {
			c.o.Metrics.failed("vector_insert")
		}
	}
}

var errBreakerOpen = errors.New("breaker open")

// call runs fn within timeout and through b.
func call(ctx context.Context, b *resilience.Breaker, timeout time.Duration, fn func(context.Context) error) error {
	t, ok := b.Allow()
	if !ok {
		return errBreakerOpen
	}
	inner, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := fn(inner); err != nil {
		if errors.Is(err, policy.ErrEgressBlocked) || ctx.Err() != nil {
			b.Record(t, resilience.Ignore) // a block or a client gone says nothing about the dependency
		} else {
			b.Record(t, resilience.Failure)
		}
		return fmt.Errorf("cache dependency: %w", err)
	}
	b.Record(t, resilience.Success)
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
