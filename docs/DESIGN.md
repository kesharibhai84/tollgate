# Design: Tollgate, an LLM gateway

> Status: **Reviewed 2026-12-05**; decisions in §10 are settled. Nothing here is implemented yet. Every number in this
> document is a *target* or an *example config value*, not a measurement.
> Measured results go in `PLAN.md` and the README only after we have run them.

---

## 1. Goals and non-goals

### Goals
1. Apps call **one OpenAI-compatible endpoint** (`POST /v1/chat/completions`, streaming and non-streaming) instead of calling providers directly.
2. The gateway decides **where a request is allowed to go** (data-residency policy), **where it should go** (routing), and **what happens when that fails** (failover). It also records **what it cost** (metering).
3. Correctness properties that can be shown with tests and measurements:
   - **P1, policy never leaks:** no request is ever sent to a provider (or embedding model) that the tenant's policy forbids. That includes retries, failover, cache paths and policy reloads.
   - **P2, fail closed:** if the policy cannot be loaded or evaluated, the request is refused.
   - **P3, limits hold under horizontal scale:** with N gateway instances, accepted requests never exceed the tenant's rate limit, and spend never exceeds the budget (within a documented bound).
   - **P4, well-defined streaming failure:** a client always either gets a complete stream ending in `[DONE]`, or a clean error. It never gets a stream that silently stops or one that mixes two providers' output.

### Non-goals (for v1, written down so scope doesn't creep)
- Tool/function calling, vision inputs, `n > 1`, the legacy completions API, the embeddings API as a public endpoint.
- A UI for tenant management. A CLI (`gwctl`) and YAML files are enough.
- Verifying where a third-party provider *actually* processes data. The gateway enforces **declared** provider regions; see §6.4.
- Hedged requests and learned (ML) routing. Listed as future work.

---

## 2. Naming

"Sentinel" clashes with **Redis Sentinel**, a component of the very stack this project runs on. That makes searching for it and talking about it in an interview harder. Alternatives considered:

| Name | Why |
|---|---|
| **Tollgate** | Covers both halves: gatekeeping (policy) and tolls (metering and budgets). Short, easy to search. |
| **Bulwark** | Fits the defensive, fail-closed stance. |
| **Geofence** | Says the differentiator (residency) directly, but it is already a common word. |
| **Waypost** | Routing-flavoured, neutral. |

**Decided: Tollgate.**

---

## 3. Architecture

```mermaid
flowchart LR
    App[Client app<br/>OpenAI SDK] -->|HTTPS, Bearer key| LB[nginx LB]
    LB --> G1[gateway #1]
    LB --> G2[gateway #2]
    LB --> G3[gateway #3]

    subgraph Gateway instance
      direction TB
      H[HTTP layer<br/>OpenAI types, SSE] --> A[Auth<br/>hashed keys]
      A --> RL[Rate limiter]
      RL --> P[Policy engine<br/>→ Decision]
      P --> C[Cache<br/>exact → semantic]
      C --> B[Budget<br/>reserve]
      B --> R[Router<br/>ordered candidates]
      R --> F[Failover executor<br/>retry · backoff · breaker]
      F --> EG[Egress guard]
      EG --> AD[Provider adapters]
      M[Metering<br/>Prometheus + async log]
    end

    G1 & G2 & G3 <--> Redis[(Redis<br/>limits · budgets · exact cache)]
    G1 & G2 & G3 --> PG[(Postgres + pgvector<br/>keys · request log · semantic cache)]
    AD --> Ollama[Ollama<br/>local]
    AD --> Gemini[Gemini API<br/>free tier]
    AD --> Mock[mockllm × N<br/>declared regions]
    Prom[Prometheus] -->|scrape /metrics| G1 & G2 & G3
    Graf[Grafana] --> Prom
    YAML[[tenants/*.yaml<br/>policy · limits]] -.->|load / reload| P
```

### 3.1 Component boundaries

Each component is a Go package with a narrow interface, so it can be unit-tested without the others.

| Package | Responsibility | Depends on |
|---|---|---|
| `internal/api` | HTTP handlers, OpenAI request/response types, SSE writer, error mapping | everything below (wiring only) |
| `internal/auth` | API key parsing, hash lookup, tenant resolution, small in-memory TTL cache | `store` |
| `internal/policy` | Loads and validates YAML, owns the atomic policy snapshot, evaluates to a `Decision`, and the egress guard (decision 22) | `provider` (interface only) |
| `internal/router` | **Pure function:** `(Decision, health, stats, request) → []Candidate` | none |
| `internal/resilience` | Circuit breaker, retry/backoff, retry budget | none |
| `internal/exec` | Failover executor: walks candidates, applies retries, owns the streaming commit point | `resilience`, `provider` |
| `internal/provider` | `Provider` interface, typed errors; subpackages `openaicompat` (mock and any OpenAI-style API), `ollama`, `gemini` | none |
| `internal/limits` | Rate limiter and budget, Redis Lua scripts, local fallback | Redis |
| `internal/cache` | Exact cache (Redis), semantic cache (pgvector), cache-entry policy check | Redis, Postgres, embedder (a `Provider`) |
| `internal/metering` | Prometheus metrics, cost calculation, async batched request-log writer | Postgres |
| `internal/store` | Postgres access, embedded SQL migrations | pgx |
| `cmd/gateway`, `cmd/mockllm`, `cmd/gwctl` | Binaries | |

**Design rule:** `router`, `policy` evaluation and `resilience` contain no IO. They are pure or state-machine code, which makes them easy to unit-test and to property-test. All IO is at the edges.

---

