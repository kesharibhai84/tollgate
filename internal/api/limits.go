package api

import (
	"context"
	"math"
	"net/http"
	"strconv"

	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// allowRate applies the tenant's rate limit, if it has one, and answers
// 429 when it is exceeded. It reports whether the request may continue.
func (s *Server) allowRate(w http.ResponseWriter, r *http.Request, who auth.Principal, d policy.Decision) bool {
	lim, ok := d.Limits()
	if !ok {
		return true
	}
	res := s.cfg.Limiter.Allow(r.Context(), who.TenantID, lim)
	if res.Allowed {
		return true
	}
	secs := max(1, int(math.Ceil(res.RetryAfter.Seconds())))
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	s.log.InfoContext(r.Context(), "rate limited", "request_id", requestIDFrom(r.Context()),
		"tenant", who.TenantID, "fallback", res.Fallback)
	writeError(w, http.StatusTooManyRequests, openai.ErrTypeRateLimit,
		"rate limit exceeded for this API key's tenant; retry after "+strconv.Itoa(secs)+"s", nil, optional("rate_limit_exceeded"))
	return false
}

// budgetHold is the budget reserved for one request, settled exactly once
// when the request ends. A nil *budgetHold (no budget) does nothing.
type budgetHold struct {
	s      *Server
	ctx    context.Context
	res    *limits.Reservation
	tenant string
	done   bool
}

// reserveBudget reserves the most the request can cost (DESIGN.md §6.2):
//   - Output: max_tokens, or the tenant's default_max_tokens, which is then
//     also sent upstream, so the reservation is a real bound.
//   - Input: the UTF-8 byte bound (decision 25).
//   - Price: the highest among the allowed candidates (decision 24).
//
// For streams it asks the provider for usage (decision 26).
func (s *Server) reserveBudget(r *http.Request, req *openai.ChatRequest, who auth.Principal, d policy.Decision) (*budgetHold, error) {
	b, ok := d.Budget()
	if !ok {
		return nil, nil
	}
	if limits.MaxOutputTokens(req) == 0 {
		n := b.DefaultMaxTokens
		req.MaxTokens = &n
	}
	if req.Stream {
		req.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
	}
	amount := s.exec.MaxPrice(req.Model, d).Cost(limits.MaxInputTokens(req), limits.MaxOutputTokens(req))
	res, err := s.cfg.Budgets.Reserve(r.Context(), who.TenantID, b, amount, s.cfg.Clock.Now())
	if err != nil {
		return nil, err
	}
	return &budgetHold{s: s, ctx: r.Context(), res: res, tenant: who.TenantID}, nil
}

// release settles a request that produced nothing: no charge.
func (h *budgetHold) release() { h.settle(0) }

// charge settles at the serving provider's price. Without usage the cost
// is unknown, so the whole reservation is charged (decision 26).
func (h *budgetHold) charge(providerID string, u *openai.Usage) {
	if h == nil {
		return
	}
	if u == nil {
		h.settle(h.res.Amount)
		return
	}
	h.settle(h.s.exec.Price(providerID).Cost(int64(u.PromptTokens), int64(u.CompletionTokens)))
}

func (h *budgetHold) settle(actual config.MicroUSD) {
	if h == nil || h.done {
		return
	}
	h.done = true
	if err := h.s.cfg.Budgets.Reconcile(h.ctx, h.res, actual); err != nil {
		h.s.log.ErrorContext(h.ctx, "budget reconcile failed; the reservation will expire instead",
			"request_id", requestIDFrom(h.ctx), "tenant", h.tenant, "actual_micro_usd", int64(actual), "err", err)
	}
}
