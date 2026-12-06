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

## Stage 1: skeleton and mock (done 2026-12-06)

### Unsupported request fields are rejected, not ignored
- **Claim:** an allow-list of fields. `tools` or `n: 2` gets `400` with `error.param` naming the field.
- **Why:** silently ignoring `tools` returns a plain answer to a caller who asked for tool calls, and the bug shows up far from its cause. It's the same instinct as rejecting unknown policy fields.
- **Follow-up:** "Doesn't that break clients that send harmless extra fields?" → yes, it can. Each field gets added to the allow-list once the gateway actually supports it. Explicit beats surprising.

### Provider 429 becomes 503, not 429
- **Why:** later, the gateway's own limiter uses 429 to mean "**you**, the tenant, are over your limit". A provider's 429 is the *gateway's* capacity problem. Keeping 429 for one meaning tells the caller whose limit was hit. `Retry-After` is passed on, so well-behaved clients still back off.

### One error taxonomy for every provider
- **Claim:** adapters map native failures to `Transient / Timeout / RateLimited / Client / Fatal`. Retry, failover and status mapping read only the kind.
- **Why:** one failover executor works for every provider, and adding a provider means writing one mapping table, not touching retry logic.
- **Detail:** an upstream `400` becomes our `502`, because the *caller* did nothing wrong; we built a bad request.

### `context.DeadlineExceeded` vs `context.Canceled`
- Deadline exceeded: our timeout fired → `504`. Canceled: the client went away → write nothing, and don't log it as a server error (otherwise every impatient user looks like an outage).

### No `http.Server.WriteTimeout`
- **Why:** it caps the *whole* response write, so it would kill long streaming responses. Instead: `ReadHeaderTimeout` (slowloris defence) plus per-request deadlines via `context`.

### Incoming `X-Request-Id` is ignored
- **Why:** client-chosen IDs can collide or be used to plant misleading log lines. The gateway generates its own and returns it.

### The request body is decoded twice
- **Claim:** once into `map[string]json.RawMessage` to find fields outside the allow-list, once into the typed struct.
- **Why:** `DisallowUnknownFields` names the bad field only inside an error *string*. Parsing that string breaks silently if Go rewords it, and `error.param` must name the field. The cost (one extra parse) will show up in the Stage 1 allocs-per-request benchmark.
- **Measured:** 1.2 µs / 16 allocs versus 0.57 µs / 5 allocs for a single pass. That's about 0.6 µs and 11 allocs per request, roughly a quarter of the gateway's own 2.6 µs per request (PLAN.md Stage 1 results).
- **Follow-up:** "Isn't that wasteful?" → it's measured, not guessed: well under a microsecond, against provider calls that take hundreds of milliseconds. If it ever matters, `encoding/json/v2` reports unknown fields in a structured way.

### The overhead benchmark uses a stub provider, not the mock over HTTP
- **Why:** an in-process mock server would add *its own* allocations to the same benchmark (same process), plus HTTP client cost, and blur what's ours. The stub isolates the gateway's work. End-to-end latency, including network, is k6's job (Stage 7).
- **Caveat stated with the number:** the benchmark also builds the `httptest` request and recorder each iteration, so 2.6 µs / 40 allocs is an upper bound.

### The SDK smoke test checks errors, not just success
- **Why:** "OpenAI-compatible" really means existing client code keeps working, including `except openai.NotFoundError`. The script checks that the official SDK turns our errors into its own exception types, with `code` and `param` set.

### Our deadline vs the client leaving, inside the adapter
- **Claim:** the adapter returns `KindTimeout` when *our* context deadline fired, and plain `context.Canceled` when the client left. It checks `ctx.Err()`, not the transport error text.
- **Why:** both look like "the request was aborted" on the wire. Only one of them is the provider's fault, and only that one should count against the provider's breaker later (Stage 3).

### Upstream error bodies are read only for logs, with a 2 KiB cap
- **Why:** the body helps debugging, but it can hold provider internals (test 5 proves none of it reaches the client). The cap stops a huge error page from filling a log line.

### A 200 with zero choices counts as a provider failure (Transient)
- **Why:** "status 200" doesn't prove the answer is usable. Same reasoning as invalid JSON.

### The mock has its own tests
- **Why:** gateway tests are only as trustworthy as the mock. "The mock counts a cancelled request" is tested by itself, so a passing timeout test really means the gateway cancelled the upstream call.

---

## Problems hit
- **`go vet` fails on a module with no packages** ("no packages to vet"). Fixed with a root `doc.go` containing the package docs, a real file rather than a fake stub.
- **staticcheck flags test helpers that no test uses yet** (U1000). The failure-test helpers live in their own file and are committed together with the tests that use them, so every commit stays green.
- **The 413 test takes 0.5 s.** That isn't our timeout. When a handler doesn't read the whole body, Go's HTTP server waits 500 ms before closing the connection, so the 413 response isn't lost to a TCP reset.
- **Smoke test showed each request 6 times.** `curl --retry` retries 503/504 answers by itself (and honours `Retry-After`). That was our curl flag, not the gateway, and it showed the mock counting all 6 cancellations.
_(filled in during the stages)_
