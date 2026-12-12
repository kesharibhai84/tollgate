# ADR-0010: Semantic cache: narrow scope, exact search in pgvector, and a threshold from an eval

- **Status:** accepted (2026-12-09, Stage 6)
- **Code:** `internal/cache/`, `internal/store/semantic.go`, `internal/provider/ollama/embed.go`, `eval/semantic-cache/`; design in DESIGN.md §6.7, decisions 31–40

## Context

An exact cache only helps when a request repeats byte for byte. A
semantic cache also answers a *rephrased* question from a stored answer,
by comparing embeddings. The risk is the reverse: serving a stored answer
to a question that only looks similar ("kilometers to miles" for "miles
to kilometers"). That is a wrong answer delivered with full confidence,
and nobody notices.

## Decision

1. **Opt-in per tenant** (`cache.semantic` in the policy file, decision
   31), and only with an embedder and a threshold in the gateway config.
   The threshold has no default: it comes from the eval, for that embedder.
2. **Narrow scope** (decision 35): single-turn requests only (system
   messages plus one user message). Entries match only within a *scope*:
   the hash of everything but the user message (model, system prompt,
   temperature, top_p, max tokens, stop). Only the user message is
   embedded.
3. **Tenant-scoped**, and an entry is served only if the provider and
   region that produced it are allowed now (decision 34), by the same
   verdict the egress guard uses.
4. **The embedder is an egress** (decision 37): Ollama `nomic-embed-text`,
   region `local`, behind its own egress guard. The cache checks the
   tenant's Decision first, so a tenant whose policy doesn't allow the
   embedder's region gets no semantic cache, not a blocked call.
5. **Store: pgvector in the Postgres we already run, with exact search**
   (decision 36). A lookup filters by `(tenant, scope)` with a B-tree
   index, then orders that scope's rows by cosine distance. No HNSW
   index.
6. **Every failure is a miss** (decision 38): embedder down or slow (500
   ms timeout, own breaker), Postgres down (200 ms), anything unreadable.

## Why exact search, not HNSW

HNSW is approximate, and with a `WHERE tenant = … AND scope = …` filter
pgvector walks the index first and filters afterwards: with many tenants,
a small tenant's few rows may never be visited (pgvector 0.8's iterative
scans reduce this but don't remove it). Exact search inside one scope has
no recall question at all. Its cost grows with the scope's size:

`BenchmarkSemanticNearest` (local Postgres 16 + pgvector 0.8.7 in Docker
Desktop, 768-dimensional vectors, 100,000 other rows in the table, 200
lookups each):

| Rows in the scope | p50 | p99 |
|---|---|---|
| 100 | 0.5 ms | 1.1 ms |
| 1,000 | 2.3 ms | 2.7 ms |
| 10,000 | 20.7 ms | 46.5 ms |
| 50,000 | 120 ms | 225 ms |

An embedding costs about 10 ms (p50 9.5 ms, p99 13.8 ms, 200 calls to
local `nomic-embed-text`). So exact search is cheaper than the embedding
up to a few thousand rows per scope, and past about 10,000 rows per scope
it isn't: that is when an HNSW index (with iterative scans) becomes worth
its recall question. At 50,000 the p99 passes the 200 ms lookup timeout,
and lookups would start missing.

## The threshold, measured

`make eval-cache` (`eval/semantic-cache/`, results in
`eval/semantic-cache/results/`): 320 labelled pairs written for this
project, 300 English (120 paraphrases that should hit, 180 hard negatives
in nine categories: entity, number, negation, platform, direction,
intent, superlative, audience, related) and 20 Japanese. The rule: the
threshold with the most true hits, and at least one, whose false-hit rate
is at most 1%. Six local embedder settings, all through Ollama:

| Embedder | AUC | Meets 1% with any true hit? | Best separation |
|---|---|---|---|
| nomic-embed-text | 0.658 | no | 0.870: 70.0% true, 38.3% false |
| nomic + `search_query:` | 0.643 | no | 0.880: 75.8% true, 46.7% false |
| nomic + `clustering:` | 0.622 | no | 0.915: 84.2% true, 57.8% false |
| nomic + `classification:` | 0.672 | no | 0.920: 76.7% true, 42.8% false |
| mxbai-embed-large | 0.773 | no | 0.870: 80.8% true, 32.2% false |
| bge-m3 | 0.737 | no | 0.895: 66.7% true, 26.7% false |

**No embedder is safe on this data.** The direction category breaks all
of them: "Translate from Japanese to English" against "from English to
Japanese" scores 0.997, higher than almost every true paraphrase. The
Japanese pairs are worse (沸点 / 凝固点, boiling / freezing point, 0.999).
Two runs give identical curves.

On a synthetic Zipf workload (10,000 requests over 448 questions, s =
1.1, seeded), the exact cache alone hits 94.6%. Adding the semantic cache
at mxbai's best-separation point raises that to 96.0%, and 831 of the
hits (8.7%) answer a different question. The high exact rate comes from
the small question pool, so the number that matters is the cost: 1.4
points of hit rate for a wrong answer in 9% of hits.

**Consequence (decision 41):** the semantic cache ships off. The code
stays, tested, because the result depends on the data: a tenant whose
traffic is mostly paraphrases of a fixed FAQ may measure differently, and
`make eval-cache` on their pairs is how to find out. The labels were
checked pair by pair on 2026-12-12 (`reviewed_by` in `pairs.jsonl`), but
by Claude, which also wrote them, so not independently: nine pairs were
rewritten (weak or meaningless negatives, one inexact paraphrase), no
label changed, and the conclusion held. A person's review would make the
labels stronger evidence. With 180 negatives the eval can't show a false-hit rate
below about 1.7% at 95% confidence even with zero false hits.

## Proof that the cache paths don't leak

`internal/cache/leak_property_test.go` (decision 40): random policies for
two tenants, random cache contents (entries from any provider, written
straight into the stores), and policy reloads both concurrent and at
chosen points (between fetching candidates and serving one, between the
cache's policy check and the guard). Invariants: a served entry belongs to
the tenant and its provider is allowed by the pinned Decision and by a
policy live during the lookup; every embedder call is allowed by the
pinned Decision and, with the guard on, by a policy live during the
guard's check.

30,000 scenarios per run, two runs, guard on and off: **0 violations**.
Guard on: about 73,000 lookups, about 2,000 hits (about 700 semantic),
about 8,400 scenarios where an entry was skipped because its provider is
no longer allowed, and about 2,300 embedder calls blocked by the guard
after a reload. The counts vary a little between runs with the same seed,
because goroutine scheduling isn't seeded.

Mutation checks: serving an entry without the policy check fails both
runs; checking only the pinned Decision (ignoring reloads) fails both;
removing the cache's embedder pre-check fails the guard-off run, and the
guard-on run still passes, because the guard blocks those calls: the
defence in depth working as intended.

## Rejected alternatives

- **Redis 8 vector sets:** one store for both caches, but approximate
  (HNSW) and in memory; the semantic cache is the one that grows.
- **A separate vector database:** a new component for a few milliseconds.
- **Embedding the whole conversation:** similarity between multi-turn
  conversations is poorly defined, and a false hit there is very hard to
  notice.
- **A default threshold:** a number nobody chose, for an embedder nobody
  measured.
