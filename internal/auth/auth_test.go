package auth_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/clock"
)

// fakeKeys is an in-memory key table that counts lookups and can fail.
type fakeKeys struct {
	mu      sync.Mutex
	byHash  map[[32]byte]auth.Record
	lookups int
	down    bool
}

func (f *fakeKeys) LookupKey(_ context.Context, h [32]byte) (auth.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.down {
		return auth.Record{}, errors.New("connection refused")
	}
	r, ok := f.byHash[h]
	if !ok {
		return auth.Record{}, auth.ErrNotFound
	}
	return r, nil
}

func (f *fakeKeys) add(t *testing.T, tenant string, revoked bool) string {
	t.Helper()
	k, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byHash == nil {
		f.byHash = map[[32]byte]auth.Record{}
	}
	f.byHash[k.Hash] = auth.Record{ID: "id-" + k.Prefix, TenantID: tenant, Prefix: k.Prefix, Revoked: revoked}
	return k.Secret
}

func (f *fakeKeys) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fakeKeys) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.lookups }

const (
	ttl      = 30 * time.Second
	negTTL   = 5 * time.Second
	staleTTL = 5 * time.Minute
)

func newAuth(keys *fakeKeys) (*auth.Authenticator, *clock.Fake) {
	clk := clock.NewFake()
	return auth.New(keys, auth.Options{TTL: ttl, NegativeTTL: negTTL, StaleTTL: staleTTL, MaxEntries: 100, Clock: clk}), clk
}

func bearer(key string) string { return "Bearer " + key }

func TestValidKey(t *testing.T) {
	keys := &fakeKeys{}
	key := keys.add(t, "acme-jp", false)
	a, _ := newAuth(keys)
	p, err := a.Authenticate(context.Background(), bearer(key))
	if err != nil {
		t.Fatal(err)
	}
	prefix, _ := auth.ParseKey(key)
	if p.TenantID != "acme-jp" || p.Prefix != prefix || p.KeyID == "" {
		t.Errorf("principal = %+v", p)
	}
}

// Missing, malformed, unknown and revoked keys all get the same error, so
// the answer says nothing about which keys exist (decision 20). Unknown
// and revoked keys do the same work: one lookup each. A malformed key is
// refused without a lookup: the format is public, so that reveals nothing.
func TestRejectedKeysAreIndistinguishable(t *testing.T) {
	keys := &fakeKeys{}
	revoked := keys.add(t, "acme-jp", true)
	unknown, _ := auth.GenerateKey()

	cases := []struct {
		name, header string
		lookups      int
	}{
		{"missing", "", 0},
		{"wrong scheme", "Basic " + unknown.Secret, 0},
		{"malformed", bearer("sk-gw-short"), 0},
		{"unknown", bearer(unknown.Secret), 1},
		{"revoked", bearer(revoked), 1},
	}
	var msgs []string
	for _, tc := range cases {
		a, _ := newAuth(keys)
		before := keys.count()
		_, err := a.Authenticate(context.Background(), tc.header)
		if !errors.Is(err, auth.ErrUnauthorized) {
			t.Errorf("%s: err = %v, want ErrUnauthorized", tc.name, err)
			continue
		}
		if n := keys.count() - before; n != tc.lookups {
			t.Errorf("%s: %d lookups, want %d", tc.name, n, tc.lookups)
		}
		msgs = append(msgs, err.Error())
	}
	for _, m := range msgs[1:] {
		if m != msgs[0] {
			t.Errorf("error messages differ: %q vs %q", m, msgs[0])
		}
	}
}

func TestValidKeyIsCachedForTTL(t *testing.T) {
	keys := &fakeKeys{}
	key := keys.add(t, "acme-jp", false)
	a, clk := newAuth(keys)
	for range 3 {
		if _, err := a.Authenticate(context.Background(), bearer(key)); err != nil {
			t.Fatal(err)
		}
	}
	if n := keys.count(); n != 1 {
		t.Errorf("%d lookups for 3 requests within the TTL, want 1", n)
	}
	clk.Advance(ttl)
	if _, err := a.Authenticate(context.Background(), bearer(key)); err != nil {
		t.Fatal(err)
	}
	if n := keys.count(); n != 2 {
		t.Errorf("%d lookups after the TTL, want 2", n)
	}
}

// Revocation applies within one TTL (the documented cost of the cache).
func TestRevocationAppliesAfterTTL(t *testing.T) {
	keys := &fakeKeys{}
	key := keys.add(t, "acme-jp", false)
	a, clk := newAuth(keys)
	if _, err := a.Authenticate(context.Background(), bearer(key)); err != nil {
		t.Fatal(err)
	}
	keys.set(func() {
		for h, r := range keys.byHash {
			r.Revoked = true
			keys.byHash[h] = r
		}
	})
	clk.Advance(ttl)
	if _, err := a.Authenticate(context.Background(), bearer(key)); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("revoked key still accepted after the TTL: err = %v", err)
	}
}

