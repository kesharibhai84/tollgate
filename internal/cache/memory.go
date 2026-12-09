package cache

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
)

// MemoryKV is an in-process KV, for tests and single-instance use.
type MemoryKV struct {
	mu  sync.Mutex
	clk clock.Clock
	m   map[string]memItem
}

type memItem struct {
	val     []byte
	expires time.Time
}

func NewMemoryKV(clk clock.Clock) *MemoryKV {
	if clk == nil {
		clk = clock.Real{}
	}
	return &MemoryKV{clk: clk, m: map[string]memItem{}}
}

func (k *MemoryKV) Get(_ context.Context, key string) ([]byte, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	it, ok := k.m[key]
	if !ok || !k.clk.Now().Before(it.expires) {
		return nil, false, nil
	}
	return slices.Clone(it.val), true, nil
}

func (k *MemoryKV) Set(_ context.Context, key string, val []byte, ttl time.Duration) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = memItem{val: slices.Clone(val), expires: k.clk.Now().Add(ttl)}
	return nil
}

// MemoryVectors is an in-process Vectors with the same exact search as the
// Postgres store (decision 36), for tests and single-instance use.
type MemoryVectors struct {
	mu   sync.Mutex
	clk  clock.Clock
	rows []memRow
}

type memRow struct {
	tenant, scope string
	v             []float32
	e             Entry
	expires       time.Time
}

func NewMemoryVectors(clk clock.Clock) *MemoryVectors {
	if clk == nil {
		clk = clock.Real{}
	}
	return &MemoryVectors{clk: clk}
}

func (m *MemoryVectors) Nearest(_ context.Context, tenant string, scope []byte, v []float32, k int) ([]Match, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clk.Now()
	var out []Match
	for _, r := range m.rows {
		if r.tenant == tenant && r.scope == string(scope) && now.Before(r.expires) {
			out = append(out, Match{Entry: r.e, Similarity: Cosine(v, r.v)})
		}
	}
	slices.SortStableFunc(out, func(a, b Match) int {
		switch {
		case a.Similarity > b.Similarity:
			return -1
		case a.Similarity < b.Similarity:
			return 1
		}
		return 0
	})
	return out[:min(k, len(out))], nil
}

func (m *MemoryVectors) Insert(_ context.Context, tenant string, scope []byte, v []float32, e Entry, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, memRow{tenant: tenant, scope: string(scope), v: slices.Clone(v), e: e, expires: m.clk.Now().Add(ttl)})
	return nil
}

// Cosine is the cosine similarity of a and b (0 if either is zero).
func Cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range min(len(a), len(b)) {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
