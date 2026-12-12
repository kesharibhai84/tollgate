# Plan

> Status: **Approved 2026-12-05.** There are 8 stages plus a short Stage 0, roughly one per weekend.
> Eight weekends is tight. Items marked *(stretch)* get cut first if a stage runs long.
> After each stage, its **Results** block gets filled in with what was actually done and measured.

## How every stage runs
1. **Concepts:** I explain the ideas and the trade-offs, and we agree the design (adjusting DESIGN.md or writing an ADR if anything changes).
2. **Failure tests: you write them.** The lists below say *what* to test (Given / When / Then), not how. I review your tests and point out gaps.
3. **Implementation:** I help implement until your tests and mine pass. I write the scaffolding, the test helpers and the happy-path tests.
4. **Run everything:** `go test -race ./...`, integration tests, and the stage's measurement.
5. **Commit in small steps** using Conventional Commits (`feat(policy): …`, `test(exec): …`, `docs(adr): …`). Then update this file, NOTES.md, and the ADRs.

**Definition of done for every stage:** CI is green (vet + `go test -race`), there are no TODOs in the stage's code paths, the ADRs for its decisions are written, the Results block below is filled in with real numbers, and NOTES.md has the stage's talking points.

---

## Stage 0: Setup (one evening)
**Goals**
- Install the missing tools. Go 1.27 is present. **Docker, Ollama and k6 were not found on PATH.** Docker Desktop is free for personal use; Colima is a free, open-source alternative. Then `ollama pull llama3.2:1b` (a small chat model) and `ollama pull nomic-embed-text`.
- Create a Gemini API key on a **personal** Google account in AI Studio (free tier, no billing).
- Run `git init`, add a Go module, `.gitignore`, LICENSE (MIT or Apache-2.0), and a GitHub Actions workflow (vet, test -race, staticcheck).
- ~~Settle the open decisions in DESIGN.md §10.~~ Done 2026-12-05 (all recommended options).

**Done when:** CI is green on an empty module, and `docker compose up redis postgres` works.

**Results (2026-12-06)**
- Toolchain: Go 1.27.0, Docker 29.10.1 / Compose v5.8.1, Ollama 0.40.21 (`llama3.2:1b`, `nomic-embed-text`), k6 2.4.0. Machine: Apple M5, 10 cores, 32 GB (recorded because every later performance number depends on it).
- Module `github.com/kesharibhai84/tollgate`, Apache-2.0. staticcheck v0.8.2 pinned via the `tool` directive in `go.mod`.
- `make check` (vet + staticcheck + `test -race`) passes locally, and the first GitHub Actions run passed on commit `05bef9b`: https://github.com/kesharibhai84/tollgate/actions/runs/47608066587
- `make up` brings up Redis 8 (AOF everysec) and Postgres 16.16 with pgvector 0.8.7 available; both report healthy.
- Not done yet: Gemini API key (needed from Stage 2).

---

## Stage 1: Skeleton, mock provider, non-streaming proxy
**Concepts:** what the OpenAI wire format is; why we need an error taxonomy; `context` deadlines; how to structure a Go HTTP service; why `mockllm` speaks the OpenAI format (so k6 can call it directly to give an overhead baseline).

**Build**
- `cmd/mockllm`: an OpenAI-compatible server. Behaviour is controlled per request by headers (`X-Mock-Latency`, `X-Mock-TTFT`, `X-Mock-Error-Rate`, `X-Mock-Fail-After-Chunks`, `X-Mock-Hang`, `X-Mock-Status`, `X-Mock-Retry-After`) and globally through an admin endpoint (to flip it to failing during a chaos test). It is deterministic given a seed.
- The `Provider` interface, typed errors, and the `openaicompat` adapter.
- `POST /v1/chat/completions` (non-streaming) → a single configured provider. OpenAI-style error bodies. Request size limit. `/healthz`.

**Failure tests you write**
- Malformed JSON body → `400`, error type `invalid_request_error`.
- Body over the limit → `413`.
- Missing `messages`, or an empty `messages` array → `400`.
- Unknown model → `404` `model_not_found`.
- Mock returns 500 → gateway returns `502`, and the error body doesn't leak upstream internals.
- Mock sleeps longer than the request deadline → `504` within deadline + ε, and the upstream request's context is cancelled (assert on the mock side).
- Mock returns 200 with invalid JSON → `502`, not a panic.
- Request contains an unsupported field (e.g. `tools`), or `n: 2` → `400`, and `error.param` names the field (decision 7).
- Mock returns `429` with `Retry-After: 7` → gateway returns `503` with a `Retry-After` header (decision 8).

