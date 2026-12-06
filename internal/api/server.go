// Package api is the gateway's HTTP layer: routing, request decoding and
// validation, and turning errors into OpenAI-shaped error responses.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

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
}

// Server serves the OpenAI-compatible API.
type Server struct {
	cfg    Config
	models map[string]provider.Provider // model name → provider (Stage 1: one candidate per model)
	log    *slog.Logger
	mux    *http.ServeMux
}

// New builds a Server. models maps each model name clients may request to the
// provider that serves it.
func New(cfg Config, models map[string]provider.Provider, log *slog.Logger) *Server {
	s := &Server{cfg: cfg, models: models, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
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
	var req openai.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.fail(w, r, fmt.Errorf("decode request: %w", err))
		return
	}

	p := s.models[req.Model]
	if p == nil {
		s.fail(w, r, fmt.Errorf("unknown model %q", req.Model))
		return
	}

	resp, err := p.Chat(r.Context(), &req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// fail is the single exit for every error path.
//
// STAGE 1 (in progress): it deliberately maps everything to 500. The real
// mapping (400 / 404 / 413 / 502 / 503 / 504, DESIGN.md §5.1) is implemented
// after the failure tests in handler_failure_test.go are written, so that
// those tests are seen to fail first.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "request failed",
		"request_id", requestIDFrom(r.Context()), "err", err)
	writeError(w, http.StatusInternalServerError, openai.ErrTypeServer, "internal error", nil, nil)
}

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
