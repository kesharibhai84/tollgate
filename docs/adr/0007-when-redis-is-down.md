# ADR-0007: Behaviour when Redis is unavailable

- **Status:** accepted (2026-12-08, Stage 5)
- **Code:** `internal/limits/redis.go`, `internal/limits/ratelimit.go`, `internal/api/limits.go`; design in DESIGN.md §6.2, decision 29

## Context

Rate limits and budgets live in Redis (ADR-0006, ADR-0008). Redis can
stop, restart or hang. Each concern protects something different, so one
answer for all of them would be wrong for some.

## Decision

| Concern | While Redis is unreachable | Why |
|---|---|---|
| Rate limit | **Fail soft:** an in-process bucket per instance at rate / `expected_instances` and burst / `expected_instances` | It protects availability. Refusing everyone because the limiter's store is down turns a Redis outage into a gateway outage. |
| Budget | **Fail closed:** budgeted tenants get `503 budget_unavailable` | It is money. Unbounded spend during an outage is worse than refusing. |
| Policy | **Unaffected** | Security decisions never depend on an availability component. |
| Tenants with neither | **Unaffected** | Nothing to check. |

- **One breaker for all Redis calls** (window 5 s, at least 3 calls,
  cooldown 1 s), and **50 ms per call**. A dead Redis costs a request at
  most 50 ms, and once the breaker opens, nothing.
- **go-redis's own retries are off** (`MaxRetries: -1`): the breaker
  decides, and a retry would double the worst case.
- **`tollgate_redis_fallback_active`** is 1 while the fallback is in use.
- **The gateway starts without Redis** (decision 29), in this degraded mode.

## Measured

`scripts/chaos/redis_down.sh`: three gateway processes, three mocks, and
k6 at constant rates. Redis (`docker compose stop`) goes down at 10 s and
comes back at 25 s, within a 40 s run. Two runs, which agree. Run 1:

| Tenant (rate sent) | Before | Redis down (15.4 s) | After |
|---|---|---|---|
| limited: 20/s, burst 20 (40/s) | 21.9/s admitted, p99 2.8 ms | **21.2/s admitted** (fallback), p99 51.7 ms | 21.3/s, p99 3.4 ms |
| budget (30/s) | 100% `200` | **460 of 462 got `503`** (the 2 started before Redis stopped) | 405 `200`, 36 `503` in the first second back |
| plain (30/s) | 100% `200` | **100% `200`**, p99 1.2 ms | 100% `200` |

- The fallback gauge was 1 on all three instances for the whole outage
  and back to 0 within a second of Redis returning.
- **Budgets recover in about 1 s** after Redis is back: the breaker's
  cooldown.
- **p99 of about 51 ms while down** for limited and budgeted tenants: once
  per second each instance's breaker lets one probe through, and that
  probe waits out the 50 ms timeout. p50 was 0.4 ms. Plain tenants never
  touch Redis.
- `tollgate_budget_reconcile_failed_total` stayed 0: requests reserved
  before the outage settled.

## Consequences

- **Each switch admits one extra burst.** The fallback buckets start full
  (3 × 7 tokens for burst 20), and so does the Redis bucket when it comes
  back, since its tokens refilled during the outage. The chaos run shows
  38 admitted in the second Redis stopped, and 59 over the two seconds
  after it returned, against 20/s. The limit is a rate, so one burst per
  transition is within what the tenant could have sent anyway.
- **The fallback is only right if `expected_instances` is.** With more
  instances than configured, a tenant gets more than its limit while Redis
  is down. With fewer, less.
- A budgeted tenant is down while Redis is down. That is the intended
  trade.

## Rejected alternatives

- **Fail closed for rate limits:** turns a Redis outage into a full outage.
- **Local overdraft for budgets** (each instance allows a slice): bounded,
  but adds a second accounting path for a rare case. Possible later.
- **Refuse to start without Redis:** a Redis restart during a deploy would
  take the gateway down.
