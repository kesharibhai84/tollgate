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

	// Streaming only (requests with "stream": true). Chunks are counted in
	// content chunks: the role-only chunk that opens every stream is not
	// counted, so FailAfterChunks = 0 means "send the role chunk, then die".
	TTFTMS               int  `json:"ttft_ms"`                // delay between the role chunk and the first content chunk
	ChunkDelayMS         int  `json:"chunk_delay_ms"`         // delay between content chunks
	FailAfterChunks      *int `json:"fail_after_chunks"`      // drop the connection after N content chunks
	HangAfterChunks      *int `json:"hang_after_chunks"`      // stop sending after N content chunks, keep the connection open
	MalformedAfterChunks *int `json:"malformed_after_chunks"` // after N content chunks, send a chunk that isn't JSON and end
}

// Chunks returns a pointer to n, for the *AfterChunks fields.
func Chunks(n int) *int { return &n }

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
	d := time.Duration(sc.LatencyMS) * time.Millisecond
	if sc.Hang {
		d = -1
	}
	if !s.wait(r, d) {
		return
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
	usage := &openai.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
	id := fmt.Sprintf("chatcmpl-mock-%d", s.seq.Add(1))

	if req.Stream {
		s.stream(w, r, sc, &req, id, reply, usage)
		return
	}

	resp := openai.ChatResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			Message:      openai.Message{Role: "assistant", Content: reply},
			FinishReason: "stop",
		}},
		Usage: usage,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// stream sends reply as SSE, one word per content chunk, the way OpenAI
// does: a role-only chunk, the content chunks, a chunk with finish_reason,
// an optional usage chunk, then "data: [DONE]". The scenario's faults are
// injected between content chunks.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, sc Scenario, req *openai.ChatRequest, id, reply string, usage *openai.Usage) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	created := time.Now().Unix()
	send := func(choices []openai.ChunkChoice, u *openai.Usage) {
		b, _ := json.Marshal(openai.ChatChunk{ID: id, Object: "chat.completion.chunk", Created: created,
			Model: req.Model, Choices: choices, Usage: u})
		fmt.Fprintf(w, "data: %s\n\n", b)
		_ = rc.Flush()
	}

	send([]openai.ChunkChoice{{Delta: openai.Delta{Role: "assistant"}}}, nil)

	words := strings.SplitAfter(reply, " ") // keeps the spaces, so the chunks join back into reply
	for i := 0; i <= len(words); i++ {
		switch {
		case at(sc.FailAfterChunks, i):
			panic(http.ErrAbortHandler) // net/http drops the connection without ending the response
		case at(sc.HangAfterChunks, i):
			s.wait(r, -1)
			return
		case at(sc.MalformedAfterChunks, i):
			fmt.Fprint(w, "data: {this is not json\n\n")
			_ = rc.Flush()
			return
		}
		if i == len(words) {
			break
		}
		delay := sc.ChunkDelayMS
		if i == 0 {
			delay = sc.TTFTMS
		}
		if !s.wait(r, time.Duration(delay)*time.Millisecond) {
			return
		}
		send([]openai.ChunkChoice{{Delta: openai.Delta{Content: words[i]}}}, nil)
	}

	stop := "stop"
	send([]openai.ChunkChoice{{Delta: openai.Delta{}, FinishReason: &stop}}, nil)
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		send([]openai.ChunkChoice{}, usage)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

// at reports whether a fault set to fire after *n chunks fires at chunk i.
func at(n *int, i int) bool { return n != nil && *n == i }

// wait sleeps for d (forever if d < 0) unless the caller goes away first. It
// returns false, and counts a cancellation, if the caller went away.
func (s *Server) wait(r *http.Request, d time.Duration) bool {
	if d == 0 {
		return true
	}
	var timeout <-chan time.Time // nil: wait forever
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case <-timeout:
		return true
	case <-r.Context().Done():
		s.cancelled.Add(1)
		return false
	}
}

// withHeaderOverrides applies X-Mock-* headers on top of the global scenario.
func withHeaderOverrides(sc Scenario, h http.Header) (Scenario, error) {
	ints := []struct {
		header string
		dst    *int
	}{
		{"X-Mock-Latency-Ms", &sc.LatencyMS},
		{"X-Mock-TTFT-Ms", &sc.TTFTMS},
		{"X-Mock-Chunk-Delay-Ms", &sc.ChunkDelayMS},
	}
	for _, f := range ints {
		if v := h.Get(f.header); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return sc, fmt.Errorf("%s: want a non-negative integer, got %q", f.header, v)
			}
			*f.dst = n
		}
	}
	faults := []struct {
		header string
		dst    **int
	}{
		{"X-Mock-Fail-After-Chunks", &sc.FailAfterChunks},
		{"X-Mock-Hang-After-Chunks", &sc.HangAfterChunks},
		{"X-Mock-Malformed-After-Chunks", &sc.MalformedAfterChunks},
	}
	for _, f := range faults {
		if v := h.Get(f.header); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return sc, fmt.Errorf("%s: want a non-negative integer, got %q", f.header, v)
			}
			*f.dst = &n
		}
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