## 4. Request lifecycle

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant G as Gateway
    participant Rd as Redis
    participant P as Provider
    C->>G: POST /v1/chat/completions (Bearer sk-gw-…)
    G->>G: auth: sha256(key) → tenant (TTL cache, else Postgres)
    G->>Rd: rate limit (Lua token bucket)
    G->>G: policy.Evaluate(tenant, snapshot) → Decision (pinned)
    G->>Rd: exact cache lookup (tenant-scoped)
    alt cache hit AND producing provider ∈ Decision
        G-->>C: cached response (replayed as SSE if stream=true)
    else miss
        G->>Rd: budget reserve(estimated max cost)
        G->>G: router → ordered candidates ⊆ Decision ∩ healthy
        loop candidates, until first token committed
            G->>G: egress guard re-checks provider
            G->>P: request (per-attempt timeout)
            P-->>G: first chunk / error
        end
        G-->>C: headers + chunks (flush per chunk) … [DONE]
        G->>Rd: budget reconcile(actual cost)
    end
    G->>G: metrics + enqueue request log (async)
```

**Order and why:**
1. **Auth first.** Nothing else runs for unauthenticated traffic.
2. **Rate limit before anything expensive.** Cache hits count toward the rate limit, because the limit protects the gateway, but they don't count toward the budget.
3. **Policy before cache.** The cache must know the Decision so it never serves an entry the policy now forbids (§6.3).
4. **Budget reserve after a cache miss.** Only requests that will reach a provider cost money.
5. **Router, then the executor.** The router produces an *ordered list*, and that list is also the failover order.

---

## 5. Core interfaces (sketch, not final code)

```go
type Provider interface {
    ID() ProviderID                 // e.g. "mock-jp", "ollama", "gemini"
    Region() Region                 // declared, from config
    Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
    ChatStream(ctx context.Context, req *ChatRequest) (Stream, error)
}

type Stream interface {
    Recv() (*Chunk, error)          // io.EOF on a clean end
    Close() error
}

// Every adapter maps its native failures into one taxonomy, so retry/failover
// logic never needs to know which provider it is talking to.
type ErrorKind int // Transient, Timeout, RateLimited(retryAfter), Client(4xx), Fatal
```

**Why a pull-style `Recv()` and not a channel:** the caller controls the pace (natural backpressure). Cancellation is just `ctx` plus `Close()`. And there is no goroutine that can leak when the consumer stops reading. This is the same shape gRPC streams use. A Go 1.23 `iter.Seq2` is an alternative; ADR-0002 will compare them.

### 5.1 Error taxonomy and the status the client sees

Adapters translate every provider failure into one `Kind`. The HTTP status below applies when failover has run out of candidates (in Stage 1 there is only one candidate).

| Kind | Typical upstream cause | Retryable | Client gets |
|---|---|---|---|
| `Transient` | 5xx, connection refused/reset, invalid JSON | yes | `502` |
| `Timeout` | our deadline expired | yes | `504` |
| `RateLimited` | 429 (+ `Retry-After`) | after the wait | **`503` + `Retry-After`** (decision 8) |
| `Client` | 400: a request *we* built badly | no | `502` (the caller did nothing wrong) |
| `Fatal` | 401/403: bad provider credentials | no | `502` + operator alert |
| (client went away) | `context.Canceled` | n/a | nothing written; not logged as an error |

Upstream error bodies are never forwarded: the client gets a sanitized message plus the `X-Request-Id` that ties it to our logs.

**Request validation:** the gateway accepts an explicit allow-list of request fields (`model`, `messages`, `temperature`, `top_p`, `max_tokens`, `max_completion_tokens`, `stop`, `stream`, `stream_options`, `user`, and `n` only when it is 1). Any other field gets `400` naming the parameter (decision 7).

---

## 6. The hard parts

### 6.1 Mid-stream failover semantics

**The commit point** is the moment the gateway writes the HTTP status and first body byte to the client. After that, the response is a `200` and can't be taken back.

```mermaid
stateDiagram-v2
    [*] --> Trying: candidates from router
    Trying --> Trying: attempt failed before first content token\n(retry / next candidate)
    Trying --> Exhausted: no candidates left / deadline
    Exhausted --> [*]: HTTP 502/503/504 + JSON error\n(proper status, nothing streamed yet)
    Trying --> Committed: first content token received\n→ write headers, flush role+token
    Committed --> Committed: relay chunk, flush
    Committed --> Done: finish_reason / upstream EOF
    Done --> [*]: data: [DONE]
    Committed --> Failed: upstream error / idle timeout
    Failed --> [*]: data: {"error":{…}}  (NO [DONE])
