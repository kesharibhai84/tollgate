// Package mockllm is an OpenAI-compatible fake LLM whose latency and failures
// are controlled by the caller. It is used in-process by tests (via httptest)
// and as a standalone binary (cmd/mockllm) for load and chaos tests.
//
// Behaviour comes from a global Scenario, set with SetScenario or
// PUT /admin/scenario. When the mock is called directly (for example by k6 to
// measure a no-gateway baseline), X-Mock-* request headers override the
// scenario for that one request. The gateway never forwards these headers.
package mockllm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

// Scenario describes how the mock answers. The zero value answers
// immediately with a normal completion.
type Scenario struct {
	LatencyMS  int    `json:"latency_ms"`  // delay before answering
	Status     int    `json:"status"`      // non-200 status to return; 0 means 200
	RetryAfter string `json:"retry_after"` // Retry-After header value, sent with non-200 statuses
	Hang       bool   `json:"hang"`        // never answer; wait until the caller gives up
	RawBody    string `json:"raw_body"`    // if set, sent verbatim with 200 (e.g. invalid JSON)
}

// Stats are counters for asserting what the mock observed.
type Stats struct {
	Requests  int64 // chat requests received
	Cancelled int64 // requests whose caller went away before the mock answered
}

// Server is the mock. Create it with New; it is safe for concurrent use.
type Server struct {
	scenario  atomic.Pointer[Scenario]
	requests  atomic.Int64
	cancelled atomic.Int64
	seq       atomic.Int64
	mux       *http.ServeMux
}

// New returns a mock that answers normally until a scenario is set.
func New() *Server {
	s := &Server{mux: http.NewServeMux()}
	s.scenario.Store(&Scenario{})
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	s.mux.HandleFunc("GET /admin/scenario", s.handleGetScenario)
	s.mux.HandleFunc("PUT /admin/scenario", s.handlePutScenario)
	s.mux.HandleFunc("GET /admin/stats", s.handleStats)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// SetScenario replaces the global scenario. It applies to requests that
// arrive after the call.
func (s *Server) SetScenario(sc Scenario) { s.scenario.Store(&sc) }

// Stats returns a snapshot of the counters.
func (s *Server) Stats() Stats {
	return Stats{Requests: s.requests.Load(), Cancelled: s.cancelled.Load()}
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	sc, err := withHeaderOverrides(*s.scenario.Load(), r.Header)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req openai.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "mock: invalid request body: "+err.Error())
		return
	}

	// Wait, but notice if the caller gives up: that is how tests assert that
	// the gateway cancels upstream calls on timeout or client disconnect.
	if sc.Hang || sc.LatencyMS > 0 {
		var wait <-chan time.Time // nil channel blocks forever: the Hang case
		if !sc.Hang {
			t := time.NewTimer(time.Duration(sc.LatencyMS) * time.Millisecond)
			defer t.Stop()
			wait = t.C
		}
		select {
		case <-wait:
		case <-r.Context().Done():
			s.cancelled.Add(1)
			return
		}
	}

	if sc.Status != 0 && sc.Status != http.StatusOK {
		if sc.RetryAfter != "" {
			w.Header().Set("Retry-After", sc.RetryAfter)
		}
		writeError(w, sc.Status, fmt.Sprintf("mock: scenario status %d (internal detail: node=mock-7 shard=3)", sc.Status))
		return
	}

	if sc.RawBody != "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sc.RawBody))
		return
	}

	reply := "mock reply to: " + truncate(lastUserContent(req.Messages), 64)
	prompt := 0
	for _, m := range req.Messages {
		prompt += countTokens(m.Content)
	}
	completion := countTokens(reply)
	resp := openai.ChatResponse{
		ID:      fmt.Sprintf("chatcmpl-mock-%d", s.seq.Add(1)),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			Message:      openai.Message{Role: "assistant", Content: reply},
			FinishReason: "stop",
		}},
		Usage: &openai.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// withHeaderOverrides applies X-Mock-* headers on top of the global scenario.
func withHeaderOverrides(sc Scenario, h http.Header) (Scenario, error) {
	if v := h.Get("X-Mock-Latency-Ms"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return sc, fmt.Errorf("X-Mock-Latency-Ms: want a non-negative integer, got %q", v)
		}
		sc.LatencyMS = n
	}
	if v := h.Get("X-Mock-Status"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 100 || n > 599 {
			return sc, fmt.Errorf("X-Mock-Status: want an HTTP status, got %q", v)
		}
		sc.Status = n
	}
	if v := h.Get("X-Mock-Retry-After"); v != "" {
		sc.RetryAfter = v
	}
	if v := h.Get("X-Mock-Hang"); v != "" {
		sc.Hang = v == "true" || v == "1"
	}
	return sc, nil
}

func (s *Server) handleGetScenario(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.scenario.Load())
}

func (s *Server) handlePutScenario(w http.ResponseWriter, r *http.Request) {
	var sc Scenario
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sc); err != nil {
		http.Error(w, "invalid scenario: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.SetScenario(sc)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.Stats())
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(openai.ErrorResponse{Error: openai.ErrorBody{
		Message: msg,
		Type:    openai.ErrTypeServer,
	}})
}

func lastUserContent(msgs []openai.Message) string {
	for _, m := range slices.Backward(msgs) {
		if m.Role == "user" {
			return m.Content
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// countTokens is a deliberately crude tokenizer (whitespace-separated words).
// It is deterministic, which is all tests need; real token counts come from
// real providers.
func countTokens(s string) int { return len(strings.Fields(s)) }
