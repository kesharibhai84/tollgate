// Package gemini is a Provider for the Google Gemini API (generateContent and
// streamGenerateContent with SSE). It translates in both directions: OpenAI
// messages → Gemini contents, and Gemini candidates → OpenAI chunks.
//
// Gemini is used on the free tier only (DESIGN.md §9.1): it is never
// load-tested, and its tests replay recorded responses (testdata/), so CI
// needs no key.
package gemini

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/sse"
)

// DefaultBaseURL is the public Gemini API.
const DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Client calls the Gemini API for one model.
type Client struct {
	id      string
	baseURL string
	model   string
	apiKey  string
	http    *http.Client
}

// New returns a client that always asks for model (for example
// "gemini-3.5-flash-lite"). The key is sent in the x-goog-api-key header,
// never in the URL: URLs end up in error messages and logs. hc must not
// have a Timeout: deadlines come from the ctx passed to each call.
func New(id, baseURL, model, apiKey string, hc *http.Client) *Client {
	return &Client{id: id, baseURL: strings.TrimRight(baseURL, "/"), model: model, apiKey: apiKey, http: hc}
}

// ID implements provider.Provider.
func (c *Client) ID() string { return c.id }

// --- wire format ---

type request struct {
	SystemInstruction *content          `json:"systemInstruction,omitempty"`
	Contents          []content         `json:"contents"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"` // "user" or "model"
	Parts []part `json:"parts"`
}

type part struct {
	Text    string `json:"text"`
	Thought bool   `json:"thought,omitempty"` // a thinking summary, not answer text
}

type generationConfig struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"topP,omitempty"`
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty"`
	StopSequences   []string `json:"stopSequences,omitempty"`
}

// response is a generateContent response, and also one SSE event of a stream.
type response struct {
	Candidates []struct {
		Content      content `json:"content"`
		FinishReason string  `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
	Error        *struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"` // set instead of the rest when Gemini fails mid-stream
}

// text joins the answer text of the first candidate, skipping thoughts.
func (r *response) text() string {
	if len(r.Candidates) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range r.Candidates[0].Content.Parts {
		if !p.Thought {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// finishReason maps Gemini's reason to OpenAI's, "" if the answer isn't
// finished. A prompt blocked before any candidate is a content filter.
func (r *response) finishReason() string {
	if len(r.Candidates) == 0 {
		if r.PromptFeedback != nil && r.PromptFeedback.BlockReason != "" {
			return "content_filter"
		}
		return ""
	}
	switch r.Candidates[0].FinishReason {
	case "":
		return ""
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return "content_filter"
	default:
		return "stop"
	}
}

// usage converts usageMetadata. Thinking tokens are billed as output, as
// OpenAI's reasoning tokens are part of completion_tokens.
func (r *response) usage() *openai.Usage {
	if r.UsageMetadata == nil {
		return nil
	}
	u := r.UsageMetadata
	completion := u.CandidatesTokenCount + u.ThoughtsTokenCount
	return &openai.Usage{PromptTokens: u.PromptTokenCount, CompletionTokens: completion,
		TotalTokens: u.PromptTokenCount + completion}
}

func translateRequest(req *openai.ChatRequest) request {
	var out request
	var system []string
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			system = append(system, m.Content) // Gemini takes one system instruction
		case "assistant":
			out.Contents = append(out.Contents, content{Role: "model", Parts: []part{{Text: m.Content}}})
		default:
			out.Contents = append(out.Contents, content{Role: "user", Parts: []part{{Text: m.Content}}})
		}
	}
	if len(system) > 0 {
		out.SystemInstruction = &content{Parts: []part{{Text: strings.Join(system, "\n\n")}}}
	}
	maxTokens := req.MaxCompletionTokens
	if maxTokens == nil {
		maxTokens = req.MaxTokens
	}
	if req.Temperature != nil || req.TopP != nil || maxTokens != nil || len(req.Stop) > 0 {
		out.GenerationConfig = &generationConfig{Temperature: req.Temperature, TopP: req.TopP,
			MaxOutputTokens: maxTokens, StopSequences: req.Stop}
	}
	return out
}

// --- calls ---

// Chat implements provider.Provider.
func (c *Client) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	resp, err := c.post(ctx, ":generateContent", translateRequest(req))
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.Drain(resp.Body)
		resp.Body.Close()
	}()

	var r response
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, provider.TransportError(ctx, c.id, resp.StatusCode, fmt.Errorf("decode response: %w", err))
	}
	fr := r.finishReason()
	if fr == "" {
		return nil, &provider.Error{Provider: c.id, Kind: provider.KindTransient, StatusCode: resp.StatusCode,
			Err: errors.New("response has no finished candidate")}
	}
	return &openai.ChatResponse{
		ID:      newID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   r.ModelVersion,
		Choices: []openai.Choice{{
			Message:      openai.Message{Role: "assistant", Content: r.text()},
			FinishReason: fr,
		}},
		Usage: r.usage(),
	}, nil
}

