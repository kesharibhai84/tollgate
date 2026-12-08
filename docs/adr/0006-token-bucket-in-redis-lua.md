# ADR-0006: Token bucket in one Redis Lua script, timed by Redis `TIME`

- **Status:** accepted (2026-12-08, Stage 5)
- **Code:** `internal/limits/lua/ratelimit.lua`, `internal/limits/ratelimit.go`; design in DESIGN.md §6.2, decision 23

## Context

Three gateway instances sit behind round-robin. A limiter in each instance
lets a tenant through at about three times its limit, so the bucket must
live in Redis. Then two instances can read "1 token left" at the same
moment and both admit a request, unless the read and the write are one
atomic step.

## Decision

- **One Lua script per request**, on key `rl:{tenant}` (a hash of tokens
  and last refill time). It refills by elapsed time, takes a token if there
  is one, and returns `{allowed, wait_µs}`. Redis runs a script without
  interleaving other commands, so check and update are one step.
- **The clock is Redis `TIME`**, not the gateway's. Three instances have
  three clocks; one clock source removes their skew from the arithmetic.
- **Numbers leave Lua via `string.format("%.17g")`**, not `tostring`, which
  keeps 14 significant digits and lost fractions of a token when the state
  was written back (NOTES, problems).
- **Retry-After** is the script's wait, rounded up to whole seconds (at
  least 1), since the header has no fractions.
- `{tenant}` is a Redis Cluster hash tag, so the script stays valid if the
  data is ever sharded.

## Measured

- **Atomicity** (`TestRateLimitIsSharedAcrossInstances` against
  `TestNaiveCheckThenSetOvershoots`): 30 concurrent requests from 3
  instances, burst 5, no refill during the test, 20 runs each.

  | Limiter | Admitted (20 runs) | Overshoot |
  |---|---|---|
  | check-then-set (`GET`, then `SET`) | 30 in 19 runs, 28 in 1 | 23–25 |
  | Lua script | 5 in all 20 | **0** |

- **Over HTTP** (`TestThreeGatewaysShareOneRateLimit`): three gateways,
  30 client goroutines for 2 s, limit 10/s with burst 10. Admitted 29
  against a bound of `burst + rate × elapsed` = 30, in each of 20 runs
  under `-race`, with about 21,000 requests limited per run.
- **Compose** (3 replicas behind nginx, `make cluster`): 40 requests/s for
  20 s against 20/s with burst 20 admitted 419; the bound is 420.
- **Cost** (`BenchmarkLimitsAllow`, local Redis 8.12 in Docker Desktop,
  20,000 calls, 3 runs): p50 177–180 µs, p99 415–556 µs per request.

## Rejected alternatives

- **Fixed window counter:** allows twice the limit around a window edge.
- **Sliding log:** memory grows with the request rate.
- **Sliding window counter:** an approximation, harder to bound.
- **GCRA:** one stored value and equivalent to a token bucket, but harder
  to explain; the token bucket's "burst" maps directly to the policy file.
- **The gateway's clock:** works, but makes skew between instances part of
  the result.
