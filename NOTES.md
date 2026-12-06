# Interview notes: Tollgate

What we decided, what went wrong and why it matters, one entry per topic. Each entry has three parts: **the claim**, **the why**, and **the follow-up question an interviewer will probably ask**.

---

## Design phase (2026-12-05)

### Commit point for streaming
- **Claim:** failover is transparent until the first content token is sent to the client. After that we never fail over: the client gets an SSE `error` event and no `[DONE]`.
- **Why:** once a `200` and some tokens are on the wire, they can't be taken back. Holding the opening role-only chunk until the first real token gives us the widest window in which failover is still safe.
- **Follow-up:** "Why not continue the answer on another provider?" → the continuation would be inconsistent or duplicated, and one response would come from two providers, which makes the residency audit ambiguous.

### Policy fails closed, default deny, strict parsing
- **Claim:** if there's no valid policy, nothing runs. An empty allow-list means nothing is allowed. Unknown YAML fields are errors.
- **Why:** a typo like `alowed_regions` must not quietly become "no restriction".
- **Follow-up:** "Isn't that bad for availability?" → yes, on purpose, for this one concern. Availability concerns (rate limits, cache) fail soft instead.

### Invalid policy on reload keeps the last known good snapshot
- **Claim:** an invalid reload keeps the previous validated snapshot and raises an alert.
- **Why:** "fail closed" is about *requests*: no request ever runs without a validated policy. Refusing everything because of an operator's typo would turn a config mistake into an outage.
- **Follow-up:** "What if the new file was meant to revoke access urgently?" → the alert fires and the operator fixes the file. We accept staleness lasting minutes and no wider exposure than the previous validated policy allowed. That trade-off is documented.

### Pinned policy snapshot plus a live check on every call
- **Claim:** every outbound call must be allowed by both the request's pinned decision and the current policy.
- **Why:** a stricter policy applies immediately, even to retries already in flight. A looser policy applies only to new requests. Both are the safe direction.

### Behaviour differs by concern when Redis is down
- **Claim:** rate limit → local fallback at L/N per instance; budget → refuse (no overdraft); cache → bypass; policy → never touches Redis.
- **Why:** rate limits protect availability, budgets protect money, and policy is security. Each fails in the direction that protects what it exists for.

### Budget: reserve, then reconcile
- **Claim:** reserve the worst-case cost atomically before the call and replace it with the actual cost afterwards. Reservations expire, so a crashed instance can't lock budget.
- **Follow-up:** "Where can it still overspend?" → a provider that ignores `max_tokens`, or a token estimate that undercounts. The bound is measured in Stage 5.

### SHA-256, not bcrypt, for API keys
- **Why:** bcrypt slows down brute-forcing of *low-entropy* passwords. A 256-bit random key can't be brute-forced, and a slow hash on every request only costs latency.

### Cache entries from providers that are no longer allowed aren't served
- **Why:** the answer was produced under a policy that has been withdrawn. The conservative reading is easier to defend in an audit, and the cost is one extra provider call.

### Name: Tollgate, not Sentinel
- **Why:** it would collide with Redis Sentinel in the same stack. Tollgate covers both gatekeeping (policy) and tolls (metering).

---

## Stage 0: setup (2026-12-06)

### Dev tools pinned with the `tool` directive in `go.mod`
- **Claim:** staticcheck runs as `go tool staticcheck`. Its version is in `go.mod` and its checksum in `go.sum`.
- **Why:** `go run …@latest` lets CI and laptops drift to different versions, so a lint failure can appear without any code change. The `tool` directive (Go 1.24+) replaces the old `tools.go` blank-import trick.

### Local dependencies bind to 127.0.0.1 only
- **Why:** dev passwords live in `.env.example`, so Redis and Postgres must never be reachable from the network.

---

## Problems hit
- **`go vet` fails on a module with no packages** ("no packages to vet"). Fixed with a root `doc.go` containing the package docs, a real file rather than a fake stub.
_(filled in during the stages)_
