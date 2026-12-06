// Package auth checks gateway API keys (DESIGN.md §7, decisions 19 and 20).
//
// Keys look like sk-gw-<prefix>_<secret>. Only the SHA-256 of the whole
// key is stored. A slow hash such as bcrypt protects low-entropy passwords
// against guessing; a 256-bit random key can't be guessed, and a slow hash
// on every request would only add latency. The prefix lets a person tell
// keys apart and revoke one without seeing its secret.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/kesharibhai84/tollgate/internal/clock"
)

const (
	keyScheme    = "sk-gw-"
	prefixLen    = 8
	secretLen    = 43 // 32 random bytes in base62
	base62       = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	totalKeySize = len(keyScheme) + prefixLen + 1 + secretLen
)

var (
	// ErrUnauthorized is the one answer for every rejected key (decision 20).
	ErrUnauthorized = errors.New("invalid API key")
	// ErrUnavailable: the key store can't be reached and the key isn't
	// cached. The API answers 503: the key may well be valid.
	ErrUnavailable = errors.New("API key store unavailable")
	// ErrNotFound is what a Lookup returns for an unknown key.
	ErrNotFound = errors.New("key not found")
)

// Record is a stored key.
type Record struct {
	ID, TenantID, Prefix string
	Revoked              bool
}

// Principal is who a request is from.
type Principal struct {
	TenantID, KeyID, Prefix string
}

// Lookup finds a key by its hash; ErrNotFound if there is none.
type Lookup interface {
	LookupKey(ctx context.Context, hash [32]byte) (Record, error)
}

// Key is a newly generated key. Secret is shown once and never stored.
type Key struct {
	Secret, Prefix string
	Hash           [32]byte
}

// GenerateKey makes a new random key.
func GenerateKey() (Key, error) {
	prefix, err := randomBase62(prefixLen)
	if err != nil {
		return Key{}, err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Key{}, err
	}
	secret := new(big.Int).SetBytes(b[:]).Text(62)
	secret = strings.Repeat("0", secretLen-len(secret)) + secret
	s := keyScheme + prefix + "_" + secret
	return Key{Secret: s, Prefix: prefix, Hash: Hash(s)}, nil
}

// Hash is what is stored and looked up for a key.
func Hash(key string) [32]byte { return sha256.Sum256([]byte(key)) }

// ParseKey checks a key's shape and returns its prefix.
func ParseKey(s string) (prefix string, ok bool) {
	if len(s) != totalKeySize || !strings.HasPrefix(s, keyScheme) {
		return "", false
	}
	rest := s[len(keyScheme):]
	if rest[prefixLen] != '_' || !isBase62(rest[:prefixLen]) || !isBase62(rest[prefixLen+1:]) {
		return "", false
	}
	return rest[:prefixLen], true
}

func isBase62(s string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(base62, s[i]) < 0 {
			return false
		}
	}
	return true
}

func randomBase62(n int) (string, error) {
	out := make([]byte, 0, n)
	var b [1]byte
	for len(out) < n {
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		if b[0] < 248 { // 248 = 4×62: rejecting the rest keeps every character equally likely
			out = append(out, base62[b[0]%62])
		}
	}
	return string(out), nil
}

// Options configures the Authenticator's cache.
type Options struct {
	TTL         time.Duration // a valid key is trusted this long without a lookup
	NegativeTTL time.Duration // an unknown or revoked key is remembered this long
	StaleTTL    time.Duration // a valid key keeps working this long while lookups fail
	MaxEntries  int           // cache size bound; when full, new entries aren't cached
	Clock       clock.Clock
}

// Authenticator checks keys, with a small per-instance cache in front of
// the store.
type Authenticator struct {
	keys Lookup
	opts Options

	mu    sync.Mutex
	cache map[[32]byte]entry
}

type entry struct {
	rec     Record
	found   bool
	fetched time.Time
}

func New(keys Lookup, o Options) *Authenticator {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 10_000
	}
	return &Authenticator{keys: keys, opts: o, cache: map[[32]byte]entry{}}
}

// Authenticate checks an Authorization header value ("Bearer sk-gw-...").
func (a *Authenticator) Authenticate(ctx context.Context, header string) (Principal, error) {
	scheme, key, _ := strings.Cut(header, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return Principal{}, ErrUnauthorized
	}
	if _, ok := ParseKey(key); !ok {
		return Principal{}, ErrUnauthorized
	}
	h := Hash(key)
	now := a.opts.Clock.Now()

	a.mu.Lock()
	e, cached := a.cache[h]
	a.mu.Unlock()
	if cached {
		age := now.Sub(e.fetched)
		if e.valid() && age < a.opts.TTL {
			return e.principal(), nil
		}
		if !e.valid() && age < a.opts.NegativeTTL {
			return Principal{}, ErrUnauthorized
		}
	}

	rec, err := a.keys.LookupKey(ctx, h)
	switch {
	case errors.Is(err, ErrNotFound):
		a.put(h, entry{fetched: now})
		return Principal{}, ErrUnauthorized
	case err != nil:
		// Fail closed, except for a key we saw valid recently (DESIGN §8).
		if cached && e.valid() && now.Sub(e.fetched) < a.opts.StaleTTL {
			return e.principal(), nil
		}
		return Principal{}, errors.Join(ErrUnavailable, err)
	}
	e = entry{rec: rec, found: true, fetched: now}
	a.put(h, e)
	if !e.valid() {
		return Principal{}, ErrUnauthorized
	}
	return e.principal(), nil
}

func (e entry) valid() bool { return e.found && !e.rec.Revoked }

func (e entry) principal() Principal {
	return Principal{TenantID: e.rec.TenantID, KeyID: e.rec.ID, Prefix: e.rec.Prefix}
}

// put caches e. When the cache is full it first drops entries no longer
// useful even as stale ones; if it is still full, e isn't cached.
func (a *Authenticator) put(h [32]byte, e entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.cache[h]; !exists && len(a.cache) >= a.opts.MaxEntries {
		now := a.opts.Clock.Now()
		for k, old := range a.cache {
			if (old.valid() && now.Sub(old.fetched) >= a.opts.StaleTTL) ||
				(!old.valid() && now.Sub(old.fetched) >= a.opts.NegativeTTL) {
				delete(a.cache, k)
			}
		}
		if len(a.cache) >= a.opts.MaxEntries {
			return
		}
	}
	a.cache[h] = e
}

// CacheLen is the number of cached keys.
func (a *Authenticator) CacheLen() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.cache)
}
