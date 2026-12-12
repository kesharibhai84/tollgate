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

## Stage 2: streaming (done 2026-12-06)

### The commit point is the first content token, not the first byte
- **Claim:** chunks without content (the role chunk) are held back; status 200 goes out together with the first token. Before that, failures are HTTP errors; after it, one error event and no `[DONE]` (ADR-0003).
- **Why:** a provider that accepts the request and dies before any text still gets a proper status code, and Stage 3 can still fail over without the user noticing.
- **Follow-up:** "Doesn't holding chunks add latency?" → no. The role chunk has no text, and it's sent the instant the first token arrives. Measured gateway-added TTFT: ~0.25 ms p50.

### Two timers instead of one deadline (decision 12)
- **Claim:** `RequestTimeout` bounds only the wait for the first token. After commit, an idle timer bounds each wait on the provider, and each write gets a deadline.
- **Why:** a single deadline punishes long answers that are flowing fine. Silence is the real failure signal. The idle timer is stopped while writing to the client, so a slow client is never blamed on the provider.
- **How the adapter tells them apart:** the gateway cancels with `context.WithCancelCause`, using a cause that wraps `DeadlineExceeded`. The adapter reads `context.Cause`, so a gateway timer is a `Timeout` (provider's fault) and a bare `Canceled` is the client leaving.

### Pull-based `Recv()` streams, not channels (ADR-0002)
- **Why:** a channel needs a producer goroutine that leaks if the consumer stops reading. `Recv()` gives backpressure for free, and cancellation is just the context. goleak checks the whole `api` package.

### Testing against recorded responses, not documentation
- **Claim:** adapter tests replay responses recorded from the real Ollama (`testdata/`, with a README saying how they were made).
- **Why:** the tests then check what the provider *actually* sends. Recording Gemini caught that the planned model had been withdrawn for new users before a line of adapter code was written, and showed things the docs don't make obvious: CRLF line endings, no `[DONE]`, cumulative usage in every event, and a thinking model that can spend a small token budget before writing any text (empty `content`, `MAX_TOKENS`).
- **Follow-up:** "What about errors you couldn't record?" → the 429-with-`RetryInfo` and invalid-key bodies follow Google's documented error shape, and the test says they weren't recorded. An invalid key comes back as `400 INVALID_ARGUMENT`, and the adapter maps it to `Fatal`, not `Client`: it's our credentials, not the caller's request.

### Gemini adapter details worth defending
- **Key in a header, never the URL:** Go's `*url.Error` includes the URL, so a key in the query string would end up in error logs.
- **Thinking tokens count as completion tokens:** Gemini bills them as output, the same way OpenAI counts reasoning tokens in `completion_tokens`. Metering (Stage 6) depends on getting this right.
- **Several system messages are joined** into Gemini's single `systemInstruction`, and `assistant` becomes Gemini's `model` role.

### Connection reuse bug found by the load test
- **Claim:** the first k6 run failed ~4% of requests. Cause: response bodies closed before EOF, plus Go's default of 2 idle connections per host, so a new TCP connection per request and port exhaustion (`TIME_WAIT` ~16k).
- **Why it matters:** unit tests passed, because sequentially the leftover bytes usually arrive in the same read. It only showed under concurrency. The regression test makes it deterministic by delaying the end of each response by 20 ms.
- **Follow-up:** "How did you find it?" → the failure rate was identical across 3 runs (systematic, not noise), the logs showed only transient connect errors, and `netstat` showed the `TIME_WAIT` pile-up. Fix: drain before close, `MaxIdleConnsPerHost = 100`. Result: 0 failures, 4.8× throughput, p50 TTFT 3.3 ms → 0.39 ms.

---

## Stage 3: resilience (done 2026-12-06)

### Full-jitter backoff, not plain exponential
- **Claim:** the wait before retry n is a random value in `[0, min(max, base·2ⁿ)]`.
- **Why:** with plain exponential backoff, every client that failed at the same moment retries at the same moment, so the retries arrive as synchronized waves against a provider that is already struggling. Random waits spread them out.
- **Test trick:** the executor takes an injected random source and clock, so tests check the exact waits without sleeping.

### A retry budget on top of max_retries
- **Claim:** retries are capped at ~10% of the request rate per instance (token bucket: each request deposits 0.1, each retry withdraws 1, capped at 10).
- **Why:** `max_retries: 2` alone means a fully failing provider receives 3× the traffic exactly when it is down: a retry storm. The budget keeps total load under ~1.1× in that case.

### Error rate over a window, not N consecutive failures (decision 14, ADR-0009)
- **Claim:** the breaker opens when the failure rate over a 10 s bucketed window reaches 50%, once at least `min_requests` calls are in it.
- **Why:** with "N in a row", one success in between resets the count, so a provider failing 80% of the time may never trip.
- **Cost, measured:** ~5 s to open at 100 rps, because pre-fault successes are still in the window. That's the window × failure-rate trade-off.
- **Follow-up:** "Why not share breaker state across instances in Redis?" → a Redis round trip on every request, and a Redis outage would then also break the decision to call providers at all. Cost of per-instance: each instance detects on its own, and probes are up to 3× (at most 9 per cooldown).

### Generation tickets in the breaker
- **Claim:** every allowed call carries the breaker's generation number. A result from an older generation is ignored.
- **Why:** a slow call started while the breaker was closed can finish after it opened (or after it closed again). Counting it would let stale history open a breaker that has just recovered, or close one too early.

### What counts as a failure, and what doesn't
- 4xx (`Client`) and client cancellations are ignored: the request or the caller was the problem, not the provider. Timeouts, 5xx, connection errors, 429 and bad credentials count.
- A 429 with `Retry-After` longer than the time left moves straight to the next candidate, without sleeping.

### Per-attempt timeout: found by thinking about hangs, not errors
- **Claim:** `attempt_timeout` cancels one attempt that hasn't produced its first content token, and the executor fails over. After commit, the timer is stopped and only the idle timeout applies.
- **Why:** without it, a provider that accepts the connection and never answers would hold each request until the overall deadline, and the executor would never get to try the next candidate.
- **Commit deadline for streams:** the executor needs to know the stream's pre-commit deadline to decide whether a retry still fits. It gets it as a value (`WithCommitDeadline`), not a context deadline, because a context deadline would also cut a committed stream (decision 12).

### The chaos result that didn't go as planned
- **Planned metric:** time until the success rate is back to ≥ 99%. **What happened:** success never dropped below 100% in any window, breaker on or off, because retries, failover and the attempt timeout already hide a failing primary.
- **So the breaker's value shows elsewhere:** ~10× fewer calls wasted on the dead provider (~500 against ~4,950), and in the hang case, p99 back to 1–2 ms from second 5 instead of p50 ≈ 1 s for the whole fault.
- **Follow-up:** "So is the breaker pointless?" → no. Without it every request pays for the failure: in latency for a hang, and in load on a provider that is trying to recover. The breaker also makes the half-open probe visible (one slow second after each 30 s cooldown).

### Router is a pure function
- **Claim:** `router.Order(strategy, candidates, estimate, ttft)` takes everything as arguments and returns an ordered list. It doesn't read breakers, clocks or metrics itself.
- **Why:** table tests with no setup. The executor applies breakers on top, so health and preference are separate.
- **Stable sort:** candidates with equal cost or equal latency keep their configured order, so results are deterministic.

---

## Stage 4: tenants, keys, policy (done 2026-12-06)

### Default deny, and fail closed everywhere (ADR-0004)
- **Claim:** every unclear case refuses. Empty `allowed_regions` allows nothing; an unknown field is an error; a missing mode means enforce; one bad file fails the whole load; no policy at startup means `503` and not ready.
- **Why:** an operator mistake must become a refusal and an alert, never a leak. The natural YAML default ("not set = no restriction") is exactly the bug.
- **Follow-up:** "Isn't keeping the old policy on a bad reload fail-open?" → no. That snapshot was validated, and no request runs without one. Denying everything would turn a typo into an outage (decision 2).

### Only fields that are enforced are accepted (decision 17)
- **Claim:** `limits`, `budget` and `cache` are rejected as unknown until Stages 5–6 enforce them.
- **Why:** a tenant who writes `requests_per_minute: 600` must not believe it's active. An accepted but ignored field is a silent "no restriction".

### Pinned decision + live snapshot + egress guard (ADR-0005)
- **Claim:** the request pins the Decision it started with; the guard on every provider checks the pinned Decision **and** the live snapshot.
- **Why:** tightening applies at once, even to the next retry of an in-flight request; loosening only to new requests. Both are the safe direction.
- **How the invariant avoids a race:** a reload can land between the guard's check and the actual send, and only a lock across the network call could prevent that. So the test records the live snapshot on both sides of the guard and asks: "was the call allowed by a snapshot live at some moment between the two?"
- **Guard-blocked call = open breaker** (decision 21): no retry, no breaker count, next allowed candidate. That way a tightening reload doesn't fail a request that another allowed provider can serve.

### The property test, and how I know it isn't vacuous
- **Claim:** 30,000 random scenarios per run under `-race`, 0 forbidden calls, with and without the guard.
- **What's random:** providers and regions, policies, failure scripts (5xx, timeouts, 429 short and long, 4xx, bad credentials, streams dropping before or after the first token), retries, breakers, 1–3 concurrent requests, reloads between attempts and from a goroutine.
- **Teeth:**
  - Counters show 10,808 scenarios with real calls, and 7,496 where the guard blocked a call after a mid-request reload.
  - Mutation 1, removing the router's policy filter: the guard-off run fails on the first scenario, and the guard-on run passes, which is the guard doing its job.
  - Mutation 2, a guard that ignores the live snapshot: the guard-on run fails.
- **Follow-up:** "Why 30,000 and not 10,000?" → random policies often allow nothing, so at 10,000 only about a third of scenarios made any call. I report scenarios *with calls*, not just scenarios.

### SHA-256, not bcrypt (ADR-0013)
- **Claim:** keys are 256 random bits, stored as SHA-256 only, looked up by hash.
- **Why:** bcrypt slows down guessing *low-entropy passwords*. A 256-bit key can't be guessed (~10⁵⁷ years at 10¹² guesses per second), so a slow hash would only add latency to every uncached request.
- **No timing oracle:**
  - The same 401 body for every rejected key.
  - Unknown and revoked keys run the same query; measured p50 304–311 µs vs 307–320 µs.
  - Malformed keys are faster (no lookup), which reveals only that the format, which is public, is wrong.

### Auth cache trade-offs (decision 19)
- **Claim:** valid keys cached 30 s, unknown or revoked keys 5 s, bounded; if Postgres is down, a recently valid key works for up to 5 min and everything else gets `503`.
- **Cost:** revocation takes up to 30 s to apply. **Why the negative cache:** without it, a flood of random keys is a flood of Postgres queries.
- **Follow-up:** "Why `503` and not `401` when Postgres is down?" → the key may well be valid. `401` would tell a valid client its key is bad.

### No auth-off mode
- **Claim:** the gateway won't start without `DATABASE_URL`; tests use an in-memory key table instead of a switch.
- **Why:** an "auth: none" option is one config line away from an open gateway in production.

### Regions are declared, not discovered (decision 18)
- **Claim:** every provider has a required `region` in config, and the README will say the gateway enforces *declared* regions.
- **Why:** the Gemini free tier offers no region choice, and guessing a region from a URL is not a basis for a residency guarantee.

### The cost of all this, measured
- Policy evaluation is ~7 ns and `Allows` ~9 ns, with 0 allocations; the guard is ~46 ns per upstream call.
- The whole handler went from ~3.0 µs to ~4.6 µs per request (cached key check, policy, audit log line). The CPU profile shows the log line is the biggest part. All of this is noise next to a provider's hundreds of milliseconds.

## Stage 5: rate limits and budgets across instances (done 2026-12-08)

### Why the check must be one step (ADR-0006)
- Three instances each enforcing the limit locally give a tenant about 3× its limit, so the bucket lives in Redis. But "read tokens, then write tokens − 1" as two commands is still a race: in my experiment 30 concurrent requests against a burst of 5 were *all* admitted in 19 of 20 runs.
- A Lua script runs in Redis without anything interleaving, so refill, check and take are one step. Same test: exactly 5, every run.
- **Redis `TIME`, not the gateway's clock:** three gateways have three clocks; one clock removes their skew from the arithmetic.

### Different failure answers for different jobs (ADR-0007)
- A rate limit protects availability, so when Redis is down it **fails soft** to a local bucket at 1/3 of the rate per instance. A budget is money, so it **fails closed** (`503`). Policy never touches Redis at all.
- One breaker and a 50 ms timeout keep a dead Redis from slowing every request. The chaos run shows the cost: p50 0.4 ms while down, p99 ~51 ms, because once a second each instance lets one probe wait out the timeout.
- **What the chaos run taught me:** each switch admits one extra burst. The local buckets start full, and the Redis bucket refilled during the outage. It's within the tenant's rate, so I accepted it, but I wouldn't have predicted it on paper.

### Reserve, then reconcile (ADR-0008)
- Cost is known only at the end. So reserve the worst case first (highest price the policy allows × an upper bound of tokens), atomically against `spent + reserved`, then charge the real cost.
- **Reservations expire** (a ZSET scored by expiry, swept by every script), so a crashed instance can't hold budget forever. A late reconcile still records its cost.
- **Unknown usage costs the full reservation:** otherwise disconnecting mid-stream would be free. For budgeted tenants the gateway asks upstream for stream usage and hides that chunk from clients that didn't ask.
- **The input bound is bytes, not "4 characters per token".** Japanese is 3 bytes per character and often about one token per character, so the character estimate could undercount 4×.

### Money is an integer (ADR-0012)
- Micro-dollars in `int64` everywhere, parsed from decimal text, never through a float. A call's cost rounds *up*, so many tiny calls can't each be free.

### Measuring it honestly
- The 20× requirement found a real flake, but in my test, not the limiter: port exhaustion from undrained bodies (below). Worth it for exactly that reason.
- Limiter cost: ~180 µs p50 per request, most of it the round trip through Docker Desktop. Next to a provider's hundreds of milliseconds it's small, but it's not the nanoseconds of the policy check.

---

## Stage 6: caching and the threshold eval (done 2026-12-09)

### A cache is a second way out
- A cached answer was produced by some provider. If the tenant's policy now forbids that provider, serving the answer is the same leak as calling it, so the cache asks the same question the egress guard asks (`Verdict`) before serving.
- The embedder sees the prompt too, so it is a provider behind its own guard. The cache checks first, so a tenant that can't use it simply gets no semantic cache instead of a blocked call that sets off the egress alarm.

### Measuring the semantic cache said "don't ship it"
- I expected to pick a threshold. Instead no threshold of six embedder settings keeps wrong answers under 1% and still serves paraphrases. Embeddings capture *topic*, not *direction*: "kilometers to miles" and "miles to kilometers" are almost the same vector (0.994), and a real rewording like "What is an LLM?" / "Explain large language models" scores lower.
- The best point (mxbai, 0.870) would serve a wrong answer in 8.7% of hits on the workload for 1.4 points of extra hit rate. So it ships off, and the eval is the deliverable.
- Who checked the labels matters: the pairs were written and then re-checked by the same author (Claude), so the report says so rather than "hand-reviewed". The re-check rewrote nine pairs: negatives whose answers overlapped ("Is it safe to eat raw eggs?" / "Why is it not safe?"), questions meaningless on their own ("Reply as a pirate."). Removing the easy cases made every embedder slightly worse.
- Hand-labelled data limits what you can claim: 180 negatives can't prove a false-hit rate below ~1.7% even with zero errors.

### Exact search is fine until a scope is large
- Filtering by tenant and scope first, then exact cosine, costs 2 ms at 1,000 rows and 21 ms at 10,000. An embedding is 10 ms, so HNSW only pays off past ~10,000 rows in one scope, and brings a recall question with filters.

## Problems hit
- **`go vet` fails on a module with no packages** ("no packages to vet"). Fixed with a root `doc.go` containing the package docs, a real file rather than a fake stub.
- **staticcheck flags test helpers that no test uses yet** (U1000). The failure-test helpers live in their own file and are committed together with the tests that use them, so every commit stays green.
- **The 413 test takes 0.5 s.** That isn't our timeout. When a handler doesn't read the whole body, Go's HTTP server waits 500 ms before closing the connection, so the 413 response isn't lost to a TCP reset.
- **Smoke test showed each request 6 times.** `curl --retry` retries 503/504 answers by itself (and honours `Retry-After`). That was our curl flag, not the gateway, and it showed the mock counting all 6 cancellations.
- **A mutation test that hangs instead of failing.** Breaking cancellation made the disconnect test's servers unable to shut down (the gateway waited on the frozen mock forever), so the failure only surfaced as a test-binary timeout. Run mutation checks with `go test -timeout 10s`.
- **Gemini model withdrawn for new users.** `gemini-2.5-flash-lite` still appears in `ListModels` but returns `404` "no longer available to new users". The model list isn't proof that a model can be called.
- **A zsh trap that looked like a provider outage.** URLs built as `"$B/$M:generateContent"` returned `404` with an empty body, which I first wrote down as "Gemini returning 404 with an empty body". The real cause: in zsh, `$M:g…` and `$M:s…` are *parameter modifiers*, so the variable was rewritten and the URL was wrong. Every call with a literal URL worked. Fix: always brace variables next to a colon (`${M}:generateContent`). Lesson: before blaming the remote side, print the exact request you sent.
- **A test that depended on Go's map iteration order.** The "cheapest first" test built candidates from a map, so it passed or failed at random. Fixed with a fixed slice, most expensive first, so a sort that does nothing fails.
- **A variable shadowing a generic function.** A local `attempt` variable hid the generic `attempt[T]` function, which gave a confusing compile error. Renamed the function to `tryOnce`.
- **zsh doesn't split `$var` into words** (unlike bash), so a loop over `"errors off"` passed one argument. Used a function with explicit arguments instead.
- **`gh run watch` picked up the previous CI run.** Check a specific commit with `gh run list --commit <sha>`.
- **`NewSnapshot` rejected policies built in code.** It validated before defaulting `mode`, so a `Policy` literal without a mode failed where the same YAML passed. Fixed by defaulting first, in one place for both paths.
- **A mutation check that "passed" because it didn't compile.** Replacing the filter condition with `true` left a variable unused, so the package didn't build and my grep for `FAIL` lines showed nothing. Check that a mutated build compiles before reading its test output.
- **Benchmark numbers doubled halfway through a run.** Another process loaded the machine (load average 5). Before/after comparisons are now interleaved in the same run, using a git worktree for the "before" commit.
- **goleak caught goroutines from go-redis v9.24.** Its maintenance-notification feature starts goroutines that outlived `Close`. Disabled with `MaintNotificationsConfig{Mode: ModeDisabled}`, since we don't use it.
- **Lua's `tostring` lost precision.** It keeps 14 significant digits, so fractional tokens written back to Redis drifted. Numbers now leave Lua through `string.format("%.17g")`, and integers (micro-dollars) through `%.0f`, since large integers would otherwise switch to exponent notation.
- **A test that ran out of local ports.** The three-gateway test closed `429` bodies without reading them, and Go's default client keeps only 2 idle connections per host, so about 21,000 requests opened 21,000 TCP connections. The first run passed; the next 19 failed with `can't assign requested address`. Fix: drain bodies and use one client with a pool per goroutine.
- **A breaker that opened on a success.** The windowed breaker trips when ≥50% of ≥3 calls failed, so after two failures the first success (2 of 3 failed) opened it. The embedder-recovery test had to fail enough calls to open it, wait out the cooldown, then probe.
- **A threshold that "met" the target by serving nothing.** At 0.995 nomic had 1 false hit in 180 and 0 true hits, which passes "≤1% false hits". The rule now requires at least one true hit.
- **Test entries that matched each other.** In the forbidden-entry fallback test, the second stored answer was itself a valid semantic hit for the first request. Each entry is now stored under a policy that allows only its own provider.
