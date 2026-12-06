# ADR-0005: Pinned policy snapshot, live check, and an egress guard on every provider

- **Status:** accepted (2026-12-06, Stage 4)
- **Code:** `internal/policy/store.go` (`Store`, `Guard`), `internal/exec/exec.go` (policy filter); design in DESIGN.md §6.3, decisions 21, 22
- **Evidence:** `internal/exec/leak_property_test.go`

## Context

Policies are reloaded while requests are in flight, and one request can
make several upstream calls (retries, failover). Two questions follow:

1. Which policy applies to a request whose policy changes halfway through?
2. How do we know that no code path (router, retries, failover, and later
   the cache and the embedder) ever calls a provider the policy forbids?

## Decision

Three layers, each enough on its own for the cases it covers:

1. **The executor routes only to candidates the pinned Decision allows.**
   The API evaluates the tenant's policy once, against the snapshot live at
   the start of the request, and pins the `Decision` in the request
   context. Without one, the executor refuses to run.
2. **Pinned plus live.** The snapshot is held in an `atomic.Pointer`. Every
   provider is wrapped in an egress guard that checks each call against the
   pinned Decision **and** the live snapshot. A provider must be allowed by
   both:
   - Tightening a policy applies at once, even to the next retry of a
     request already running.
   - Loosening applies only to new requests.
   Both are the safe direction.
3. **The guard refuses a call with no Decision in its context**, because
   that can only be a bug. Blocked calls are counted in
   `tollgate_policy_egress_blocked_total`. It should stay 0, except right
   after a tightening reload.

A call the guard blocks is handled like an open breaker: no retry, not
counted against the provider, next allowed candidate (decision 21).

## How it is proven

A property test (`pgregory.net/rapid`) generates random scenarios:
- 2–5 providers in random regions, with random prices and a routing strategy;
- random enforce-mode policies;
- random failure scripts (5xx, timeouts, 429 with short or long
  `Retry-After`, 4xx, bad credentials, streams dropping before or after the
  first token);
- random retry settings, breakers on or off;
- 1–3 concurrent requests;
- policy reloads that land between attempts, plus reloads from a goroutine
  running alongside the requests.

Each provider is wrapped in a recorder on each side of the guard. Invariant
for every call that reaches a provider:
- It is allowed by the request's pinned Decision.
- With the guard on, it is also allowed by a snapshot that was live at some
  moment between the two recorders, which is when the guard looked.

That second half is "tightening applies at once", stated without a race. A
reload can land between the guard's check and the call itself, and no
design can close that window short of holding a lock across the network
call.

Results (seed 20261206, `-race`, 30,000 scenarios per run):

| Run | Scenarios with a provider call | Calls checked | Scenarios where the guard blocked a call | Violations |
|---|---|---|---|---|
| guard on | 10,808 | 25,188 | 7,496 | **0** |
| guard off | 13,945 | 39,667 | — | **0** |

The rest of the scenarios made no call, mostly because the random policy
allowed nothing (default deny). The guard-off run shows that the router and
the failover are correct on their own, and that the guard isn't hiding
their bugs.

**Mutation checks** (does the test have teeth?):
- **Broken router** (policy filter removed from the executor): the guard-off
  run fails on the first scenario with a shrunk counterexample. The
  guard-on run still passes: the guard blocked every forbidden call.
- **Guard ignores the live snapshot:** the guard-on run fails within 2
  scenarios.

## Consequences

- Every upstream call pays for one atomic load and two map lookups.
  Measured: the guard's check is about 46 ns per call; evaluating a tenant
  is about 7 ns, `Allows` about 9 ns, with no allocations
  (`internal/policy/bench_test.go`).
- The guard must wrap **every** `Provider`, including the embedding model
  of the semantic cache in Stage 6, which also receives prompts.
- A forbidden call that the router let through is now a counter going up,
  not a silent leak.

## Rejected alternatives

- **Policy checked only once per request:** a tightening reload would not
  stop the retries of a request already running.
- **Only the live snapshot, no pinning:** loosening would apply in the
  middle of a request, and a request's audit record would name a policy
  version that didn't govern all of its calls.
- **No guard, trust the router:** one bug in routing, failover or caching
  becomes a leak. The mutation check shows that the guard turns exactly that
  bug into a refusal.
