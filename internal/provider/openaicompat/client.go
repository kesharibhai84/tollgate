// Package openaicompat is a Provider for any upstream that speaks the OpenAI
// Chat Completions API: the mock, and later a local llama.cpp server.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/sse"
)

// Client calls one OpenAI-compatible upstream.
type Client struct {
	id      string
	baseURL string
	apiKey  string
	http    *http.Client
}

// New returns a client for the upstream at baseURL (without /v1). apiKey may
// be empty. hc must not have a Timeout set: deadlines come from the ctx
// passed to Chat, so one place controls them.
func New(id, baseURL, apiKey string, hc *http.Client) *Client {
	return &Client{id: id, baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, http: hc}
}

// ID implements provider.Provider.
func (c *Client) ID() string { return c.id }

// Chat implements provider.Provider.
//
// Every upstream failure comes back as a *provider.Error with a Kind, except
// cancellation by the client, which comes back as context.Canceled so the API
// layer can tell "the client left" apart from "the provider failed".
func (c *Client) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.statusError(resp)
	}

	var out openai.ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		// A deadline or cancellation can also strike while the body is read.
		return nil, c.transportError(ctx, resp.StatusCode, fmt.Errorf("decode upstream response: %w", err))
	}
	if len(out.Choices) == 0 {
		return nil, &provider.Error{Provider: c.id, Kind: provider.KindTransient, StatusCode: resp.StatusCode,
			Err: errors.New("upstream response has no choices")}
	}
	return &out, nil
}

// ChatStream implements provider.Provider. The upstream sends SSE in the
// OpenAI format already, so chunks pass through with no translation.
func (c *Client) ChatStream(ctx context.Context, req *openai.ChatRequest) (provider.Stream, error) {
	r := *req // shallow copy: the caller's request is not modified
	r.Stream = true
	body, err := json.Marshal(&r)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, c.statusError(resp)
	}
	return &stream{c: c, ctx: ctx, body: resp.Body, events: sse.NewReader(resp.Body)}, nil
}

type stream struct {
	c      *Client
	ctx    context.Context
	body   io.ReadCloser
	events *sse.Reader
	done   bool
}

// wireChunk is a chunk, or an error event: some OpenAI-compatible servers
// report a failure mid-stream as data: {"error":{...}}.
type wireChunk struct {
	openai.ChatChunk
	Error *openai.ErrorBody `json:"error"`
}

func (s *stream) Recv() (*openai.ChatChunk, error) {
	if s.done {
		return nil, io.EOF
	}
	data, err := s.events.Next()
	if errors.Is(err, io.EOF) {
		// The connection closed cleanly but without [DONE]: the answer may
		// be cut short, so it is not treated as a normal end.
		err = errors.New("stream ended without [DONE]")
	}
	if err != nil {
		return nil, s.c.transportError(s.ctx, http.StatusOK, fmt.Errorf("read stream: %w", err))
	}
	if string(data) == "[DONE]" {
		s.done = true
		return nil, io.EOF
	}
	var wc wireChunk
	if err := json.Unmarshal(data, &wc); err != nil {
		return nil, &provider.Error{Provider: s.c.id, Kind: provider.KindTransient, StatusCode: http.StatusOK,
			Err: fmt.Errorf("invalid stream chunk: %w", err)}
	}
	if wc.Error != nil {
		return nil, &provider.Error{Provider: s.c.id, Kind: provider.KindTransient, StatusCode: http.StatusOK,
			Err: fmt.Errorf("upstream error event: %s", wc.Error.Message)}
	}
	return &wc.ChatChunk, nil
}

func (s *stream) Close() error { return s.body.Close() }

// post sends body to the chat completions endpoint.
func (c *Client) post(ctx context.Context, body []byte) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, c.transportError(ctx, 0, err)
	}
	return resp, nil
}

// statusError turns a non-200 response into a *provider.Error. The body is
// read only for our logs (it can hold provider internals, so it never
// reaches the client), and only up to a small cap.
func (c *Client) statusError(resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	e := &provider.Error{
		Provider:   c.id,
		Kind:       kindForStatus(resp.StatusCode),
		StatusCode: resp.StatusCode,
		Err:        fmt.Errorf("upstream status %d: %s", resp.StatusCode, bytes.TrimSpace(snippet)),
	}
	if e.Kind == provider.KindRateLimited {
		e.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return e
}

// maxErrorBodyBytes caps how much of an upstream error body is kept for logs.
const maxErrorBodyBytes = 2 << 10

// transportError classifies a failure where no usable response arrived:
// network errors, our deadline, the client leaving, or an unreadable body.
//
// The context's cause, not its Err, decides between timeout and departure:
// the gateway cancels streams with a cause that wraps
// context.DeadlineExceeded when one of its own timers fires (Err is then
// context.Canceled), while a client hanging up leaves context.Canceled.
func (c *Client) transportError(ctx context.Context, status int, err error) error {
	if ctx.Err() != nil {
		cause := context.Cause(ctx)
		if errors.Is(cause, context.DeadlineExceeded) {
			return &provider.Error{Provider: c.id, Kind: provider.KindTimeout, StatusCode: status,
				Err: fmt.Errorf("%w (%v)", err, cause)}
		}
		return context.Canceled // the client went away: not a provider failure
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &provider.Error{Provider: c.id, Kind: provider.KindTimeout, StatusCode: status, Err: err}
	}
	// Connection refused or reset, or a body that isn't valid JSON: the
	// provider is unhealthy, and another attempt (or provider) may succeed.
	return &provider.Error{Provider: c.id, Kind: provider.KindTransient, StatusCode: status, Err: err}
}

// kindForStatus maps a non-200 upstream status to a Kind (DESIGN.md §5.1).
func kindForStatus(status int) provider.Kind {
	switch {
	case status == http.StatusTooManyRequests:
		return provider.KindRateLimited
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return provider.KindFatal
	case status == http.StatusRequestTimeout:
		return provider.KindTimeout
	case status >= 400 && status < 500:
		return provider.KindClient
	default: // 5xx, and anything unexpected such as a 3xx
		return provider.KindTransient
	}
}

// parseRetryAfter reads a Retry-After header, which is either a number of
// seconds or an HTTP date. It returns 0 when the header is absent or invalid.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
