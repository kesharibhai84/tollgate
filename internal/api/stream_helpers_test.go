package api_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/sse"
)

// streamBody returns a streaming request whose user message is content. The
// mock answers "mock reply to: <content>", one word per chunk.
func streamBody(content string) string {
	return `{"model":"mock-model","stream":true,"messages":[{"role":"user","content":"` + content + `"}]}`
}

// openStream sends a streaming request and returns the response with its
// body still open. The client timeout bounds a gateway bug that never ends
// the stream.
func openStream(t *testing.T, gatewayURL, body string) *http.Response {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(gatewayURL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// event is one SSE event as the client received it.
type event struct {
	Data string
	At   time.Time // when the client read it
}

func (e event) isDone() bool { return e.Data == "[DONE]" }

// String keeps failure messages readable: only the data, not the timestamp.
func (e event) String() string { return e.Data }

// chunk parses the event as a chat chunk; ok is false if it isn't one.
func (e event) chunk() (c openai.ChatChunk, ok bool) {
	if e.isDone() || json.Unmarshal([]byte(e.Data), &c) != nil || c.Object != "chat.completion.chunk" {
		return c, false
	}
	return c, true
}

// readEvents reads events until the stream ends. It returns them with the
// error that ended the stream: io.EOF means the gateway ended the response
// cleanly.
func readEvents(t *testing.T, resp *http.Response) ([]event, error) {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d, Content-Type %q; want 200 text/event-stream; body: %s", resp.StatusCode, ct, b)
	}
	r := sse.NewReader(resp.Body)
	var out []event
	for {
		data, err := r.Next()
		if err != nil {
			return out, err
		}
		out = append(out, event{Data: string(data), At: time.Now()})
	}
}

// contentOf joins the content of every chunk, and counts the chunks that
// carried content.
func contentOf(events []event) (text string, chunks int) {
	var b strings.Builder
	for _, e := range events {
		if c, ok := e.chunk(); ok && c.HasContent() {
			chunks++
			for _, ch := range c.Choices {
				b.WriteString(ch.Delta.Content)
			}
		}
	}
	return b.String(), chunks
}

func requireCleanEnd(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want the gateway to end the response cleanly", err)
	}
}

// eventReader reads events one at a time, for tests that act mid-stream.
type eventReader struct {
	t *testing.T
	r *sse.Reader
}

func newEventReader(t *testing.T, resp *http.Response) *eventReader {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		t.Fatalf("status %d, Content-Type %q; want 200 text/event-stream", resp.StatusCode, ct)
	}
	return &eventReader{t: t, r: sse.NewReader(resp.Body)}
}

func (er *eventReader) next() event {
	er.t.Helper()
	data, err := er.r.Next()
	if err != nil {
		er.t.Fatalf("stream ended early: %v", err)
	}
	return event{Data: string(data), At: time.Now()}
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b
}

func decodeJSON(s string, v any) bool { return json.Unmarshal([]byte(s), v) == nil }