// A flood of unknown keys must not mean a flood of Postgres queries.
func TestUnknownKeyIsCachedBriefly(t *testing.T) {
	keys := &fakeKeys{}
	unknown, _ := auth.GenerateKey()
	a, clk := newAuth(keys)
	for range 3 {
		_, _ = a.Authenticate(context.Background(), bearer(unknown.Secret))
	}
	if n := keys.count(); n != 1 {
		t.Errorf("%d lookups for 3 tries of one unknown key, want 1", n)
	}
	clk.Advance(negTTL)
	_, _ = a.Authenticate(context.Background(), bearer(unknown.Secret))
	if n := keys.count(); n != 2 {
		t.Errorf("%d lookups after the negative TTL, want 2", n)
	}
}

// A key created after being tried must work once the negative TTL passes.
func TestNewKeyWorksAfterNegativeTTL(t *testing.T) {
	keys := &fakeKeys{}
	k, _ := auth.GenerateKey()
	a, clk := newAuth(keys)
	if _, err := a.Authenticate(context.Background(), bearer(k.Secret)); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal(err)
	}
	keys.set(func() {
		keys.byHash = map[[32]byte]auth.Record{k.Hash: {ID: "x", TenantID: "acme-jp", Prefix: k.Prefix}}
	})
	clk.Advance(negTTL)
	if _, err := a.Authenticate(context.Background(), bearer(k.Secret)); err != nil {
		t.Fatalf("new key refused after the negative TTL: %v", err)
	}
}

// Postgres down (DESIGN §8): a key seen recently keeps working for
// StaleTTL; an uncached key gets ErrUnavailable (503), never a pass.
func TestStoreDown(t *testing.T) {
	keys := &fakeKeys{}
	known := keys.add(t, "acme-jp", false)
	other := keys.add(t, "acme-jp", false)
	a, clk := newAuth(keys)
	if _, err := a.Authenticate(context.Background(), bearer(known)); err != nil {
		t.Fatal(err)
	}
	keys.set(func() { keys.down = true })
	clk.Advance(ttl + time.Second) // cache entry expired: a lookup is attempted

	if _, err := a.Authenticate(context.Background(), bearer(known)); err != nil {
		t.Errorf("cached key refused while the store is down: %v", err)
	}
	if _, err := a.Authenticate(context.Background(), bearer(other)); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("uncached key: err = %v, want ErrUnavailable", err)
	}
	clk.Advance(staleTTL)
	if _, err := a.Authenticate(context.Background(), bearer(known)); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("cached key past stale_ttl: err = %v, want ErrUnavailable", err)
	}
}

// A revoked key stays refused while the store is down: only valid keys
// are served stale.
func TestRevokedKeyNotServedStale(t *testing.T) {
	keys := &fakeKeys{}
	revoked := keys.add(t, "acme-jp", true)
	a, clk := newAuth(keys)
	_, _ = a.Authenticate(context.Background(), bearer(revoked))
	keys.set(func() { keys.down = true })
	clk.Advance(negTTL)
	if _, err := a.Authenticate(context.Background(), bearer(revoked)); err == nil {
		t.Fatal("revoked key accepted while the store is down")
	}
}

// The cache is bounded: random keys can't grow memory without limit.
func TestCacheIsBounded(t *testing.T) {
	keys := &fakeKeys{}
	a := auth.New(keys, auth.Options{TTL: ttl, NegativeTTL: negTTL, StaleTTL: staleTTL, MaxEntries: 10, Clock: clock.NewFake()})
	for range 50 {
		k, _ := auth.GenerateKey()
		_, _ = a.Authenticate(context.Background(), bearer(k.Secret))
	}
	if n := a.CacheLen(); n > 10 {
		t.Errorf("cache holds %d entries, want at most 10", n)
	}
}

func TestKeyFormat(t *testing.T) {
	k1, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := auth.GenerateKey()
	if k1.Secret == k2.Secret || k1.Prefix == k2.Prefix {
		t.Error("two generated keys are equal")
	}
	if !strings.HasPrefix(k1.Secret, "sk-gw-"+k1.Prefix+"_") {
		t.Errorf("key %q doesn't start with sk-gw-<prefix>_", k1.Secret)
	}
	if p, ok := auth.ParseKey(k1.Secret); !ok || p != k1.Prefix {
		t.Errorf("ParseKey(%q) = %q, %v", k1.Secret, p, ok)
	}
	if auth.Hash(k1.Secret) != k1.Hash {
		t.Error("Hash(secret) differs from the generated hash")
	}
	for _, bad := range []string{
		"", "sk-gw-", k1.Secret[:len(k1.Secret)-1], k1.Secret + "x",
		strings.Replace(k1.Secret, "sk-gw-", "sk-", 1),
		strings.Replace(k1.Secret, "_", "-", 1),
		k1.Secret[:len(k1.Secret)-1] + "!",
	} {
		if _, ok := auth.ParseKey(bad); ok {
			t.Errorf("ParseKey accepted %q", bad)
		}
	}
}
