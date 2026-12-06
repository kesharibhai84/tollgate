# ADR-0009: Per-instance circuit breakers, tripped by error rate over a window

- **Status:** accepted (2026-12-06, Stage 3)
- **Code:** `internal/resilience/breaker.go`, `internal/exec/exec.go`; design in DESIGN.md §6.6, decision 14
- **Measured by:** `scripts/chaos/run.sh` (results in PLAN.md, Stage 3)

## Context

When a provider starts failing, every request that still tries it pays for
the failure: a wasted upstream call, a retry, and for a provider that hangs,
a full attempt timeout before failover. A circuit breaker stops trying a
provider that is clearly unhealthy and lets a few probes through later to
see whether it has recovered.

Two questions had to be settled:

1. **Where the breaker's state lives:** in each gateway instance, or shared
   between instances (in Redis, which the project adds in Stage 5).
2. **What trips it:** N consecutive failures, or the error rate over a
   rolling time window.

## Decision

1. **One breaker per provider, per gateway instance, in memory.** No
   network call on the request path, and no dependency on Redis for the
   decision to call a provider at all.
2. **Error rate over a rolling, bucketed time window** (default 10 s in 10
   buckets), and only once the window holds at least `min_requests` calls.
   - What counts as a failure: Transient, Timeout, RateLimited and Fatal
     errors.
   - What is ignored: Client (4xx) errors, which mean the request was bad,
     not the provider, and calls the client cancelled.
3. **Open → half-open after `cooldown`**, which lets `half_open_probes`
   calls through. One failed probe reopens the breaker. When all probes
   succeed, it closes and the window starts empty.
4. **Generation tickets:** each allowed call carries the breaker's
   generation. A result that arrives after the state has changed (for
   example a slow call from before the breaker opened) is not counted
   against the new state.
5. **An injectable clock** (`internal/clock`), so the tests drive the full
   cycle (closed → open → half-open → closed or reopened) without sleeping.

## Consequences

- **Each instance learns on its own.** With 3 instances, a failing provider
  is detected 3 times, and recovery probes are up to 3× those of a shared
  breaker. At `half_open_probes: 3` that is at most 9 probe calls per
  cooldown, which is acceptable.
- **A windowed breaker reacts more slowly than a consecutive-failure one,
  on purpose.** Successes from before the fault stay in the window and
  dilute the error rate. Measured in the chaos run (100 rps, 10 s window,
  threshold 0.5): the breaker took **about 5 s** to open after the primary
  provider started failing, about window × failure_rate. In exchange, it
  trips on a provider that fails 80% of the time, which "N consecutive
  failures" may never do, and one stray error doesn't open it.
- **Measured effect** (same run, primary flipped to 100% errors or hangs
  for 45 s):
  - Calls wasted on the failing provider dropped from about 4,950 to about
    490–560 (about 10× fewer).
  - In the hang case, p99 went back to 1–2 ms once the breaker opened.
    Without a breaker, p50 stayed at about 1 s (the attempt timeout) for as
    long as the fault lasted.
  - The success rate was 100% in every 1-second window in every mode, with
    or without the breaker, because retries and failover already hide the
    failures. The
    breaker's value is latency and wasted calls, not availability.
- **The half-open probe is visible.** After each cooldown, one 1-second
  window has p99 of about 1 s, while the probes wait out the attempt
  timeout against the still-hanging provider.

## Rejected alternatives

- **Shared state in Redis:** every instance would see a trip at once, but
  every request would pay a Redis round trip before calling a provider.
  Worse, a Redis outage would then also take away the decision to call
  providers at all. Failure handling would depend on one more thing that
  can fail.
- **N consecutive failures:** simple and fast to trip, but one success in
  between resets the count. So a provider failing most of the time, but not
  all of the time, may never trip (decision 14).
- **A per-provider time-to-first-token budget instead of a breaker:** this
  handles hangs, but it still pays one timeout for every request. The chaos
  run without a breaker shows exactly that cost (p50 ≈ 1 s throughout).
