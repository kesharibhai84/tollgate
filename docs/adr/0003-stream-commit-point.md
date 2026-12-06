# ADR-0003: Mid-stream failure semantics (the commit point)

- **Status:** accepted (2026-12-06, Stage 2)
- **Code:** `internal/api/stream.go`; design in DESIGN.md §6.1

## Context

A streaming response starts with `200 OK` and then sends chunks. Once the
status and the first bytes are on the wire they can't be taken back. A
provider can fail at any moment: before answering, after the opening
role-only chunk, or in the middle of a sentence. The client must never
mistake a cut-off answer for a complete one, and the gateway should keep the
option of failing over (Stage 3) for as long as possible.

## Decision

1. **The commit point is the first content token.** Chunks without content
   (the opening `{"role":"assistant"}`) are held back; the 200 headers, the
   held chunks and the first token go out together.
2. **Before commit**, any failure is an ordinary HTTP error with a JSON body
   (502/503/504 per DESIGN.md §5.1), and failover may retry freely.
3. **After commit**, the stream never fails over. It ends with exactly one
   `data: {"error":{"type":"upstream_error","code":...}}` event, and **no**
   `data: [DONE]`. The response itself ends cleanly, so the SDK reads the
   event instead of seeing a broken connection.
   - `provider_stream_interrupted`: the provider dropped the stream or sent
     something unusable.
   - `provider_stream_timeout`: the provider went silent for
     `StreamIdleTimeout`.
4. **Timers (decision 12):** `RequestTimeout` bounds the wait for the first
   token only. After commit, an idle timer bounds each wait on the provider,
   and each write to the client has a deadline. A long answer that keeps
   flowing is never cut off.

## Alternatives considered

| Option | Why not |
|---|---|
| **Commit on the first chunk of any kind** | A provider that accepts the request, sends the role chunk and dies would already have a `200` out. The client would get an error event instead of a status code, and Stage 3 could not fail over. |
| **Resume on another provider** (send the partial answer to provider B and ask it to continue) | Different models continue inconsistently and may repeat or contradict the text so far; one response would mix two providers, which makes the residency audit (Stage 4) ambiguous. |
| **Close the connection without an event** | SDKs report a network error at best; some clients keep the partial text as if it were complete. |
| **End with `[DONE]` after the error** | `[DONE]` means "complete" to every OpenAI client; sending it would contradict the error. |
| **One deadline for the whole stream** | Cuts off long answers that are flowing normally (decision 12). |

## Evidence

- `internal/api/handler_stream_failure_test.go`: failures before any chunk
  and after the role chunk give HTTP errors without `text/event-stream`; a
  failure after 3 chunks gives exactly 3 content chunks, one error event and
  no `[DONE]`; silence gives the timeout event within idle timeout + 300 ms;
  a malformed chunk gives an error event with no goroutine leak; a stream
  longer than `RequestTimeout` that keeps flowing arrives complete.
- `examples/python/stream_smoke.py` and `examples/node/stream_smoke.mjs`:
  the official OpenAI Python SDK (3.65.0) and Node SDK (6.49.0) both raise
  `APIError` on the error event, rather than returning the truncated text.

## Consequences

- Clients get a real status code for every failure that happens before the
  user has seen anything, and a real exception for every failure after.
- Holding chunks adds no latency: the first token is sent the moment it
  arrives. Gateway-added time to first token against the mock is measured
  in PLAN.md (Stage 2 results).
- Held chunks are capped (64) so a provider sending only empty chunks can't
  grow memory; past the cap the stream commits.