```

Rules:
1. **The gateway delays the commit until the first content token.** OpenAI-style streams start with a role-only chunk (`delta: {role: "assistant"}`). The gateway *holds* that chunk and sends it together with the first real token. A provider that accepts the connection and then dies before producing any content can therefore still be failed over transparently, and the client gets a proper HTTP status code if every candidate fails.
2. **Before commit:** retry or fail over freely. Nothing has been shown to the user.
3. **After commit: never fail over.** The gateway sends one SSE error event, `data: {"error":{"type":"upstream_error","code":"provider_stream_interrupted",...}}`, and closes **without** `[DONE]`. The official OpenAI SDKs raise an exception when a stream chunk contains an `error` key, so clients see a real error, not a truncated success. *(Verified in Stage 2: the official Python SDK 3.65.0 and Node SDK 6.49.0 both raise `APIError`; see ADR-0003.)*
4. **Rejected alternative: "resume on another provider"** (send the partial output to provider B and ask it to continue). Different models give inconsistent continuations, the output can contain duplicated or contradictory text, and one response would mix two providers, which makes the residency audit ambiguous. ADR-0003 records this.
5. **Timeouts that matter for streams:** an overall request deadline (`ctx`), a **per-attempt time-to-first-token** timeout (this is what triggers pre-commit failover), and an **inter-chunk idle timeout** (this catches a provider that hangs mid-stream). The server's global `WriteTimeout` would kill long streams, so the gateway sets per-write deadlines with `http.ResponseController` instead.
   *As built (Stage 3):* `resilience.attempt_timeout` (default 10 s) cancels one attempt with a cause that wraps `DeadlineExceeded`, so the adapter reports a `Timeout` and the executor fails over. For a stream the timer runs until the executor has the first content token, then stops: a committed stream is bounded only by the idle timeout (decision 12). Streams pass `RequestTimeout` to the executor as a *commit deadline* (`exec.WithCommitDeadline`), not a context deadline, so a retry that wouldn't fit before it is skipped without cutting a stream that has already committed.
6. **Client disconnect:** request `ctx` cancellation propagates to the upstream call so the gateway stops paying for tokens nobody will read. Partial usage is still metered.
7. **Wasted attempts are metered.** A failed pre-commit attempt may still have consumed upstream tokens. Its cost is logged as `attempt_cost` so the cost of failover is visible.

### 6.2 Rate limits and budgets across 3 instances

**Why in-process limits fail:** with 3 instances behind round-robin, each instance's local limiter allows `L`, so the tenant actually gets about `3L`. The state must be shared, and every check-and-update must be **atomic**, or two instances can both read "1 token left" and both accept.

**Rate limit: token bucket in one Lua script per request.**
- Key `rl:{tenant}` → hash `{tokens, ts}`. The script refills by elapsed time, checks, decrements and sets a TTL, all atomically, because Redis runs a Lua script without interleaving other commands.
- **The script uses Redis `TIME`, not the gateway's clock.** With 3 instances, the clocks differ by milliseconds. Using one clock source removes skew as a source of over-admission.
- `{tenant}` braces are a Redis Cluster hash tag, so multi-key scripts stay valid if we ever shard.
- Alternatives considered (ADR-0006): fixed window (allows 2× bursts at window edges), sliding log (O(requests) memory), sliding-window counter (approximate), GCRA (single value, equivalent to a token bucket but harder to explain). The token bucket wins on burst control and explainability.

**Budget: reserve, then reconcile.** Cost isn't known until the response finishes, so "check spend < budget, then call" lets N concurrent requests all pass the check and overshoot.
1. Before the call: estimate the **maximum** cost as `prompt_tokens_estimate × in_price + max_tokens × out_price`. A Lua script atomically checks `spent + reserved + estimate ≤ budget` and, if so, adds a reservation.
2. After the call: replace the reservation with the actual cost (refund the difference).
3. **Instance crash:** reservations live in a ZSET scored by expiry. The script drops expired reservations before checking, so a crashed instance can't lock budget forever.
4. Result: spend can't exceed the budget except when a provider ignores `max_tokens`, when the price table is below what the provider charges, or when a request outlives its reservation (decision 30). The token estimate is an upper bound (decision 25), so it can't undercount. Concurrency alone causes no overshoot (measured in Stage 5, ADR-0008).
5. If `max_tokens` is absent, a per-tenant default cap is applied (and sent upstream) so the reservation is bounded.
6. Money is stored as **integer micro-USD** everywhere (no floats).

**When Redis is down (ADR-0007)**, behaviour differs by purpose:

| Concern | Behaviour when Redis is unreachable | Why |
|---|---|---|
| Rate limit | **Fail soft:** fall back to an in-process token bucket at `L / expected_instances` | The limit protects availability. Refusing all traffic because the limiter's store is down turns a Redis outage into a full outage. |
| Budget | **Fail closed**: budgeted requests get `503`; no local overdraft in v1. | This is money. Unbounded spend during an outage is worse than refusing. |
| Exact cache | Bypass (treat as a miss) | The cache is an optimization. |
| **Policy** | **Unaffected**: policy never depends on Redis | Security decisions must not depend on an availability component. |

A tiny breaker around the Redis client (short timeout, e.g. 50 ms) keeps a dead Redis from adding latency to every request. A `redis_fallback_active` gauge makes the degraded mode visible.

**As built (Stage 5, ADRs 0006, 0007, 0008, 0012):** limits and budgets are set per tenant in the policy file (decision 23). The token bucket is one Lua script timed by Redis `TIME`; budgets reserve at the highest allowed price (decision 24) with a byte-based input bound (decision 25), and reconcile at the serving provider's price. One breaker (50 ms per call, cooldown 1 s) covers all Redis calls. Measured: overshoot 0 under three instances (20 of 20 runs; a check-then-set limiter overshoots by 23–25 in the same test); about 180 µs p50 per request for the limiter, about 355 µs for reserve plus reconcile; while Redis was down for 15 s, the limited tenant stayed at its rate, budgeted requests got `503`, and other tenants were unaffected. One thing the design didn't predict: each switch to or from the fallback admits one extra burst (ADR-0007).

### 6.3 Proving policy never leaks

**Defense in depth, three layers:**
1. **Decision object.** `policy.Evaluate` returns an immutable `Decision{tenant, policyVersion, allowed set, mode}`. The router only *filters* candidates down to that set.
2. **Pinned snapshot plus live intersection.** The policy is held in an `atomic.Pointer`. A request pins the snapshot it started with. The **egress guard** checks every outbound call against **both** the pinned Decision **and** the current snapshot, so a provider must be allowed by both. *Effect:* tightening a policy takes effect immediately, even for in-flight retries. Loosening only applies to new requests. That is the safe direction in both cases.
3. **Egress guard** wraps every `Provider`, **including the embedding model used by the semantic cache.** Computing an embedding sends the prompt to a model, so it is a data flow too. If no Decision is found in the context, the call is refused, because a missing Decision is a bug and the fail-closed answer is to refuse. A blocked call increments `policy_egress_blocked_total`. That counter should always be 0, so any non-zero value is an alarm.

**Cache paths:** every cache entry records the provider and region that produced it. On a hit, the entry is served only if that provider is in the *current* Decision. Caches are always **tenant-scoped** (no cross-tenant sharing).

**The proof (Stage 4, extended in Stage 6):** a property-based test generates thousands of random scenarios: random tenant policies, random provider failure scripts (errors, timeouts, mid-stream drops, 429s), random cache contents, and **concurrent random policy reloads**. A recording wrapper logs every egress call with the policy versions in force. **Invariant:** every recorded call is to a provider allowed by the request's pinned Decision and by the policy current at the moment of the call. Runs with `-race`.

**As built (Stage 4, ADR-0005):** the invariant is checked with a recorder on each side of the guard. A call must be allowed by the pinned Decision and by a snapshot that was live at some moment between the two recorders, which is when the guard looked: a reload can land between the guard's check and the call itself, and nothing short of a lock held across the network call closes that window. The guard-off run checks the pinned half only, since the live half is the guard's job. Results: 30,000 scenarios per run under `-race`, 0 violations; both mutation checks fail as expected (PLAN.md, Stage 4).

**Making sure the test has teeth:**
- Run the property test **with the egress guard disabled** as well, so the router, failover and cache are shown correct on their own and the guard isn't hiding their bugs.
- **Mutation check:** inject a deliberately broken router that returns a forbidden provider. With the guard enabled, the call is blocked. With it disabled, the property test must **fail**. If it doesn't, the test is worthless.

### 6.4 Policy engine: fail closed

Example `config/tenants/acme-jp.yaml`:
```yaml
tenant: acme-jp
mode: enforce            # enforce | record (log would-deny, don't block)
residency:
  allowed_regions: [jp, local]
  deny_providers: [gemini]          # deny always wins over allow
