package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// Causes for cancelling a stream's context. Both wrap DeadlineExceeded so
// adapters classify them as timeouts, not as the client going away.
var (
	errRequestTimeout = fmt.Errorf("no content before the request timeout: %w", context.DeadlineExceeded)
	errStreamIdle     = fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded)
)

// Values for the error event sent when a stream fails after commit.
const (
	errTypeUpstream    = "upstream_error"
	codeInterrupted    = "provider_stream_interrupted"
	codeStreamTimedOut = "provider_stream_timeout"
)

// relayStream forwards a streaming completion to the client as SSE,
// following the commit-point rules of DESIGN.md §6.1 and ADR-0003:
//
//   - The executor runs the request up to the first content token, with
//     retries and failover. If it fails, nothing has been written, so the
//     client gets an ordinary HTTP error from fail().
//   - When it succeeds the stream commits: 200, then the chunks.
//   - After commit a failure can no longer change the status, so the stream
//     ends with one error event and no [DONE], which SDKs raise as an error.
//
// Two timers bound the stream (decision 12): RequestTimeout until commit,
// then StreamIdleTimeout for each wait on the provider. A long answer that
// keeps flowing is never cut off; only silence is.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, req *openai.ChatRequest, tr *exec.Trace, d policy.Decision,
	hold *budgetHold, clientWantsUsage bool, pending *cache.Pending) {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	deadline := time.AfterFunc(s.cfg.RequestTimeout, func() { cancel(errRequestTimeout) })
	defer deadline.Stop()

	// The executor needs the pre-commit deadline to decide whether a retry
	// still fits; it can't be a real context deadline (decision 12).
	st, err := s.exec.Stream(exec.WithCommitDeadline(ctx, time.Now().Add(s.cfg.RequestTimeout)), req)
	if err != nil {
		hold.release() // nothing was produced
		s.fail(w, r, err)
		return
	}
	defer st.Close()
	// From the commit on, the cost is what the provider reports, or the
	// whole reservation if it never says (client gone, stream broken).
	var usage *openai.Usage
	defer func() { hold.charge(tr.Provider, usage) }()

	// Commit. From here on only silence ends the stream (decision 12).
	deadline.Stop()
	out := newSSEWriter(w, s.cfg.StreamIdleTimeout)
	defer out.close()
	auditHeaders(w, tr, d)
	w.Header().Set("X-Tollgate-Cache", "miss")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	// The idle timer runs only while waiting on the provider, so a slow
	// client is never blamed on the provider.
	idle := time.AfterFunc(s.cfg.StreamIdleTimeout, func() { cancel(errStreamIdle) })
	defer idle.Stop()
	var ans answer // the whole answer, for the cache
	for {
		idle.Reset(s.cfg.StreamIdleTimeout)
		chunk, err := st.Recv()
		idle.Stop()
		if errors.Is(err, io.EOF) {
			if out.send([]byte("[DONE]")) == nil {
				s.cfg.Cache.Store(context.WithoutCancel(r.Context()), pending, ans.response(usage), tr.Provider, tr.Region)
			}
			return
		}
		if err != nil {
			s.failCommitted(r, out, err)
			return
		}
		ans.add(chunk)
		if chunk.Usage != nil {
			usage = chunk.Usage
			if !clientWantsUsage { // asked for by the gateway, not the client: don't show it
				if len(chunk.Choices) == 0 {
					continue
				}
				c := *chunk
				c.Usage = nil
				chunk = &c
			}
		}
		if out.sendJSON(chunk) != nil {
			return // client gone; the deferred cancel stops the upstream call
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
