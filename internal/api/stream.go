package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// Causes for cancelling a stream's context. Both wrap DeadlineExceeded so
// adapters classify them as timeouts, not as the client going away.
var (
	errRequestTimeout = fmt.Errorf("no content before the request timeout: %w", context.DeadlineExceeded)
	errStreamIdle     = fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded)
)

// maxHeldChunks bounds how many content-less chunks are held before commit,
// so a provider sending only empty chunks cannot grow our memory.
const maxHeldChunks = 64

// Values for the error event sent when a stream fails after commit.
const (
	errTypeUpstream    = "upstream_error"
	codeInterrupted    = "provider_stream_interrupted"
	codeStreamTimedOut = "provider_stream_timeout"
)

// relayStream forwards a streaming completion to the client as SSE,
// following the commit-point rules of DESIGN.md §6.1:
//
//   - Before the first content token nothing is written. Chunks without
//     content (the opening role chunk) are held back, and a failure in this
//     phase becomes an ordinary HTTP error from fail().
//   - At the first content token the stream commits: 200, the held chunks,
//     and the token go out together.
//   - After commit a failure can no longer change the status, so the stream
//     ends with one error event and no [DONE], which SDKs raise as an error.
//
// Two timers bound the stream (decision 12): RequestTimeout until commit,
// then StreamIdleTimeout for each wait on the provider. A long answer that
// keeps flowing is never cut off; only silence is.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, p provider.Provider, req *openai.ChatRequest) {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	deadline := time.AfterFunc(s.cfg.RequestTimeout, func() { cancel(errRequestTimeout) })
	defer deadline.Stop()

	st, err := p.ChatStream(ctx, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer st.Close()

	// Phase 1: hold chunks until one carries content.
	var held []*openai.ChatChunk
	ended := false
	for {
		chunk, err := st.Recv()
		if errors.Is(err, io.EOF) {
			ended = true // a complete answer with no content at all is still an answer
			break
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		held = append(held, chunk)
		if chunk.HasContent() || len(held) >= maxHeldChunks {
			break
		}
	}

	// Commit. From here on only silence ends the stream (decision 12).
	deadline.Stop()
	out := newSSEWriter(w, s.cfg.StreamIdleTimeout)
	defer out.close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	for _, c := range held {
		if out.sendJSON(c) != nil {
			return // client gone; the deferred cancel stops the upstream call
		}
	}
	if ended {
		_ = out.send([]byte("[DONE]"))
		return
	}

	// Phase 2: relay. The idle timer runs only while waiting on the
	// provider, so a slow client is never blamed on the provider.
	idle := time.AfterFunc(s.cfg.StreamIdleTimeout, func() { cancel(errStreamIdle) })
	defer idle.Stop()
	for {
		idle.Reset(s.cfg.StreamIdleTimeout)
		chunk, err := st.Recv()
		idle.Stop()
		if errors.Is(err, io.EOF) {
			_ = out.send([]byte("[DONE]"))
			return
		}
		if err != nil {
			s.failCommitted(r, out, err)
			return
		}
		if out.sendJSON(chunk) != nil {
			return
		}
	}
}

// failCommitted ends a stream that failed after commit with one error event.
// Like fail(), it never forwards upstream details: the client gets a generic
// message and the request ID, and the cause is logged under that ID.
func (s *Server) failCommitted(r *http.Request, out *sseWriter, err error) {
	ctx := r.Context()
	id := requestIDFrom(ctx)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		s.log.InfoContext(ctx, "client disconnected mid-stream", "request_id", id)
		return
	}

	code, msg := codeInterrupted, "the upstream provider stream was interrupted"
	var pErr *provider.Error
	if errors.As(err, &pErr) && pErr.Kind == provider.KindTimeout {
		code, msg = codeStreamTimedOut, "the upstream provider stopped sending data"
	}
	s.log.ErrorContext(ctx, "stream failed after commit", "request_id", id, "code", code, "err", err)

	c := code
	_ = out.sendJSON(openai.ErrorResponse{Error: openai.ErrorBody{
		Message: msg + " (request id: " + id + ")",
		Type:    errTypeUpstream,
		Code:    &c,
	}})
}

// sseWriter writes "data: ..." events and flushes each one. Every write gets
// a deadline: there is no server-wide WriteTimeout (it would cut long
// streams), so this is what stops a client that stopped reading from
// holding the stream, and the upstream call, open forever.
type sseWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func newSSEWriter(w http.ResponseWriter, timeout time.Duration) *sseWriter {
	return &sseWriter{w: w, rc: http.NewResponseController(w), timeout: timeout}
}

func (o *sseWriter) send(data []byte) error {
	_ = o.rc.SetWriteDeadline(time.Now().Add(o.timeout)) // unsupported in some test writers; ignored
	if _, err := fmt.Fprintf(o.w, "data: %s\n\n", data); err != nil {
		return err
	}
	return o.rc.Flush()
}

func (o *sseWriter) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return o.send(b)
}

// close clears the write deadline, so it can't outlive this response and
// break the next request on the same keep-alive connection.
func (o *sseWriter) close() { _ = o.rc.SetWriteDeadline(time.Time{}) }