limits:
  requests_per_minute: 600
  burst: 50
budget:
  monthly_usd: 20.00
  default_max_tokens: 1024
cache:
  exact: true
  semantic: false
```

Fail-closed rules:
- **Default deny:** a missing or empty `allowed_regions` means *nothing* is allowed, not everything.
- **Strict parsing:** unknown fields are a validation error. A typo like `alowed_regions` must not silently turn into "no restriction".
- **At startup:** no valid policy means the instance refuses all model requests and reports `/readyz` as not ready.
- **Tenant with an API key but no policy file:** refuse.
- **Evaluation error or panic:** recover, then refuse.
- **Invalid file on reload:** *(decided, see §10)*. Keep the **last known good** snapshot (it was validated), set `policy_reload_failed=1`, and log loudly. No request ever runs without a validated policy, so this is still fail-closed for requests.
- **`record` mode** (shadow mode) evaluates fully and logs would-be denials without blocking, which supports rolling a new policy out safely. If the policy can't be loaded at all, the mode is unknown, so the request is denied.
- **Reload** works by polling the file's mtime and hash every few seconds, plus `SIGHUP`. That uses only the standard library (no fsnotify dependency).

**About regions, honestly:** the Gemini free tier (AI Studio API) doesn't let you choose a processing region, so it is declared as `global`. Regional choice would need Vertex AI, which requires billing and is excluded. Region rules are therefore demonstrated with **several mock-provider instances that declare different regions** (`mock-jp`, `mock-eu`, `mock-us`). The README will state that the gateway enforces routing based on *declared* regions. Note also that free-tier Gemini prompts may be used by Google to improve its products, so the README will warn against sending real data.

### 6.5 Router

The router produces an ordered list of candidates, always filtered to `Decision.allowed ∩ healthy`, where healthy means the breaker isn't open:
- **cheapest:** sort by estimated cost from the configured price table.
- **fastest:** sort by an EWMA of time-to-first-token measured on this instance. Providers with no data yet get an optimistic score so they get tried.
- **task-based:** the client sends a model alias (`"model": "auto:code"`) or an `X-Gateway-Task` header. Config maps each task to an ordered candidate list. The rules are explicit, with no ML classifier, so they are predictable and testable.

A client can also request a concrete model (`"model": "gemini-2.0-flash"`). The policy still applies, and if that model is forbidden the client gets a `403` with a clear error.

### 6.6 Failover executor and circuit breaker

- **Retries:** same candidate, exponential backoff with **full jitter**, only for `Transient` and `Timeout` errors, only **before the commit point**, and only within the remaining deadline. `Client` (4xx) errors are never retried. A `RateLimited` error honours `Retry-After` and fails over immediately if the wait exceeds the remaining budget.
- **Retry budget:** retries are capped at about 10% of the request rate, per instance. This prevents a **retry storm** that would multiply load on a provider that is already struggling.
- **Circuit breaker, per provider, per instance:** closed → open when the error rate exceeds a threshold over a rolling window, with a minimum request count. Open → half-open after a cooldown, which lets a limited number of probes through. Half-open → closed when the probes succeed. 4xx responses don't count as failures. Timeouts, 5xx and connection errors do.
- **As built (Stage 3):** the error rate is counted over a bucketed window (10 s in 10 buckets by default, decision 14). `RateLimited` and `Fatal` errors also count as failures; calls the client cancelled are ignored. A result from before a state change is ignored (generation tickets). Retry-After waits longer than the time left skip straight to the next candidate. Chaos results are in PLAN.md, Stage 3.
- **Why per instance and not shared in Redis (ADR-0009):** no Redis call on the hot path, and no dependency on Redis for availability decisions. The cost is that each instance learns independently, so up to 3× the probe traffic. That's acceptable.

### 6.7 Caching

**Exact cache (Redis).** The key is `sha256(tenant || canonical JSON of {model, messages, temperature, top_p, max_tokens, stop, …})`. Caching happens only when `temperature == 0` or the tenant opts in, because caching a sampled response changes semantics. A cached response to a streaming request is replayed as a synthesized SSE stream. The TTL is configurable.

**Semantic cache (pgvector):**
- **Scope is deliberately narrow:** match only when the system prompt, model and parameters are *exactly* equal (hashed into a scope key). Embed only the final user message, and only for single-turn conversations by default. Similarity between multi-turn conversations is poorly defined, and a false hit there is very hard to notice.
- **Embedder:** Ollama `nomic-embed-text`, local and free, **going through the egress guard** like any other provider.
- **Store: pgvector in the Postgres we already run**, rather than adding a vector database. The embedding call (tens of ms on CPU) dominates lookup cost, so pgvector's few milliseconds are noise. It is shared across instances and adds no new component. Alternative: Redis 8 vector sets (ADR-0010).
- **Embedder down:** skip the semantic cache and continue. A cache must never be the reason a request fails.

**As built (Stage 6, ADR-0010, decisions 31–41):** both caches are opt-in per tenant in the policy file. An entry is served only if `policy.Store.Verdict` allows its provider under the pinned Decision and the live snapshot, the same rule as the egress guard. Exact search in pgvector costs 2.3 ms p50 at 1,000 rows per scope and 21 ms at 10,000, against about 10 ms per embedding. **The threshold eval found no safe threshold** for any of six local embedder settings (best AUC 0.78): questions that differ only in direction ("kilometers to miles" / "miles to kilometers") score up to 0.997, above most real paraphrases. So the semantic cache ships off (decision 41); the exact cache is on for the example tenant.

**Threshold eval (Stage 6).** A hand-reviewed set of labelled prompt pairs:
- *Should hit (paraphrases):* "What's the capital of France?" / "Which city is France's capital?"
- *Must not hit (hard negatives):* different entity ("…France" / "…Germany"), negation ("…safe to…" / "…not safe to…"), different numbers ("convert 5 km" / "convert 50 km"), different platform ("install on Mac" / "…on Windows").

For thresholds from 0.80 to 0.98, the eval measures the **false-hit rate** (a must-not-hit pair served from cache) and the **true-hit rate**. The chosen threshold is the one that maximizes the hit rate subject to **false-hit rate ≤ target** (proposed 1%). The curve and the dataset size are published. If the honest result is that the semantic cache isn't safe for this data at a useful hit rate, that is a valid finding and goes in the README.

### 6.8 Metering and observability

- **Prometheus:** `gateway_requests_total{tenant,provider,model,status,cache}`, `gateway_request_duration_seconds` (histogram), `gateway_ttft_seconds`, `gateway_tokens_total{direction}`, `gateway_cost_usd_micros_total`, `gateway_attempts_total{outcome}`, `breaker_state{provider}`, `policy_denials_total{reason}`, `policy_egress_blocked_total`, `ratelimit_rejections_total`, `redis_fallback_active`, `requestlog_dropped_total`. The `tenant` label is acceptable for a small number of tenants, and the cardinality risk is documented.
- **Request log in Postgres:** an async, batched writer (buffered channel, then a `COPY` batch every N rows or T ms). **If the buffer is full, the row is dropped and counted; the request is not blocked** (ADR-0011). This trades audit completeness for latency. Budgets are *not* derived from this log, so a dropped row never affects enforcement.
- **Audit:** each logged row includes `policy_version`, the allowed set, the provider and region chosen, and the attempt history. That gives an after-the-fact record of where each request went.
- **Cost:** a per-model price table in config. Ollama has a real cost of 0. Gemini's free tier also costs 0, so it is metered at **notional list price** with a clear label, which keeps cheapest-routing and budgets meaningful.

---

## 7. Data model

**Postgres**
```sql
tenants      (id text PK, name text, status text, created_at timestamptz)
api_keys     (id uuid PK, tenant_id text FK, prefix text, key_hash bytea UNIQUE,
              name text, created_at, revoked_at NULL, last_used_at NULL)