*Mock controls built in Stage 1:* latency, status, `Retry-After`, hang, raw body. TTFT and fail-after-N-chunks arrive with streaming in Stage 2; a seeded error rate arrives with chaos testing in Stage 3.

**Metric:** the first rough overhead number. A Go benchmark of a handler against an in-process mock (allocations per request) is enough for now; k6 comes later.

**Done when:** the OpenAI Python SDK, pointed at the gateway, gets a completion from the mock.

**Results (2026-12-06)**
- All 9 failure tests pass (`internal/api/handler_failure_test.go`). They were run against the unimplemented code first, and each failed for the expected reason. The whole suite passed 20 consecutive runs with `-race` (the deadline test depends on timing). Extra adapter tests in `internal/provider/openaicompat/client_test.go` cover 401/403/400, connection refused, deadline vs cancel, and both forms of `Retry-After`.
- CI green on `ab71347`: https://github.com/kesharibhai84/tollgate/actions/runs/47620150649
- **Done-when met:** `examples/python/sdk_smoke.py` with the official `openai` Python SDK 3.65.0 gets a completion through the gateway. Gateway errors also map to the SDK's own exceptions: unknown model → `NotFoundError` with `code="model_not_found"`; `n=2` → `BadRequestError` with `param="n"`.
- **Metric** (`go test -run '^$' -bench . -count 6 ./internal/api/`, Go 1.27.0, Apple M5; spread across the 6 runs in brackets):

  | Benchmark | ns/op | B/op | allocs/op |
  |---|---|---|---|
  | `GatewayOverhead`: full handler chain, stub provider, no network | 2,584–2,631 | 8,442 | 40 |
  | `DecodeChatRequest`: our allow-list pass + typed pass + validation | 1,194–1,234 | 880 | 16 |
  | `DecodeSinglePass`: a plain `json.Unmarshal`, for comparison | 568–575 | 304 | 5 |

  - **What `GatewayOverhead` includes:** building the `httptest` request and recorder each iteration. It's an upper bound on the gateway's own cost, not a pure number. It doesn't cover network or upstream HTTP; k6 measures those in Stage 7.
  - **Cost of the two-pass decode (decision 7):** about 0.6 µs and 11 allocations per request, roughly a quarter of `GatewayOverhead`. That's kept for now. `encoding/json/v2` is the way out if it ever matters.

---

## Stage 2: Streaming, the commit point, real adapters
**Concepts:** the SSE format; `http.Flusher` and `http.ResponseController`; why the global `WriteTimeout` breaks streams; **the commit point** (DESIGN §6.1); NDJSON (Ollama) versus SSE (Gemini) framing; translating between message formats.

**Build**
- The SSE relay with per-chunk flush, delayed commit (hold the role chunk until the first token), and the error event without `[DONE]`.
- Inter-chunk idle timeout; client disconnect → upstream cancellation.
- Adapters: `ollama` (native `/api/chat`, NDJSON) and `gemini` (`streamGenerateContent?alt=sse`), both mapped to the common error taxonomy.
- Write ADR-0002 and ADR-0003.

**Failure tests you write**
- Upstream fails **before the first token** → the client gets an HTTP error status with a JSON body, and **no** `text/event-stream` headers.
- Upstream fails **after N chunks** → the client receives exactly N content chunks, then one `data: {"error":…}`, and **no** `[DONE]`.
- Upstream sends the role chunk and then dies → this still counts as before commit (HTTP error, not a 200).
- Upstream hangs mid-stream → the error event arrives within idle timeout + ε.
- Client disconnects mid-stream → the mock observes cancellation within X ms (you choose X and justify it).
- Malformed chunk mid-stream → error event, no panic, no goroutine leak (check with `goleak`, or by counting `runtime.NumGoroutine` before and after).
- Verify the official OpenAI Python **and** Node SDKs raise an exception on the error event. *(This is a manual or scripted check, and the result goes in NOTES.md.)*

**Metric:** gateway-added time to first token against the mock (p50/p99, a small local k6 run).

**Done when:** a streaming chat works end-to-end against the mock, Ollama and Gemini.

