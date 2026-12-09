// Package ollama is a Provider for a local Ollama server, using its native
// /api/chat endpoint (decision 9). Ollama streams NDJSON: one JSON object per
// line, the last with "done": true and the token counts. The adapter
// translates both directions: OpenAI request → Ollama request, and Ollama
// lines → OpenAI chunks.
package ollama

import (
	"bufio"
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
)

// maxLineBytes caps one NDJSON line, as sse.MaxLineBytes does for SSE.
const maxLineBytes = 1 << 20

// Client calls one Ollama server for one model.
type Client struct {
	id      string
	baseURL string
	model   string
	http    *http.Client
}

// New returns a client for the Ollama server at baseURL (for example
// http://localhost:11434) that always asks for model (for example
// "llama3.2:1b"), whatever model name the client used to reach it. hc must
// not have a Timeout: deadlines come from the ctx passed to each call.
func New(id, baseURL, model string, hc *http.Client) *Client {
	return &Client{id: id, baseURL: strings.TrimRight(baseURL, "/"), model: model, http: hc}
}

// ID implements provider.Provider.
func (c *Client) ID() string { return c.id }

// --- wire format ---

type chatRequest struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	Stream   bool      `json:"stream"` // always sent: Ollama streams when it is absent
	Options  *options  `json:"options,omitempty"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type options struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	NumPredict  *int     `json:"num_predict,omitempty"` // Ollama's name for max tokens
	Stop        []string `json:"stop,omitempty"`
}

// line is one NDJSON line of a stream, or the whole non-streaming response.
type line struct {
	Model           string  `json:"model"`
	Message         message `json:"message"`
	Done            bool    `json:"done"`
	DoneReason      string  `json:"done_reason"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
	Error           string  `json:"error"` // set instead of the rest when Ollama fails mid-stream
}

func (c *Client) translateRequest(req *openai.ChatRequest, stream bool) chatRequest {
	out := chatRequest{Model: c.model, Stream: stream, Messages: make([]message, len(req.Messages))}
	for i, m := range req.Messages {
		out.Messages[i] = message{Role: m.Role, Content: m.Content}
	}
	maxTokens := req.MaxCompletionTokens // the newer OpenAI name wins over max_tokens
	if maxTokens == nil {
		maxTokens = req.MaxTokens
	}
	if req.Temperature != nil || req.TopP != nil || maxTokens != nil || len(req.Stop) > 0 {
		out.Options = &options{Temperature: req.Temperature, TopP: req.TopP, NumPredict: maxTokens, Stop: req.Stop}
	}
	return out
}

// finishReason maps Ollama's done_reason to OpenAI's finish_reason.
func finishReason(doneReason string) string {
	if doneReason == "length" {
		return "length"
	}
	return "stop"
}

func usageOf(l *line) *openai.Usage {
	return &openai.Usage{PromptTokens: l.PromptEvalCount, CompletionTokens: l.EvalCount,
		TotalTokens: l.PromptEvalCount + l.EvalCount}
}

// --- calls ---

// Chat implements provider.Provider.
func (c *Client) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	resp, err := c.post(ctx, c.translateRequest(req, false))
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.Drain(resp.Body)
		resp.Body.Close()
	}()

	var l line
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, provider.TransportError(ctx, c.id, resp.StatusCode, fmt.Errorf("decode response: %w", err))
	}
	if l.Error != "" || !l.Done {
		return nil, &provider.Error{Provider: c.id, Kind: provider.KindTransient, StatusCode: resp.StatusCode,
			Err: fmt.Errorf("unusable response (done=%v, error=%q)", l.Done, l.Error)}
	}
	return &openai.ChatResponse{
		ID:      newID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   l.Model,
		Choices: []openai.Choice{{
			Message:      openai.Message{Role: "assistant", Content: l.Message.Content},
			FinishReason: finishReason(l.DoneReason),
		}},
		Usage: usageOf(&l),
	}, nil
}

// ChatStream implements provider.Provider.
func (c *Client) ChatStream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	resp, err := c.post(ctx, c.translateRequest(req, true))
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 4096), maxLineBytes)
	return &stream{
		c: c, ctx: ctx, body: resp.Body, lines: sc,
		id: newID(), created: time.Now().Unix(),
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	}, nil
}

// post sends the request and returns the response only if it is a 200.
func (c *Client) post(ctx context.Context, body chatRequest) (*http.Response, error) {
	return postJSON(ctx, c.http, c.id, c.baseURL+"/api/chat", body)
}

func postJSON(ctx context.Context, hc *http.Client, id, url string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(httpReq)
	if err != nil {
		return nil, provider.TransportError(ctx, id, 0, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, provider.StatusError(id, resp)
	}
	return resp, nil
}

// stream translates Ollama's NDJSON lines into OpenAI chunks, one per line.
// Ollama sends no role-only opening line, so the first chunk carries the
// role together with the first content.
type stream struct {
	c            *Client
	ctx          context.Context
	body         io.ReadCloser
	lines        *bufio.Scanner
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
	for {
		if !s.lines.Scan() {
			err := s.lines.Err()
			if err == nil {
				err = errors.New(`stream ended before "done": true`)
			}
			return nil, provider.TransportError(s.ctx, s.c.id, http.StatusOK, fmt.Errorf("read stream: %w", err))
		}
		raw := bytes.TrimSpace(s.lines.Bytes())
		if len(raw) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, s.transient(fmt.Errorf("invalid stream line: %w", err))
		}
		if l.Error != "" {
			return nil, s.transient(fmt.Errorf("upstream error line: %s", l.Error))
		}
		return s.translate(&l), nil
	}
}

func (s *stream) translate(l *line) *openai.ChatChunk {
	chunk := &openai.ChatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: l.Model}
	delta := openai.Delta{Content: l.Message.Content}
	if !s.sentRole {
		delta.Role = "assistant"
		s.sentRole = true
	}
	choice := openai.ChunkChoice{Delta: delta}
	if l.Done {
		fr := finishReason(l.DoneReason)
		choice.FinishReason = &fr
		s.done = true
		provider.Drain(s.body) // so the connection can be reused
		if s.includeUsage {
			s.pending = &openai.ChatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created,
				Model: l.Model, Choices: []openai.ChunkChoice{}, Usage: usageOf(l)}
		}
	}
	chunk.Choices = []openai.ChunkChoice{choice}
	return chunk
}

func (s *stream) transient(err error) error {
	return &provider.Error{Provider: s.c.id, Kind: provider.KindTransient, StatusCode: http.StatusOK, Err: err}
}

func (s *stream) Close() error { return s.body.Close() }

// newID makes an OpenAI-style completion ID; Ollama doesn't provide one.
func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + hex.EncodeToString(b[:])
}
