# ADR-0008: Budgets by reservation, reconciled with actual usage

- **Status:** accepted (2026-12-08, Stage 5)
- **Code:** `internal/limits/lua/{reserve,reconcile}.lua`, `internal/limits/budget.go`, `internal/limits/estimate.go`, `internal/api/limits.go`; design in DESIGN.md §6.2, decisions 24–28, 30

## Context

A request's cost is known only when it ends. "Check spend < budget, then
call" lets N concurrent requests pass the same check and overspend
together.

## Decision

1. **Reserve the worst case before the call.** The amount is
   `upper bound of input tokens × highest input price + max output tokens × highest output price`,
   over the providers the tenant's policy allows (decision 24). The input
   bound is UTF-8 bytes + 8 per message (decision 25). If the request has
   no `max_tokens`, the tenant's `default_max_tokens` is set and sent
   upstream, so the reservation is bounded. A Lua script checks
   `spent + reserved + amount ≤ budget` and adds the reservation, as one
   step.
2. **Reconcile after the call** with the real cost at the serving
   provider's price. Unknown usage (none reported, client gone mid-stream)
   is charged the full reservation (decision 26). Streams of budgeted
   tenants ask upstream for usage and hide that chunk from clients that
   didn't ask.
3. **Reservations expire.** They live in a ZSET scored by expiry (Redis
   `TIME` + 10 minutes, decision 30); every script first drops expired
   ones. A crashed instance frees its reservations after the TTL.
4. **Late spend still counts.** Reconcile adds the actual cost even if the
   reservation had already expired.
5. **One key per tenant per month**, `budget:{tenant}:YYYYMM`, named from the
   gateway's UTC clock (decision 28), kept 40 days.
6. Over budget: `429 insufficient_quota` with `x-should-retry: false`
   (decision 27).

## The overshoot bound

Committed spend can exceed the budget only when a request costs more than
its reservation, or is charged after its reservation expired:

- a provider returns more output tokens than `max_tokens`;
- the price table is lower than what the provider charges (outside the
  gateway's view);
- a request outlives the reservation TTL (10 min), and others reserved the
  freed space in the meantime.

Concurrency alone can't cause overshoot. `TestBudgetUnderConcurrency`
sends 200 concurrent reservations against a budget that fits 50: exactly
50 succeed, and committed spend equals the budget, with 0 left reserved.
`TestLateReconcileStillCounts` shows the third case is recorded rather
than lost.

## Measured

- `BenchmarkLimitsReserveReconcile` (local Redis in Docker Desktop, 20,000
  pairs, 3 runs): p50 354–359 µs, p99 732–829 µs for reserve plus
  reconcile, two round trips.
- Mutation checks: without the expiry sweep, without the refund on
  release, and with an off-by-one in the budget check, 1, 2 and 4 tests
  fail.

## Consequences

- Reservations over-reserve on purpose. A tenant near its budget is
  refused requests that would have fit, until reconcile refunds the
  difference.
- Byte-based input bounds over-reserve English text about 4×; refunded at
  reconcile.

## Rejected alternatives

- **Check then call:** overspends under concurrency.
- **Derive spend from the request log:** the log may drop rows (ADR-0011).
- **Reserve the first candidate's price:** failover to a pricier provider
  would overspend.