**Results (2026-12-06)**
- All 7 stream failure tests pass (`internal/api/handler_stream_failure_test.go`), as does the whole suite in 20 consecutive `-race` runs, with goleak checking the `api` package for leftover goroutines. Before the implementation, 5 failed for the expected reasons. Tests 1 and 5 already passed thanks to Stage 1's context plumbing. Breaking cancellation on purpose made test 5 fail (it hung until the test timeout).
- **SDKs on the error event:** the official OpenAI Python SDK 3.65.0 and Node SDK 6.49.0 both raise `APIError` when a stream fails after commit (`examples/python/stream_smoke.py`, `examples/node/stream_smoke.mjs`).
- **Done-when met:** streaming and non-streaming chats work end to end through the gateway against the mock, a local Ollama (`llama3.2:1b`) and Gemini (`gemini-3.5-flash-lite`, free tier, two manual calls), including usage in the final chunk with `stream_options.include_usage`. The Gemini key is read from the environment and sent only in a header; it appears in no log line or fixture.
- **Adapters are tested against recorded responses** (`internal/provider/{ollama,gemini}/testdata/`, each with a README saying how they were recorded), so CI never calls a real provider. Two Gemini error bodies (429 with `RetryInfo`, 400 `API_KEY_INVALID`) couldn't be triggered safely on a personal key; those tests use Google's documented error shape and say so.
- **Bug found by the metric run:** the first k6 run failed about 4% of requests and left about 16,000 sockets in `TIME_WAIT`. Upstream responses were closed before being read to the end, and Go's default client keeps only 2 idle connections per host, so most requests opened a new TCP connection until local ports ran out. Fixed in `4f25a00` (drain before close, 100 idle connections per provider). A regression test counts connections.
- **Metric** (`k6 run scripts/k6/ttft.js`: 10 VUs, 30 s against the mock directly, then 30 s through the gateway; k6 2.4.0 on the same Apple M5 as both servers; 3 runs, the spread across runs in brackets). TTFT is time to first byte, which for the gateway is the first content token (the commit point):

  | | p50 | p90 | p99 | requests per 30 s |
  |---|---|---|---|---|
  | Mock directly (baseline) | 141 µs | 232–234 µs | 431–441 µs | ~1.09 M |
  | Through the gateway | 389–392 µs | 699–705 µs | 1.15–1.16 ms | ~0.49 M |
  | Through the gateway, *before the fix* | 3.33–3.35 ms | 4.44–4.50 ms | 7.50–7.56 ms | ~0.10 M, 4% failed |

  - **Gateway-added TTFT:** about 0.25 ms at p50 and 0.7 ms at p99, measured against a mock with no artificial delay. Real providers take hundreds of milliseconds to the first token.
  - **Caveat:** the load generator, gateway and mock share one machine, so they compete for CPU. These numbers compare configurations; they don't predict production latency.
- **Gemini model changed** (decision 11): `gemini-2.5-flash-lite` now returns `404` "no longer available to new users", although `ListModels` still lists it. Replaced by `gemini-3.5-flash-lite`, which Google's error message recommends.

---

## Stage 3: Resilience: retries, circuit breaker, router, failover
**Concepts:** exponential backoff with full jitter (and why plain exponential synchronizes clients); retry storms and retry budgets; circuit-breaker states; EWMA; why the router is a pure function; failover only before commit.

**Build**
- `resilience`: the breaker (rolling window, minimum request count, half-open probes) and retry with backoff, jitter and a budget.
- `router`: cheapest / fastest / task-based, returning an ordered candidate list.
- `exec`: the failover executor, integrated with the commit point.
- Multiple mock instances in config (`mock-jp`, `mock-eu`, `mock-us`).
- Minimal Prometheus metrics (requests, attempts, breaker state), enough for the chaos measurement.

**Failure tests you write**
- A 4xx from the provider is **never** retried and never trips the breaker.
- A 5xx is retried at most `max_retries` times, then fails over to the next candidate.
- **No retry and no failover after commit** (fail after 1 chunk; assert exactly one upstream attempt).
- Retries respect the overall deadline (a backoff would exceed the remaining time → stop and return `504`).
- `Retry-After: 30` with a 5 s deadline → fail over immediately; no sleeping.
- Breaker: K failures → open → requests skip that provider with **zero** upstream calls → after the cooldown, exactly the configured number of half-open probes → close on success, reopen on failure. Use an injectable clock; no `time.Sleep` in tests.
- All candidates open → `503` fast (assert latency under a small bound and zero upstream calls).
- Retry budget exhausted → no further retries even though the errors are retryable.

**Metric: failover recovery time.** A k6 run at a constant rate while the primary mock is flipped to 100% errors. Measure the time from the flip until the success rate is back to at least 99%, with the breaker on and with it off.

**Done when:** the chaos run shows recovery with the breaker on, and the number is recorded.

