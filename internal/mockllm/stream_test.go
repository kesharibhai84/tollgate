package mockllm_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/sse"
)

const streamBody = `{"model":"mock-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello there"}]}`

// openStream starts a streaming request and returns an SSE reader over it.
func openStream(t *testing.T, ctx context.Context, m *mockllm.Server) *sse.Reader {
	t.Helper()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		t.Fatalf("status %d, Content-Type %q; want 200 text/event-stream", resp.StatusCode, ct)
	}
	return sse.NewReader(resp.Body)
}

// readEvents reads until the stream ends and returns the raw event data and
// the error that ended it (io.EOF for a clean end).
func readEvents(r *sse.Reader) ([]string, error) {
	var out []string
	for {
		data, err := r.Next()
		if err != nil {
			return out, err
		}
		out = append(out, string(data))
	}
}

func chunk(t *testing.T, data string) openai.ChatChunk {
	t.Helper()
	var c openai.ChatChunk
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		t.Fatalf("not a chunk: %v: %s", err, data)
	}
	return c
}

func TestStreamSendsOpenAIShapedChunks(t *testing.T) {
	events, err := readEvents(openStream(t, t.Context(), mockllm.New()))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want a clean end", err)
	}
	// role, one chunk per word, finish, usage, [DONE]
	if len(events) < 4 || events[len(events)-1] != "[DONE]" {
		t.Fatalf("events = %q, want chunks ending in [DONE]", events)
	}
	if c := chunk(t, events[0]); c.Choices[0].Delta.Role != "assistant" || c.HasContent() {
		t.Errorf("first chunk = %s, want role only", events[0])
	}
	var text strings.Builder
	for _, e := range events[1 : len(events)-3] {
		text.WriteString(chunk(t, e).Choices[0].Delta.Content)
	}
	if text.String() != "mock reply to: hello there" {
		t.Errorf("content = %q", text.String())
	}
	if c := chunk(t, events[len(events)-3]); c.Choices[0].FinishReason == nil || *c.Choices[0].FinishReason != "stop" {
		t.Errorf("finish chunk = %s", events[len(events)-3])
	}
	if c := chunk(t, events[len(events)-2]); c.Usage == nil || len(c.Choices) != 0 || c.Usage.PromptTokens != 2 {
		t.Errorf("usage chunk = %s", events[len(events)-2])
	}
}

func TestStreamFailAfterChunksDropsTheConnection(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{FailAfterChunks: mockllm.Chunks(2)})
	events, err := readEvents(openStream(t, t.Context(), m))
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want a broken connection", err)
	}
	if len(events) != 3 { // role + 2 content chunks
		t.Errorf("got %d events before the drop, want 3: %q", len(events), events)
	}
}

func TestStreamMalformedChunk(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{MalformedAfterChunks: mockllm.Chunks(1)})
	events, err := readEvents(openStream(t, t.Context(), m))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want a clean end after the bad chunk", err)
	}
	if len(events) != 3 || events[2] != "{this is not json" {
		t.Errorf("events = %q, want role, 1 content chunk, then the malformed one", events)
	}
}

// The gateway's mid-stream cancellation tests rely on this.
func TestStreamHangCountsCancellation(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{HangAfterChunks: mockllm.Chunks(1)})
	ctx, cancel := context.WithCancel(t.Context())
	r := openStream(t, ctx, m)
	for range 2 { // role + 1 content chunk, then the mock hangs
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
	}
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for m.Stats().Cancelled != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("Cancelled = %d, want 1", m.Stats().Cancelled)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