request_log  (id uuid PK, ts timestamptz, tenant_id, key_id, request_id,
              model_requested, provider, model, region, strategy, attempts int,
              cache text,            -- none | exact | semantic
              status int, error_kind text, stream bool, committed bool, partial bool,
              ttft_ms int, latency_ms int, prompt_tokens int, completion_tokens int,
              cost_micros bigint, attempt_cost_micros bigint, policy_version text)
              -- index (tenant_id, ts)
semantic_cache (id bigserial, tenant_id, scope_hash bytea, embedding vector(768),
                response jsonb, provider, region, created_at, expires_at)
                -- HNSW index on embedding; filter by (tenant_id, scope_hash)
```

**As built (Stage 4):** `tenants` is just `(id, created_at)` and `api_keys` has no `last_used_at`: a status column nobody enforces would be a silent "no restriction" (decision 17's logic), and a write per request isn't worth it yet. `prefix` is unique, so `gwctl key revoke -prefix` is unambiguous. Migrations are embedded SQL applied at startup under a Postgres advisory lock, so several instances can start at once.

**API keys:** the format is `sk-gw-<8-char prefix>_<32 random bytes, base62>`. The stored value is **SHA-256** of the key, **not bcrypt**. bcrypt and argon2 exist to slow down brute-forcing of *low-entropy passwords*. A 256-bit random key can't be brute-forced, and a deliberately slow hash on every request would hurt latency. Lookup is by hash, so there is no comparison to make constant-time. The prefix lets a human identify and revoke a key without the secret.

**Tenant configuration lives in YAML; keys live in Postgres.** Policy and limits are config that should be **code-reviewed in pull requests**, and a residency change deserves a diff and an approver. Secrets don't belong in git, so keys are issued by `gwctl` into Postgres.

**Redis keys**
```
rl:{tenant}                    hash  {tokens, ts}                 TTL
budget:{tenant}:{yyyymm}       hash  {spent_micros}
budget:{tenant}:{yyyymm}:res   zset  member=request_id score=expiry  (+ amounts hash)
cache:x:{tenant}:{sha256}      string (response + provider + region)  TTL
```
Redis runs with AOF `everysec` so budgets survive a restart. Reconciling budgets from the Postgres log is future work.

---

## 8. Failure modes

| Failure | Detected by | Behaviour | Client sees |
|---|---|---|---|
| Provider 5xx or connection refused before first token | adapter error kind | retry with backoff, then next candidate | nothing until success; 502 if every candidate fails |
| Provider slow to first token | per-attempt TTFT timeout | treated as a timeout → failover | same |
| Provider 429 | adapter | honour `Retry-After` or fail over; counts toward the breaker | same |
| Provider dies mid-stream (after commit) | `Recv` error | **no failover**; error event, no `[DONE]` | partial content, then an `error` event |
| Provider hangs mid-stream | inter-chunk idle timeout | same as above | same |
| Malformed upstream chunk | adapter parse error | before commit: failover; after: error event | |
| Client disconnects | request ctx done | cancel upstream, meter partial usage, reconcile budget | n/a |
| All providers' breakers open | router finds no healthy candidate | fast fail, no upstream calls | 503 + `Retry-After` |
| Policy file invalid at startup | loader | refuse all requests, not ready | 503 `policy_unavailable` |
| Policy invalid on reload | loader | keep last known good, alert (pending decision) | unaffected |
| Tenant has no policy | evaluator | deny | 403 |
| Redis down | client error or breaker | rate limit → local fallback; budget → deny (default); cache → bypass | mostly unaffected / 503 for budgeted tenants |
| Postgres down | pgx errors | auth: cached keys keep working, uncached keys → 503 (fail closed); request log rows dropped and counted; semantic cache bypassed | mostly unaffected |
| Embedder (Ollama) down | error | skip semantic cache | unaffected (just slower) |
| Gateway instance crashes mid-request | n/a | client connection drops; budget reservation expires through its TTL | connection error (client retries) |

---

## 9. Dependencies (each one justified)

| Dependency | Why not the stdlib |
|---|---|
| `net/http` (stdlib) **instead of chi** | Since Go 1.22, `ServeMux` supports method and path-pattern routing, so chi adds little. Middleware is plain `func(http.Handler) http.Handler`. |
| `log/slog` (stdlib) | Structured logging without a dependency. |
| `github.com/redis/go-redis/v9` | A Redis protocol client isn't in the stdlib. |
| `github.com/jackc/pgx/v5` | The de-facto Postgres driver; supports `COPY` for batched log writes. |
| `github.com/prometheus/client_golang` | Standard exposition format and histograms. |
| `go.yaml.in/yaml/v3` | No YAML in the stdlib. This is the maintained fork (gopkg.in/yaml.v3 is archived). Strict mode via `KnownFields(true)`. |
| `go.uber.org/goleak` *(test only)* | Fails a test run if goroutines are left behind (for example after a broken stream), and names the leaked goroutine's stack. Counting `runtime.NumGoroutine()` is flaky and anonymous. *(Decision 10.)* |
| `pgregory.net/rapid` *(test only)* | Property testing with **shrinking**: a failing random scenario is reduced to a minimal reproduction. Native `go test -fuzz` supports only primitive inputs and doesn't shrink structured scenarios well. *(Decided: adopted, see §10.)* |

Migrations are SQL files embedded with `embed` and applied in order by about 40 lines of our own code (no migration framework).

**Infrastructure (all free and local):** Docker Compose running Redis 7/8, Postgres 16 with pgvector, Prometheus, Grafana, nginx (load balancer for 3 replicas), Ollama, and k6 for load tests.

### 9.1 Running at $0 (checked 2026-12-06)

| Item | Status | Condition we keep to |
|---|---|---|
| Go, Redis, Postgres, pgvector, Prometheus, Grafana, k6, nginx, Ollama | open source, local | No Grafana Cloud or k6 Cloud accounts. |
| Docker Desktop | free for personal use | Colima is the fallback if that ever changes. |
| GitHub repo + Actions | free for public repos on standard runners | The repo stays public; CI never uses larger runners. |
| Gemini API | free tier, no billing account | **Billing is never enabled.** Free limits are small (third-party reports: about 5 RPM / 20 requests per day on Flash; unconfirmed by Google), so Gemini is **never load-tested**. Its adapter is tested against recorded responses replayed by `httptest`, so CI needs no key. Live calls are a manual smoke test only, with synthetic prompts. |

If the Gemini free tier disappears, a second local OpenAI-compatible server (such as llama.cpp's) takes its place; no design element depends on Gemini specifically.

---

## 10. Decisions (settled 2026-12-05)

| # | Question | Decision | Rejected alternative, and why |
|---|---|---|---|
| 1 | Project name | **Tollgate** | "Sentinel" clashes with Redis Sentinel, which runs in the same stack. |
| 2 | Invalid policy file on reload | **Keep the last known good snapshot**, alert via `policy_reload_failed`, log loudly | *Deny everything until fixed:* turns an operator's typo into a full outage, even though the previous snapshot was already validated. No request ever runs without a validated policy, so requests still fail closed. |
| 3 | Budget when Redis is down | **Fail closed** (`deny`) | *Local overdraft:* N instances × overdraft means unbounded spend during a long outage, and it adds config surface. |
| 4 | Cache hit produced by a provider that is no longer allowed | **Refuse to serve it**; go to an allowed provider | *Serve it:* the prompt doesn't leave on a hit, but the answer was produced under a policy that has since been withdrawn. The conservative reading is easier to defend in an audit. |
| 5 | Property-testing library | **`pgregory.net/rapid`** (test only) | *Stdlib fuzzing only:* no structured generators and poor shrinking for multi-step scenarios. |
| 6 | `record` (shadow) mode | **In scope** | *Cut it:* small to build, and it gives a safe path for rolling out new policies. It is still on the cut list if we fall behind. |
| 7 | Request fields the gateway doesn't support (`tools`, `n > 1`, …) | **Reject with `400`** naming the parameter (2026-12-06) | *Ignore them:* the caller believes it asked for tools and gets a plain answer, so the bug appears far from its cause. |
| 8 | Provider returns 429 and no other candidate is left | **`503` + `Retry-After`** (2026-12-06) | *Pass the 429 through:* the gateway's own limiter uses 429 to mean "you, the tenant, are over your limit". Keeping 429 for that one meaning tells the caller whose limit was hit. |
| 9 | Ollama adapter API | **Native `/api/chat`** (NDJSON) (2026-12-06) | *Ollama's OpenAI-compatible `/v1`:* the Stage 1 adapter would work almost unchanged, but then only Gemini would exercise format translation, and the native API reports Ollama's own token counts. |
| 10 | Goroutine-leak check in tests | **`go.uber.org/goleak`**, test only (2026-12-06) | *Compare `runtime.NumGoroutine()`:* no dependency, but flaky (runtime goroutines come and go) and it doesn't say *which* goroutine leaked. |
| 11 | Default Gemini model | **`gemini-3.5-flash-lite`** (2026-12-06; first chosen: `gemini-2.5-flash-lite`) | *`gemini-2.5-flash-lite`:* the original choice (stable, cheapest). Google now answers `404` "no longer available to new users", though `ListModels` still lists it; its error message recommends 3.5 Flash-Lite, which has a stable (non-preview) name and the same "lite" tier. *Preview models:* can change or disappear without notice. |
| 12 | Which deadline bounds a stream | **`RequestTimeout` covers only the time until commit**; after commit, the **idle timeout** bounds silence, and the client and `max_tokens` bound length (2026-12-06) | *One deadline for the whole stream:* cuts off a long answer that is flowing normally, which is the opposite of what a deadline is for. |
| 13 | When the YAML config file arrives | **Stage 3, minimal and strict** (providers, models → ordered candidates, prices, resilience); Stage 4 adds tenants and policy to the same file (2026-12-06) | *Go wiring until Stage 4:* every multi-provider test setup and the chaos run would need code changes, and the wiring would be thrown away. |
| 14 | What trips the circuit breaker | **Error rate over a rolling time window** (bucketed), with a minimum request count, and an injectable clock (2026-12-06) | *N consecutive failures:* one success in between resets the count, so a provider failing 80% of the time may never trip. |
| 15 | Metrics library, from Stage 3 | **`prometheus/client_golang`** (2026-12-06) | *Stdlib `expvar` first:* no dependency yet, but its JSON isn't Prometheus format, so Stage 6 would redo every metric. |
| 16 | Where tenant policies live | **One YAML file per tenant in a policy directory** (`policy_dir`, e.g. `config/tenants/`), loaded and swapped **all or nothing**: one bad file keeps the whole last known good snapshot (2026-12-06; replaces decision 13's "same file") | *In the main config file:* reloading would then have to cover providers and models too, which aren't hot-reloaded. Per-tenant files also give per-tenant diffs and code owners. |
| 17 | Policy fields accepted in Stage 4 | **Only fields that are enforced:** `tenant`, `mode`, `residency`. `limits`, `budget` and `cache` are rejected as unknown until the stage that enforces them (2026-12-06) | *Accept the full schema now:* a tenant could set `requests_per_minute` and believe it's enforced. An accepted but unenforced field is a silent "no restriction". |
| 18 | How a provider's region is known | **Declared in config:** every provider has a required `region` (2026-12-06) | *Guess from the URL or a lookup:* not knowable for the Gemini free tier (DESIGN §6.4), and a guess is not a basis for a residency guarantee. |
| 19 | Authentication | **Keys in Postgres, no "auth off" mode.** A TTL cache in each instance: valid keys 30 s, unknown or revoked keys 5 s, bounded in size. If Postgres fails, a cached valid key keeps working for up to 5 min; an uncached key gets `503` (2026-12-06) | *A no-auth mode for local runs:* one config line away from an open gateway. *No cache:* a Postgres round trip on every request. **Cost:** revocation takes up to 30 s to apply. |
| 20 | 401 responses | **One identical body for missing, malformed, unknown and revoked keys.** Unknown and revoked keys run the same lookup; a malformed key is refused without a lookup (2026-12-06) | *Distinct messages:* tell an attacker which keys exist or were revoked. *Look up malformed keys too:* the format is public, so refusing it early reveals nothing, and it keeps garbage off Postgres. |
| 21 | A call the egress guard blocks | **Skipped like an open breaker:** not retried, not counted by the breaker, the next allowed candidate is tried. If nothing allowed is left: `403 policy_denied` (2026-12-06) | *Fail the request at once:* a tightening reload would then fail requests that another allowed provider could still serve. |
| 22 | Where the egress guard lives | **`internal/policy`** (`policy.Guard` wraps a `provider.Provider`) (2026-12-06; §3.1 placed it in `provider`) | *In `provider`:* the guard needs the live policy snapshot, and `provider` stays free of dependencies. |
| 23 | Where limits and budgets are set | **In the tenant's policy file** (`limits`, `budget`), reloaded with it. A tenant without them has no limit or no budget: an explicit opt-in (2026-12-08; completes decision 17) | *A default limit for everyone:* a hidden number nobody chose. Residency is default deny because it is security; limits protect availability and money, and are set per tenant on purpose. |
| 24 | Price used for a budget reservation | **The highest price among the candidates the policy allows**, since the provider isn't known yet; reconcile with the price of the provider that served (2026-12-08) | *The first candidate's price:* failover to a pricier provider would then overspend the reservation. |
| 25 | Input-token estimate for a reservation | **UTF-8 bytes of the messages + 8 per message**, an upper bound: a token always covers at least one byte (2026-12-08) | *4 characters per token* (the router's estimate): undercounts Japanese or code by up to 4×, so concurrent requests could overshoot the budget. The over-reservation is refunded at reconcile anyway. |
| 26 | Spend when usage is unknown (no usage reported, client gone mid-stream) | **Charge the full reservation.** For budgeted tenants the gateway asks for usage on streams (`include_usage`) and hides that chunk from clients that didn't ask for it (2026-12-08) | *Charge nothing:* a disconnect would then be free spend. |
| 27 | Answers when over a limit | **Rate limit: `429 rate_limit_exceeded` + `Retry-After`. Budget: `429 insufficient_quota` + `x-should-retry: false`**, OpenAI's own shape, so SDKs don't retry a request that can't succeed this month (2026-12-08) | *`402 Payment Required`:* no SDK maps it, and OpenAI clients already understand `insufficient_quota`. |
| 28 | Which clock picks the budget month | **The gateway's UTC clock** names the month key; reservation expiry uses Redis `TIME` (2026-12-08) | *Compute the month inside Lua from `TIME`:* the script would touch keys it didn't declare, which Redis Cluster forbids. Clock skew of milliseconds at a month boundary moves at most a few requests between months. |
| 29 | Redis health | **One breaker for limiter and budget**, 50 ms per call; `REDIS_URL` is required, but the gateway starts and serves (fallback limiter, budgets `503`) while Redis is down (2026-12-08) | *Refuse to start without Redis:* a Redis outage during a deploy would then become a gateway outage, the opposite of ADR-0007. |
| 30 | Reservation lifetime | **10 minutes by default** (`budget_reservation_ttl`), so a crashed instance frees its reservations; a stream running longer loses its reservation, though its real cost is still recorded at the end (2026-12-08) | *The request timeout:* streams have no deadline after commit (decision 12), so they would routinely outlive their reservation. |
| 31 | Where caching is switched on | **In the tenant's policy file**: `cache: {exact, semantic, sampled}`, all off when absent (2026-12-09; completes decision 17) | *On by default:* a cache changes what a tenant gets back (an earlier answer, not a new one), so it is the tenant's choice, like limits (decision 23). |
| 32 | What may be cached | **Single-choice requests (`n` absent or 1) with `temperature: 0`.** Any other temperature, or none (the provider's default is sampled), only with `sampled: true` (2026-12-09) | *Cache whenever the request repeats:* a client asking at temperature 0.7 expects varied answers; serving one fixed answer silently changes that. |
| 33 | Exact cache key | **SHA-256 of the canonical JSON of the request's generation fields** (model, messages, temperature, top_p, max output tokens, stop, n), under `cache:x:{tenant}:`. `stream`, `stream_options` and `user` are not in the key, so a streamed request can be served from a non-streamed answer and vice versa (2026-12-09) | *Include `user`:* it's an end-user label for abuse tracking, not an input to generation; tenants are the isolation boundary (§6.3). |
| 34 | Serving a cache entry | **Only if the provider and region that produced it are allowed by the pinned Decision and the live policy**, the same rule as the egress guard; otherwise it's a miss and the request goes to an allowed provider (2026-12-09) | *Check only when storing:* a policy tightened after the entry was stored would be bypassed by the cache. |
| 35 | Semantic cache scope | **Single-turn only** (system messages + one user message); the scope key hashes everything but the user message (model, system prompt, parameters). Only the user message is embedded (2026-12-09) | *Embed the whole conversation:* similarity between multi-turn conversations is poorly defined, and a false hit there is very hard to notice. |
| 36 | Semantic lookup | **Exact cosine search inside (tenant, scope)**, using a B-tree index on `(tenant, scope_hash)`; no HNSW index (2026-12-09) | *HNSW:* approximate, and with a `WHERE` filter it scans the index first and filters afterwards, so a small tenant's rows can be missed. Exact search over one scope's rows is fast enough at our sizes (measured in Stage 6, ADR-0010). |
| 37 | Embedder | **Ollama `nomic-embed-text`, region `local`, wrapped in its own egress guard.** The cache checks the tenant's Decision before calling it, so a tenant whose policy doesn't allow `local` gets no semantic cache rather than a blocked call (2026-12-09) | *Call it unguarded:* embedding sends the prompt to a model, so it is a data flow under the policy like any other (§6.3). |
| 38 | Cache failures | **Every cache failure is a miss**: Redis or Postgres down, embedder down or slow (500 ms timeout, own breaker), an unreadable entry. Counted, never returned to the client (2026-12-09) | *Fail the request:* a cache is an optimization and must never be why a request fails. |
| 39 | What a cache hit returns | **The stored answer with a new `id` and `created`**, the stored usage, header `X-Tollgate-Cache: exact|semantic` (`miss` otherwise), and the audit headers of the provider that produced it with `X-Tollgate-Attempts: 0`. A hit isn't charged to the budget (2026-12-09) | *Charge hits:* no provider was paid. |
| 40 | Where the cache path is property-tested | **A property test in `internal/cache`** with the Stage 4 invariant and harness style (random policies, random cache contents, concurrent reloads, guard on and off), next to the executor's (2026-12-09; PLAN said "extend the Stage 4 test") | *One combined test:* the cache sits in front of the executor, so a combined harness would mostly re-test the executor. |
| 41 | Semantic cache default | **Shipped off: no tenant enables it and the example config sets no embedder**, because on the eval no embedder and threshold kept false hits under 1% while serving any paraphrase (2026-12-09; results provisional until the dataset is hand-reviewed) | *Ship at the best-separating threshold:* mxbai-embed-large at 0.870 serves 81% of paraphrases but also 31% of hard negatives; on the Zipf workload it adds 1.4 points of hit rate and 7% of hits answer a different question. *Drop the code:* the scope, guard and failure handling are tested and the eval is reproducible, so a tenant whose questions really are paraphrase-heavy can measure its own data. |

---

## 11. ADRs planned (`docs/adr/`)

0001 stdlib `net/http` over a framework · 0002 Provider interface and pull-based streams · 0003 Mid-stream failover semantics (commit point) · 0004 Fail-closed, default-deny policy *(written, Stage 4)* · 0005 Pinned snapshot + egress guard *(written, Stage 4)* · 0006 Token bucket in Redis Lua with Redis `TIME` *(written, Stage 5)* · 0007 Behaviour when Redis is unavailable *(written, Stage 5)* · 0008 Budget reservations *(written, Stage 5)* · 0009 Per-instance circuit breakers *(written, Stage 3)* · 0010 Semantic-cache scope and pgvector *(written, Stage 6)* · 0011 Async request log (drop rather than block) · 0012 Money as integer micro-USD *(written, Stage 5)* · 0013 SHA-256 (not bcrypt) for API keys *(written, Stage 4)*