**Results (2026-12-06)**
- **Failure tests:** all 10 executor tests (`internal/exec/exec_failure_test.go`, 16 cases with subtests) plus 3 attempt-timeout tests (`internal/exec/attempt_test.go`) pass, along with the breaker, backoff, budget, router and config tests. The whole suite passed 20 consecutive `-race` runs. The tests use a fake clock: no test sleeps to wait for a breaker or a backoff.
- **Mutation checks:** treating a 4xx as retryable and as a breaker failure made test 1 fail. Moving the commit point past the first content token (so a stream that failed after its first chunk was still failed over) made test 3 fail. Both tests had passed against a naive executor, which is why they got mutation checks. The code was restored afterwards.
- **Beyond the plan:** a per-attempt timeout (`resilience.attempt_timeout`), because without it a provider that *hangs* (rather than erroring) is never failed over. It covers only the time to the first content token; a committed stream isn't cut (test in `attempt_test.go`).
- **Metric: failover recovery** (`scripts/chaos/run.sh <errors|hang> <on|off>`): k6 at a constant 100 requests/s for 60 s against model `mock-model` (ordered `mock-jp → mock-eu → mock-us`). At 15 s, `mock-jp` is flipped either to 100% `500` errors or to hanging. Config: `config/chaos-breaker-{on,off}.yaml` (max_retries 1, attempt_timeout 1 s, breaker: 10 s window, min 10 requests, failure rate 0.5, cooldown 30 s). Two runs of each; ranges cover both. Times are seconds after the flip, in 1-second windows by request start:

  | Fault | Breaker | Success rate (worst window) | p99, first 5 s | p50 / p99, seconds 10–29 | Calls wasted on mock-jp | Retries of mock-jp |
  |---|---|---|---|---|---|---|
  | 500 errors | on | 100% | 18–51 ms | ≤1 ms / 1–2 ms | 486–496 | 54–55 |
  | 500 errors | off | 100% | 29–47 ms | ≤1 ms / 30–50 ms | 4,959 | 459 |
  | hang | on | 100% | 1,045–2,051 ms | ≤1 ms / 1–2 ms | 534–559 | 61–63 |
  | hang | off | 100% | 2,038–2,050 ms | 1,001 ms / 2,031–2,051 ms | 4,948 | 449 |

  - **The planned definition ("time until success is back to ≥ 99%") never triggered:** success never dropped below 100% in any window, with or without the breaker, because retries, failover and the attempt timeout already hide a failing primary. So the breaker's effect shows in latency and wasted calls instead.
  - **Recovery time with the breaker on:** in the hang case, p99 was back under 100 ms from the **5th second** after the flip in both runs; without the breaker it never came back (p50 ≈ the 1 s attempt timeout for all 45 s of the fault). The ~5 s is how long the windowed breaker needs to see a 50% failure rate when the 10 s window still holds pre-flip successes (ADR-0009).
  - **Wasted upstream calls:** about 10× fewer with the breaker on (≈490–560 against ≈4,950).
  - **The half-open probe is visible:** one 1-second window around second 34–35 (just after the 30 s cooldown) had p99 ≈ 1 s while the probes waited out the attempt timeout against the still-hanging mock.
  - **Caveats:** one machine (Apple M5) runs k6, the gateway and 3 mocks; the mock answers instantly, so the latencies compare configurations and don't predict production. Only `mock-jp` fails; a fault on every provider would end in `503`, which `TestAllBreakersOpenFailsFast` covers.

---

## Stage 4: Tenants, keys, policy engine, leak-proof property test
**Concepts:** hashing high-entropy keys (SHA-256 versus bcrypt); fail closed and default deny; strict YAML parsing; `atomic.Pointer` snapshots; the pinned-plus-live intersection; property-based testing, shrinking, and how to show a test has teeth (mutation check).

**Build**
- Postgres migrations, `gwctl key create|revoke`, the auth middleware with a TTL cache.
- `policy`: loader and validator, snapshot, evaluator → `Decision`, reload (polling + SIGHUP), and `record` mode.
- The **egress guard** wrapping every provider.
- Audit fields carried through to the response headers and the log struct.
- ADRs 0004, 0005, 0013.

