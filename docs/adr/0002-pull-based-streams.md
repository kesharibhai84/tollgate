# ADR-0002: Provider interface with pull-based streams

- **Status:** accepted (2026-12-06, Stage 2)
- **Code:** `internal/provider/provider.go`, adapters in `internal/provider/*`

## Context

Every provider streams in its own framing: the mock and OpenAI-compatible
servers use SSE, Ollama NDJSON, Gemini SSE with a different JSON shape. The
relay (`internal/api/stream.go`) must not care which one it is talking to,
and it has hard requirements:

- when the client hangs up, the upstream call stops at once (we pay for
  tokens nobody reads otherwise);
- a broken stream must not leave a goroutine behind;
- a slow client must slow down reading from the provider rather than make
  the gateway buffer the whole answer in memory.

## Decision

Adapters return a `Stream` with `Recv() (*openai.ChatChunk, error)` and
`Close()`. `Recv` returns chunks already translated to the OpenAI format,
`io.EOF` on a clean end, a `*provider.Error` (with a `Kind`) on failure, and
the context's error when the client went away. The caller asks for the next
chunk only when it has written the previous one.

## Alternatives considered

| Option | Why not |
|---|---|
| **Channel of chunks** (`<-chan Chunk`) | The adapter needs a goroutine to fill the channel. If the consumer stops reading (client gone, error), that goroutine blocks on send forever unless every path remembers to cancel and drain: a leak waiting to happen. Errors need a second channel or a wrapper type. |
| **`iter.Seq2[*Chunk, error]`** (Go 1.23 range-over-func) | Pull-based too, and pleasant at the call site. But the relay needs to *interleave* each `Recv` with timers (the idle timer runs only while waiting on the provider) and with the commit-point state machine; a `for range` loop body is a worse fit than an explicit call. `iter.Pull` would give back exactly `Recv`, with an extra goroutine-like coroutine underneath. |
| **Callback** (`func(chunk) error` passed to the adapter) | Inverts control: the adapter drives the loop, so timers and the commit point would live inside every adapter instead of once in the relay. |

## Consequences

- No goroutine per stream in the adapters: when the relay returns, the
  deferred `Close` and context cancellation end everything. `goleak` checks
  this for the whole `api` package (decision 10).
- Backpressure is free: the relay reads the next chunk only after writing
  the last one, so a slow client is read at its own pace (bounded by the
  per-write deadline).
- Cancellation is just the context: `TestStreamClientDisconnectCancelsUpstream`
  shows the mock sees the hang-up within 250 ms.
- Each adapter owns its translation (`ollama` adds the role to its first
  chunk, since Ollama sends no role-only line), and the relay sees one shape.
- `Recv` can't be called from two goroutines; nothing needs to.