// ChatStream implements provider.Provider.
func (c *Client) ChatStream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	resp, err := c.post(ctx, ":streamGenerateContent?alt=sse", translateRequest(req))
	if err != nil {
		return nil, err
	}
	return &stream{
		c: c, ctx: ctx, body: resp.Body, events: sse.NewReader(resp.Body),
		id: newID(), created: time.Now().Unix(),
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	}, nil
}

func (c *Client) post(ctx context.Context, method string, body request) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	url := c.baseURL + "/models/" + c.model + method
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, provider.TransportError(ctx, c.id, 0, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, statusError(c.id, resp)
	}
	return resp, nil
}

// statusError classifies a Gemini error response. On top of the shared
// status table: a rejected API key comes back as 400 INVALID_ARGUMENT with
// reason API_KEY_INVALID, which is our credentials problem (Fatal), not a
// bad request; and a 429 carries its delay in the body (RetryInfo), not in
// a Retry-After header.
func statusError(providerID string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	provider.Drain(resp.Body)
	e := provider.StatusError(providerID, &http.Response{StatusCode: resp.StatusCode, Header: resp.Header,
		Body: io.NopCloser(bytes.NewReader(body))})

	var g struct {
		Error struct {
			Details []struct {
				Type       string `json:"@type"`
				Reason     string `json:"reason"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &g) != nil {
		return e
	}
	for _, d := range g.Error.Details {
		switch {
		case d.Reason == "API_KEY_INVALID":
			e.Kind = provider.KindFatal
		case e.Kind == provider.KindRateLimited && e.RetryAfter == 0 && strings.HasSuffix(d.Type, "google.rpc.RetryInfo"):
			if delay, err := time.ParseDuration(d.RetryDelay); err == nil && delay > 0 {
				e.RetryAfter = delay
			}
		}
	}
	return e
}

// stream translates Gemini's SSE events into OpenAI chunks. Gemini sends no
// [DONE]: the stream ends after the event with a finishReason, and its usage
// counts are cumulative, so only the last one is reported.
type stream struct {
	c            *Client
	ctx          context.Context
	body         io.ReadCloser
	events       *sse.Reader
	id           string
	created      int64
	includeUsage bool

	sentRole bool
	pending  *openai.ChatChunk // the usage chunk, sent after the finish chunk
	done     bool
}

func (s *stream) Recv() (*openai.ChatChunk, error) {
	if s.pending != nil {
		c := s.pending
		s.pending = nil
		return c, nil
	}
	if s.done {
		return nil, io.EOF
	}
	data, err := s.events.Next()
	if errors.Is(err, io.EOF) {
		err = errors.New("stream ended without a finishReason")
	}
	if err != nil {
		return nil, provider.TransportError(s.ctx, s.c.id, http.StatusOK, fmt.Errorf("read stream: %w", err))
	}
	var r response
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, s.transient(fmt.Errorf("invalid stream event: %w", err))
	}
	if r.Error != nil {
		return nil, s.transient(fmt.Errorf("upstream error event: %s: %s", r.Error.Status, r.Error.Message))
	}
	return s.translate(&r), nil
}

func (s *stream) translate(r *response) *openai.ChatChunk {
	delta := openai.Delta{Content: r.text()}
	if !s.sentRole {
		delta.Role = "assistant"
		s.sentRole = true
	}
	choice := openai.ChunkChoice{Delta: delta}
	if fr := r.finishReason(); fr != "" {
		choice.FinishReason = &fr
		s.done = true
		provider.Drain(s.body) // so the connection can be reused
		if u := r.usage(); s.includeUsage && u != nil {
			s.pending = &openai.ChatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created,
				Model: r.ModelVersion, Choices: []openai.ChunkChoice{}, Usage: u}
		}
	}
	return &openai.ChatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created,
		Model: r.ModelVersion, Choices: []openai.ChunkChoice{choice}}
}

func (s *stream) transient(err error) error {
	return &provider.Error{Provider: s.c.id, Kind: provider.KindTransient, StatusCode: http.StatusOK, Err: err}
}

func (s *stream) Close() error { return s.body.Close() }

// newID makes an OpenAI-style completion ID.
func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + hex.EncodeToString(b[:])
}