**Failure tests you write**
- Missing, revoked, malformed or unknown key → `401`. The response time doesn't differ noticeably between these cases (no oracle about which keys exist).
- Policy file with an unknown field → validation error. At startup: not ready, all requests `503`.
- Empty `allowed_regions` → every request denied (default deny).
- `deny_providers` beats `allowed_regions`.
- A tenant with a valid key but no policy → `403`.
- Reload to an invalid file → the last known good snapshot stays active, `policy_reload_failed` = 1, and requests keep using the old policy (DESIGN §10, decision 2). Then a valid reload clears the flag.
- **Tightening reload mid-request:** a request is retrying on provider X, and the policy reload removes X → the next attempt is blocked by the guard.
- No `Decision` in the context → the guard refuses the call.
- **Property test (with my help on the generators):** random policies × random failure scripts × concurrent reloads. Invariant: zero forbidden egress calls. Run it (a) with the guard on and (b) with the guard **off**.
- **Mutation check:** a broken router is caught by the property test when the guard is off.

**Metrics:** `0 violations / N scenarios` (record N and the seed); policy evaluation cost from a benchmark (ns/op, allocs/op).

**Done when:** the property test passes at N ≥ 10,000 scenarios under `-race`, and the mutation check fails as expected.

**Results (2026-12-06)**
- **Done-when met:** the leak property test passes 30,000 scenarios per run under `-race` (seed `20261206`), and both mutation checks fail as expected (details below).
- **Failure tests**, all passing; the whole suite passes with `-race`, and CI now runs a Postgres service for the store tests:
  - `internal/policy`: strict parsing, default deny, deny beats allow, missing policy, all-or-nothing directory load, last known good on reload, the startup case, SIGHUP and polling, and the guard. These ran against stub code first: 13 failed before one panicked and stopped the run. The other packages' tests were written together with their code and checked by the mutations below instead.
  - `internal/auth`: identical rejections, TTL cache, revocation, Postgres down, cache bound, key format.
  - `internal/exec/policy_test.go`: no Decision, filtering, failover inside the allowed set, record mode, and the **tightening reload mid-request** (jp gets exactly 1 call, the retry is blocked by the guard, the request fails over to eu).
  - `internal/api/auth_policy_test.go`: the HTTP answers, and that no refusal reaches the provider.
  - `internal/store`: key lifecycle against a real Postgres, the secret never stored, concurrent migrations.
- **Mutation checks:**
  - **Router without the policy filter:** the guard-off property run fails on its first scenario with a shrunk counterexample; the guard-on run still passes (the guard blocked every forbidden call); 3 executor tests fail.
  - **Guard ignoring the live snapshot:** the guard-on property run fails within 2 scenarios, and `TestGuardAppliesLiveTightening` fails.
  - **Deny no longer beating allow:** 3 policy tests fail.
  - **Revoked keys treated as valid:** 3 auth tests fail.
- **Metric: violations / scenarios** (`go test -race -run TestNoForbiddenEgress ./internal/exec -rapid.checks=30000 -rapid.seed=20261206`):

  | Run | Scenarios | With a provider call | Calls checked | With a guard block | Violations |
  |---|---|---|---|---|---|
  | guard on | 30,000 | 10,808 | 25,188 | 7,496 (15,682 calls blocked) | **0** |
  | guard off | 30,000 | 13,945 | 39,667 | — | **0** |

  The run is 30,000 rather than 10,000 because random policies often allow nothing (default deny), so at 10,000 only ~3,500 scenarios made a call. At 30,000, over 10,000 scenarios make one in both runs. Each run takes about 5 s.
