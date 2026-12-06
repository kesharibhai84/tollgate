# ADR-0013: SHA-256, not bcrypt, for API keys

- **Status:** accepted (2026-12-06, Stage 4)
- **Code:** `internal/auth/auth.go`, `internal/store/`, `cmd/gwctl`; design in DESIGN.md §7, decisions 19, 20

## Context

Gateway API keys must be stored so that a database leak doesn't hand out
working keys, and they are checked on every request.

## Decision

- **Format:** `sk-gw-<8-char prefix>_<43 chars>`. The secret part is 32
  random bytes (256 bits) from `crypto/rand`, in base62. The prefix is
  random too, unique, shown to people, and used to revoke a key without
  ever seeing its secret.
- **Storage:** only `SHA-256(key)`, in a unique `bytea` column. The secret
  is printed once by `gwctl key create` and stored nowhere (a test checks
  the stored row).
- **Lookup:** by hash, through an index, so there's no comparison of
  secrets in our code, and nothing to make constant-time.
- **One answer for every rejected key** (decision 20): missing, malformed,
  unknown and revoked keys all get the same `401` body, byte for byte.
  Unknown and revoked keys run the same query.
- **A small cache per instance** (decision 19): valid keys 30 s, unknown or
  revoked keys 5 s, bounded in size. If Postgres fails, a cached valid key
  keeps working for up to 5 minutes; anything else gets `503`, never a pass.

## Why not bcrypt or argon2

Slow hashes exist to make guessing low-entropy *passwords* expensive. A
256-bit random key can't be guessed: even at 10¹² guesses per second,
finding one takes about 10⁵⁷ years. A deliberately slow hash would only add
its cost (tens of milliseconds by design) to every uncached request, and
would force a cache to keep latency acceptable, which then holds the very
secrets the slow hash was meant to protect.

## Measured

`scripts/auth/key_timing.py`: 300 keys of each kind, each used once (so
every unknown and revoked key costs a real Postgres lookup), interleaved,
against the real gateway and Postgres on one machine. Three runs, p50:

| Key | p50 | p90 |
|---|---|---|
| unknown | 304–311 µs | 386–408 µs |
| revoked | 307–320 µs | 381–407 µs |
| malformed | 120–124 µs | 157–164 µs |

Unknown and revoked keys can't be told apart by time. A malformed key is
refused without a lookup, so it is faster. That only reveals that the
string doesn't have the public key format, which the caller already knows.

## Consequences

- Revoking a key takes up to the cache TTL (30 s) to apply on every
  instance. `gwctl key revoke` says so.
- A database leak exposes prefixes, tenants and hashes, not usable keys.

## Rejected alternatives

- **bcrypt/argon2:** see above.
- **Encrypting keys instead of hashing:** the gateway would then hold a key
  that decrypts all of them. Nothing ever needs the plain key back.
- **Distinct 401 messages ("revoked", "unknown"):** friendlier, and an
  oracle for which keys exist or existed.
