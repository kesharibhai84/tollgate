// Package api is the gateway's HTTP layer: routing, request decoding and
// validation, and turning errors into OpenAI-shaped error responses.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// Config holds the HTTP layer's limits.
type Config struct {
	// RequestTimeout is the deadline for one client request, covering every
	// upstream attempt made on its behalf.
	RequestTimeout time.Duration
	// MaxBodyBytes caps the request body size.
	MaxBodyBytes int64
	// StreamIdleTimeout ends a stream when the provider sends nothing for
	// this long after the stream has started (DESIGN.md §6.1).
	StreamIdleTimeout time.Duration
	// Metrics, if set, is where request metrics are registered, and Gatherer
	// is served at GET /metrics.
	Metrics  prometheus.Registerer
	Gatherer prometheus.Gatherer
}

// Server serves the OpenAI-compatible API.
type Server struct {
	cfg      Config
	exec     *exec.Executor // routing, retries, failover and breakers
	log      *slog.Logger
	mux      *http.ServeMux
	requests *prometheus.CounterVec // nil without cfg.Metrics
}

// New builds a Server that runs requests through ex.
func New(cfg Config, ex *exec.Executor, log *slog.Logger) *Server {
	s := &Server{cfg: cfg, exec: ex, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	if cfg.Metrics != nil {
		s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_requests_total",
			Help: "Chat completion requests, by HTTP status code returned.",
		}, []string{"code"}) // no model label: it is client input, and unbounded labels exhaust Prometheus
		cfg.Metrics.MustRegister(s.requests)
	}
	if cfg.Gatherer != nil {
		s.mux.Handle("GET /metrics", promhttp.HandlerFor(cfg.Gatherer, promhttp.HandlerOpts{}))
	}
	return s
}

// Handler returns the server's handler with middleware applied. Request IDs
// are outermost so that the panic handler can log them.
func (s *Server) Handler() http.Handler {
	return withRequestID(s.withRecover(s.mux))
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if s.requests != nil {
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		defer func() { s.requests.WithLabelValues(strconv.Itoa(sw.code)).Inc() }()
		w = sw
	}
	// Refuse oversized bodies while reading, before they fill memory or reach
	// a provider. MaxBytesReader stops at the limit instead of reading it all.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			err = &requestError{status: http.StatusRequestEntityTooLarge,
				msg: fmt.Sprintf("request body exceeds %d bytes", s.cfg.MaxBodyBytes)}
		}
		s.fail(w, r, err)
		return
	}

	req, err := decodeChatRequest(body)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	if !s.exec.HasModel(req.Model) {
		s.fail(w, r, &requestError{status: http.StatusNotFound, param: "model", code: "model_not_found",
			msg: fmt.Sprintf("the model %q does not exist", req.Model)})
		return
	}

	if req.Stream {
		s.relayStream(w, r, req) // streams have their own two timers (decision 12)
		return
	}

	// One deadline for the whole request, across every upstream attempt. It
	// derives from r.Context(), so a client that disconnects also cancels
	// the upstream call.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	resp, err := s.exec.Chat(ctx, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// fail is the single exit for every error path. It decides the status code
// (DESIGN.md §5.1), and makes sure no upstream detail reaches the client:
// the full error is logged under the request ID, and the client gets that ID.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	id := requestIDFrom(ctx)

	var reqErr *requestError
	if errors.As(err, &reqErr) {
		// The client's mistake: worth a log line, not an alert.
		s.log.InfoContext(ctx, "request rejected", "request_id", id, "status", reqErr.status, "err", err)
		writeError(w, reqErr.status, openai.ErrTypeInvalidRequest, reqErr.msg, optional(reqErr.param), optional(reqErr.code))
		return
	}

	if errors.Is(err, exec.ErrAllUnavailable) {
		// Every candidate's breaker is open: no provider was called. 503,
		// like a provider being overloaded: the caller can retry later.
		s.log.WarnContext(ctx, "no provider available", "request_id", id, "err", err)
		writeError(w, http.StatusServiceUnavailable, openai.ErrTypeServer,
			"no provider is currently available for this model; retry later (request id: "+id+")", nil, nil)
		return
	}

	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		// The client went away. Nobody is listening, so write nothing, and
		// don't log it as an error: impatient users are not an outage.
		s.log.InfoContext(ctx, "client disconnected", "request_id", id)
		return
	}

	status, msg := http.StatusInternalServerError, "internal error"
	var pErr *provider.Error
	switch {
	case errors.As(err, &pErr):
		switch pErr.Kind {
		case provider.KindTimeout:
			status, msg = http.StatusGatewayTimeout, "the upstream provider did not respond in time"
		case provider.KindRateLimited:
			// 503, not 429: 429 is kept for "you are over your own limit"
			// (decision 8). Retry-After is passed on so clients back off.
			status, msg = http.StatusServiceUnavailable, "the upstream provider is temporarily overloaded; retry later"
			if pErr.RetryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(pErr.RetryAfter.Seconds()))))
			}
		default: // Transient, Client, Fatal: the caller did nothing wrong
			status, msg = http.StatusBadGateway, "the upstream provider returned an error"
		}
		s.log.ErrorContext(ctx, "upstream failed", "request_id", id, "status", status,
			"provider", pErr.Provider, "kind", pErr.Kind.String(), "upstream_status", pErr.StatusCode, "err", err)
	case errors.Is(err, context.DeadlineExceeded):
		status, msg = http.StatusGatewayTimeout, "the request timed out"
		s.log.ErrorContext(ctx, "request timed out", "request_id", id, "err", err)
	default:
		s.log.ErrorContext(ctx, "request failed", "request_id", id, "err", err)
	}
	writeError(w, status, openai.ErrTypeServer, msg+" (request id: "+id+")", nil, nil)
}

// optional turns "" into a JSON null for ErrorBody's Param and Code.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// statusWriter remembers the status code for metrics. Unwrap lets
// http.ResponseController reach the real writer, so streaming (Flush,
// SetWriteDeadline) works through it.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func writeError(w http.ResponseWriter, status int, typ, msg string, param, code *string) {
	writeJSON(w, status, openai.ErrorResponse{Error: openai.ErrorBody{
		Message: msg, Type: typ, Param: param, Code: code,
	}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- middleware ---

type ctxKey int

const requestIDKey ctxKey = iota

// withRequestID gives every request a random ID, returned in X-Request-Id and
// attached to every log line, so a client's error report can be traced. An
// incoming X-Request-Id is ignored: client-chosen IDs could collide or be used
// to inject misleading log entries.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b [8]byte
		_, _ = rand.Read(b[:])
		id := hex.EncodeToString(b[:])
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
	})
}

func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// withRecover turns a panic in a handler into a 500 instead of killing the
// connection without a response, and logs the stack.
func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v) // net/http's own signal to abort; must propagate
				}
				s.log.ErrorContext(r.Context(), "panic", "request_id", requestIDFrom(r.Context()),
					"panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, openai.ErrTypeServer, "internal error", nil, nil)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