- **Metric: policy evaluation cost** (`go test -bench . ./internal/policy`, 100 tenants, Apple M5, 3 runs):

  | Benchmark | ns/op | allocs/op |
  |---|---|---|
  | `Evaluate` (once per request) | 7.4–7.5 | 0 |
  | `Allows` (once per candidate) | 9.2–9.4 | 0 |
  | `GuardCheck` (once per upstream call, with a stub provider) | 45–47 | 1 (the stub's response, not the guard) |

  - **Whole handler** (`BenchmarkGatewayOverhead`, before and after Stage 4, interleaved, 6 runs each): 2.95–3.07 µs and 43 allocs before, 4.54–4.87 µs and 64 allocs after. That's about +1.6 µs per request, now including the key check (cached), policy evaluation and the audit log line, which a CPU profile shows as the largest part.
- **401 timing** (`scripts/auth/key_timing.py`: 300 keys of each kind, each used once so every lookup hits Postgres, interleaved, 3 runs). p50 is 304–311 µs for unknown keys and 307–320 µs for revoked keys, which can't be told apart. Malformed keys take 120–124 µs: they skip the lookup, by design (decision 20), and that reveals only a wrong format. The unit tests check what can be checked deterministically: identical bodies and the same number of lookups.
- **End to end** (real gateway, Postgres, 3 mocks, keys from `gwctl`):
  - acme-jp's request for the cheapest model went to jp, not to the cheaper us (header `X-Tollgate-Region: jp`).
  - globex-us in record mode was served by jp and counted in `tollgate_policy_would_deny_total`.
  - A tenant without a policy got `403`, a bad key `401`.
  - A SIGHUP tightening applied immediately; a broken file kept the last good snapshot and set `tollgate_policy_reload_failed 1`.
  - The chaos run still passes through auth and policy (6,001 requests, 0 failed).
- **Changed from the plan:**
  - Policies live in a directory, one file per tenant (decision 16).
  - Only enforced fields are accepted (decision 17).
  - Regions are declared per provider (decision 18).
  - There is no auth-off mode (decision 19).
  - Malformed keys skip the lookup (decision 20).

---

## Stage 5: Distributed rate limits and budgets
**Concepts:** why per-instance limits multiply; Lua atomicity in Redis; using Redis `TIME` to avoid clock skew; hash tags; the reserve/reconcile pattern; fail soft versus fail closed per concern; TTL-based recovery from instance crashes.

**Build**
- Lua token bucket; Lua budget reserve and reconcile with a ZSET of reservations with expiry.
- A local fallback limiter, and a Redis breaker with a short timeout.
- Compose: 3 gateway replicas behind nginx.
- ADRs 0006, 0007, 0008, 0012.

**Failure tests you write**
- **Integration:** 3 gateway instances share one Redis, and M goroutines fire requests concurrently. Accepted requests ≤ `burst + rate × elapsed`, with overshoot exactly 0.
- Budget under concurrency: 200 concurrent requests against a budget that fits 50 → total committed spend ≤ budget.
- Reconcile refunds the difference: a reservation of 1024 tokens and actual use of 10 → the budget reflects 10.
- An instance "crashes" after reserving (it never reconciles) → the reservation expires, and the budget becomes available after the TTL.
- Redis is stopped mid-test → the rate limit switches to local fallback (a metric shows it); a tenant with a budget gets `503` (fail closed); the policy is unaffected.
- Redis is slow (a proxy adds latency, or a paused container) → the request isn't slowed beyond the Redis timeout.
- Month boundary: spend resets for the new month key.

**Metrics:** overshoot under 3 instances (target 0, measured); limiter-added latency p50/p99; budget overshoot bound.

**Done when:** the 3-instance test passes repeatedly (run it 20 times and record any flakes), and the Redis-down chaos test is documented.

**Results (2026-12-08)**
- **Done-when met:** `TestThreeGatewaysShareOneRateLimit` passed 20 of 20 runs under `-race`, after a fix to the test itself (below). The Redis-down run is documented in ADR-0007.
- **Failure tests**, all passing; the whole suite passes with `-race`, and CI now runs a Redis service:
  - `internal/limits` (real Redis, with a TCP proxy that can drop or delay traffic): shared bucket across 3 instances, Retry-After, the fallback bucket, 200 concurrent reservations against a budget for 50, refund on reconcile, a crashed reservation expiring, late spend still counted, the month boundary, Redis stopped mid-test, and slow Redis bounded by the timeout.
  - `internal/api/limits_test.go`: three gateways sharing one limit, the `429` and `503` answers, `default_max_tokens` sent upstream, actual usage charged, and stream usage charged but hidden from a client that didn't ask for it.
  - **A flake, in the test:** the first 20-run attempt failed 19 times with `can't assign requested address`. The test closed `429` bodies without reading them, and the default client keeps only 2 idle connections per host, so each of about 21,000 requests per run opened a new TCP connection and later runs ran out of local ports. With one shared, larger pool and drained bodies: 20 of 20.
- **Mutation checks:** without the expiry sweep, 1 test fails; without the refund on release, 2; with an off-by-one in the budget check, 4; showing the usage chunk to a client that didn't ask for it, 1.
- **Metric: overshoot under 3 instances**:

  | Test | Runs | Admitted | Bound | Overshoot |
  |---|---|---|---|---|
  | Lua bucket, 30 concurrent requests, burst 5, no refill (`TestRateLimitIsSharedAcrossInstances`) | 20 | 5 every time | 5 | **0** |
  | Check-then-set, same test (`TestNaiveCheckThenSetOvershoots`, opt-in) | 20 | 30 (19 runs), 28 (1 run) | 5 | 23–25 |
  | 3 gateways over HTTP, 30 goroutines for 2 s, 10/s burst 10 | 20 | 29 every time | 30 | **0** |
  | `make cluster` (3 replicas behind nginx), 40/s for 20 s against 20/s burst 20 | 1 | 419 | 420 | **0** |

  In the cluster run nginx spread requests evenly: 668, 667 and 668 per replica.
- **Metric: limiter latency** (`go test -run x -bench Limits -benchtime 20000x ./internal/limits`, Redis 8.12 in Docker Desktop on an Apple M5, 3 runs):

  | Call | p50 | p99 |
  |---|---|---|
  | rate limit (`Allow`, one script) | 177–180 µs | 415–556 µs |
  | budget (reserve + reconcile, two scripts) | 354–359 µs | 732–829 µs |

  Most of this is the round trip through Docker Desktop's port forwarding, not the scripts.
- **Metric: budget overshoot bound:** concurrency adds none. 200 concurrent reservations against a budget that fits 50 got exactly 50, and committed spend equalled the budget. Overshoot is possible only when a request costs more than its reservation (a provider over `max_tokens`, or a price table below the real price) or outlives its reservation's 10 minutes; ADR-0008 lists the cases. The input bound counts bytes, so Japanese text isn't undercounted.
- **Redis-down chaos** (`scripts/chaos/redis_down.sh`: 3 gateways, k6, Redis stopped from 10 s to 25 s, 2 runs that agree):
  - limited tenant (20/s, sent 40/s): 21.2/s admitted while down (fallback at 1/3 per instance), 21.9/s before;
  - budgeted tenant: 460 of 462 requests got `503` while down, and the 2 that passed started before Redis stopped; back to `200` about 1 s after Redis returned;
  - tenant with neither: 100% `200`, p99 1.2 ms while down;
  - the fallback gauge was 1 on all three instances throughout, and back to 0 within a second.
  - **Found by the run:** each switch to or from the fallback admits one extra burst (38 admitted in the second Redis stopped, 59 in the two seconds after it returned). ADR-0007 records it as accepted.
- **Changed from the plan:**
  - Limits and budgets live in the policy file (decision 23), not a separate config.
  - The month key comes from the gateway's clock, not Lua (decision 28): Redis Cluster forbids keys a script didn't declare.
  - Reservation size uses bytes, not the 4-characters-per-token estimate (decision 25).

---

## Stage 6: Exact cache, semantic cache, threshold eval
**Concepts:** canonicalizing requests for cache keys; why caching only at temperature 0; tenant isolation; embeddings and cosine similarity; HNSW; precision and recall versus the false-hit rate; choosing a threshold under a constraint.

**Build**
- Exact cache in Redis with SSE replay for streaming requests.
- Semantic cache: the embedder through the egress guard, pgvector storage, scope-key filtering.
- `eval/semantic-cache/`: a dataset (JSONL of labelled pairs, **hand-reviewed** by you) and a runner that outputs a CSV and a chart of the false-hit and true-hit rates per threshold.
- Extend the Stage 4 property test with random cache states.
- ADR-0010.

**Failure tests you write**
- Tenant A's cached entry is **never** served to tenant B (exact and semantic).
- A cache entry produced by a provider that the current policy forbids → not served; the request goes to an allowed provider.
- `temperature: 0.7` → not cached unless the tenant opts in.
- Same message but a different system prompt → semantic miss (scope key).
- Embedder down → the request still succeeds via a provider; the cache is bypassed.
- A cached streaming response replays as valid SSE ending in `[DONE]`.
- The extended property test: still 0 violations.

**Metrics:** the false-hit/true-hit curve, the **chosen threshold with its justification**, the dataset size and where it came from, and the cache hit rate on a synthetic Zipf-distributed workload.

**Done when:** the eval is reproducible with one command, and the threshold decision is written up.

**Results (2026-12-09; eval rerun 2026-12-12 after the label check):**
- **Failure tests:** all pass (`internal/cache/cache_test.go`, `internal/api/cache_test.go`): no cross-tenant hit (exact or semantic); a forbidden provider's entry is skipped and the request goes to an allowed provider; `temperature: 0.7` isn't cached without `sampled`; a different system prompt is a semantic miss; with the embedder down requests succeed and the semantic cache resumes after the breaker's cooldown; a cached stream replays as valid SSE ending in `[DONE]`; cache hits aren't charged to the budget. Mutations (serve regardless of policy, drop the tenant from keys, replay without `[DONE]`, never store streams) each fail tests.
- **Property test:** 30,000 scenarios per run under `-race`, two runs, guard on and off: 0 violations. Guard on, per run: ~73,000 lookups, ~2,000 hits (~700 semantic), ~8,400 scenarios with an entry skipped by policy, ~2,300 embedder calls blocked after a reload. Three mutations each fail it.
- **Dataset:** 320 pairs written for this project (300 English: 120 paraphrases, 180 hard negatives in nine categories; 20 Japanese), `eval/semantic-cache/pairs.jsonl`. Every label was checked on 2026-12-12, but by Claude, the author of the pairs, so not independently (the plan asked for your review; you delegated it): nine pairs rewritten, no label changed.
- **Curve and threshold:** `eval/semantic-cache/results/` (chart, CSVs, summary). No threshold meets the target (≤1% false hits with at least one true hit) for any of six embedder settings; best AUC 0.773 (mxbai-embed-large). Direction swaps score up to 0.997. **Decision: semantic cache off by default (decision 41).** Reproducible: two runs, identical output.
- **Zipf workload** (10,000 requests, 448 questions, s = 1.1): exact cache 94.6% hit rate; exact + semantic at mxbai 0.870: 96.0%, with 8.7% of hits answering a different question.
- **Lookup cost** (`BenchmarkSemanticNearest`, 768 dims, 100,000 other rows): p50 0.5 / 2.3 / 20.7 / 120 ms at 100 / 1,000 / 10,000 / 50,000 rows per scope; an embedding is 9.5 ms p50 (ADR-0010).
- **End to end:** on the real gateway, a repeated temperature-0 request for `acme-jp` came back with `X-Tollgate-Cache: exact` and `X-Tollgate-Attempts: 0`; the mock saw one request.

---

## Stage 7: Metering and observability
**Concepts:** histogram buckets and why to avoid averages; label cardinality; async batching and backpressure (drop rather than block); `COPY`; a dashboard that answers questions instead of just showing graphs.

**Build**
- The full metric set (DESIGN §6.8), cost calculation in micro-USD, and the async request-log writer.
- Grafana dashboard JSON (requests, error rate, p50/p99 latency and TTFT, cost per tenant, cache hit rate, breaker states, policy denials, egress-blocked counter = 0) and Prometheus config, provisioned in compose.
- ADR-0011.

**Failure tests you write**
- Postgres down → requests still succeed; `requestlog_dropped_total` increases; no goroutine leak.
- Buffer full → `Enqueue` doesn't block (assert it returns quickly under a stalled writer).
- Cost calculation: known token counts × price → exact micro-USD (table-driven, including rounding).
- A partial stream (failed after commit) logs `partial=true` with estimated tokens, labelled as an estimate.

**Metric:** overhead of metering and logging (benchmark or k6 comparison, on versus off).

**Done when:** `docker compose up` brings up a working dashboard with live data from a k6 run.

**Results:** _(to fill)_

---

## Stage 8: Load tests, profiling, README, blog
**Concepts:** **coordinated omission** (why a constant-arrival-rate executor and not a fixed set of virtual users); measuring overhead fairly (same machine, same mock, same payload); reading pprof CPU and allocation profiles; optimizing only what the profile shows.

**Build**
- `loadtest/` k6 scripts:
  1. **Overhead:** mock directly versus gateway → mock, at a fixed arrival rate, with mock latency at 0 ms and at 200 ms → p50/p99 difference.
  2. **Max RPS:** ramp the arrival rate until errors exceed 1% or p99 exceeds the SLO.
  3. **Failover recovery** (re-run of Stage 3 with the full stack).
  4. **Cache hit rate** with a Zipf workload.
- A pprof session under load → find the top bottleneck → fix it → **before/after numbers** (the profile decides the fix, not a guess).
- README: Mermaid diagram, one-command quick start, design decisions linking the ADRs, a results table (hardware noted, every number linked to the script that produced it), and known limitations.
- Blog draft (`docs/blog/`): the hardest problem. Candidates are the mid-stream commit point or proving no policy leaks; we pick whichever produced the better story.

**Done when:** every number in the README can be re-produced with a documented command.

**Results:** _(to fill)_

---

## Cut list (in order) if behind schedule
1. Task-based routing (keep cheapest and fastest).
2. `record` mode.
3. Gemini adapter polish beyond basic chat and streaming.
4. Grafana polish (keep the core panels).
5. Semantic cache **implementation**, keeping the eval and the exact cache. This is a last resort, because the eval is a strong talking point.

The hard parts (§6.1–6.3 of DESIGN.md) and the load tests are **not** on the cut list.
