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

	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/clock"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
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
	// Auth checks API keys, and Policies holds the live tenant policies.
	// Both are required: there is no unauthenticated or unpoliced mode.
	Auth          *auth.Authenticator
	Policies      *policy.Store
	PolicyMetrics *policy.Metrics // may be nil
	// Limiter and Budgets enforce the tenants' rate limits and budgets.
	// Both are required, even if no tenant has limits yet: a policy reload
	// can add them at any time.
	Limiter *limits.Limiter
	Budgets *limits.Budgets
	// Clock names the budget month; default: the system clock.
	Clock clock.Clock
	// Cache answers repeated requests (DESIGN.md §6.7); nil: no cache.
	Cache *cache.Cache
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
	if cfg.Auth == nil || cfg.Policies == nil || cfg.Limiter == nil || cfg.Budgets == nil {
		panic("api.New: Config.Auth, Policies, Limiter and Budgets are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	s := &Server{cfg: cfg, exec: ex, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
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

// handleReadyz reports whether the instance can serve: it can't until a
// valid policy has been loaded (DESIGN.md §6.4).
func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Policies.Current() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": "no valid policy loaded"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
	w = sw
	if s.requests != nil {
		defer func() { s.requests.WithLabelValues(strconv.Itoa(sw.code)).Inc() }()
	}
	tr := &exec.Trace{}
	var who auth.Principal
	var decision policy.Decision
	var cacheKind cache.Kind
	defer func() { s.logRequest(r, sw.code, who, decision, tr, cacheKind) }()

	// Who is asking, before reading anything else they sent.
	who, err := s.cfg.Auth.Authenticate(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// What their policy allows, pinned for the whole request (DESIGN.md §6.3).
	snap := s.cfg.Policies.Current()
	if snap == nil {
		s.fail(w, r, errPolicyUnavailable)
		return
	}
	decision, err = snap.Evaluate(who.TenantID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	r = r.WithContext(exec.WithTrace(policy.WithDecision(r.Context(), decision), tr))
	if !s.allowRate(w, r, who, decision) {
		return // before reading the body: a limited client costs as little as possible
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

	clientWantsUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	// The cache before the budget: only requests that reach a provider cost
	// money (DESIGN.md §4).
	hit, pending := s.cfg.Cache.Lookup(r.Context(), decision, req)
	if hit != nil {
		cacheKind = hit.Kind
		s.serveHit(w, req, hit, tr, decision, clientWantsUsage)
		return
	}
	hold, err := s.reserveBudget(r, req, who, decision)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	if req.Stream {
		if pending != nil && req.StreamOptions == nil {
			// A stored answer keeps its usage, for later non-stream hits.
			req.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
		}
		s.relayStream(w, r, req, tr, decision, hold, clientWantsUsage, pending) // streams have their own two timers (decision 12)
		return
	}

	// One deadline for the whole request, across every upstream attempt. It
	// derives from r.Context(), so a client that disconnects also cancels
	// the upstream call.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	resp, err := s.exec.Chat(ctx, req)
	if err != nil {
		hold.release() // no answer, no charge
		s.fail(w, r, err)
		return
	}
	hold.charge(tr.Provider, resp.Usage)
	s.cfg.Cache.Store(context.WithoutCancel(r.Context()), pending, resp, tr.Provider, tr.Region)
	auditHeaders(w, tr, decision)
	w.Header().Set("X-Tollgate-Cache", "miss")
	writeJSON(w, http.StatusOK, resp)
}

var errPolicyUnavailable = errors.New("no valid policy is loaded")

// auditHeaders tell the caller where its request was processed and under
// which policy version: the residency evidence, per response.
func auditHeaders(w http.ResponseWriter, tr *exec.Trace, d policy.Decision) {
	h := w.Header()
	h.Set("X-Tollgate-Provider", tr.Provider)
	h.Set("X-Tollgate-Region", tr.Region)
	h.Set("X-Tollgate-Policy-Version", d.Version())
	h.Set("X-Tollgate-Attempts", strconv.Itoa(tr.Attempts))
}

// logRequest writes the one audit line per request (DESIGN.md §6.8): who,
// what was decided, where it went, and the outcome. No prompt content.
func (s *Server) logRequest(r *http.Request, status int, who auth.Principal, d policy.Decision, tr *exec.Trace, ck cache.Kind) {
	if ck == "" {
		ck = "none"
	}
	s.log.InfoContext(r.Context(), "request",
		"request_id", requestIDFrom(r.Context()), "status", status,
		"tenant", who.TenantID, "key_prefix", who.Prefix,
		"policy_version", d.Version(), "policy_mode", string(d.Mode()),
		"provider", tr.Provider, "region", tr.Region, "attempts", tr.Attempts, "cache", string(ck))
}

// fail is the single exit for every error path. It decides the status code
// (DESIGN.md §5.1), and makes sure no upstream detail reaches the client:
// the full error is logged under the request ID, and the client gets that ID.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	id := requestIDFrom(ctx)

	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		// One answer for every rejected key (decision 20).
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, openai.ErrTypeInvalidRequest,
			"invalid API key", nil, optional("invalid_api_key"))
		return
	case errors.Is(err, auth.ErrUnavailable):
		s.log.ErrorContext(ctx, "key store unavailable", "request_id", id, "err", err)
		writeError(w, http.StatusServiceUnavailable, openai.ErrTypeServer,
			"API keys can't be checked right now; retry later (request id: "+id+")", nil, optional("auth_unavailable"))
		return
	case errors.Is(err, errPolicyUnavailable):
		s.cfg.PolicyMetrics.Denied("not_ready")
		s.log.ErrorContext(ctx, "refused: no valid policy loaded", "request_id", id)
		writeError(w, http.StatusServiceUnavailable, openai.ErrTypeServer,
			"the gateway has no valid policy loaded; retry later (request id: "+id+")", nil, optional("policy_unavailable"))
		return
	case errors.Is(err, limits.ErrBudgetExceeded):
		// OpenAI's shape for an exhausted quota (decision 27). The SDKs
		// honour x-should-retry: this can't succeed until next month.
		w.Header().Set("X-Should-Retry", "false")
		s.log.InfoContext(ctx, "budget exceeded", "request_id", id)
		writeError(w, http.StatusTooManyRequests, openai.ErrTypeQuota,
			"this API key's tenant has used its monthly budget", nil, optional("insufficient_quota"))
		return
	case errors.Is(err, limits.ErrBudgetUnavailable):
		// Budgets fail closed while Redis is down (ADR-0007).
		s.log.ErrorContext(ctx, "budget unavailable", "request_id", id, "err", err)
		writeError(w, http.StatusServiceUnavailable, openai.ErrTypeServer,
			"the budget can't be checked right now; retry later (request id: "+id+")", nil, optional("budget_unavailable"))
		return
	case errors.Is(err, policy.ErrNoPolicy):
		s.cfg.PolicyMetrics.Denied("no_policy")
		s.log.WarnContext(ctx, "refused: tenant has no policy", "request_id", id, "err", err)
		writeError(w, http.StatusForbidden, openai.ErrTypePermission,
			"no policy is configured for this API key's tenant (request id: "+id+")", nil, optional("no_policy"))
		return
	case errors.Is(err, policy.ErrDenied), errors.Is(err, policy.ErrEgressBlocked):
		reason := "no_allowed_provider"
		if errors.Is(err, policy.ErrEgressBlocked) {
			reason = "egress_blocked"
		}
		s.cfg.PolicyMetrics.Denied(reason)
		s.log.WarnContext(ctx, "refused by policy", "request_id", id, "reason", reason, "err", err)
		writeError(w, http.StatusForbidden, openai.ErrTypePermission,
			"the tenant's policy allows none of this model's providers (request id: "+id+")", nil, optional("policy_denied"))
		return
	}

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
