package gemini_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/gemini"
)

const testKey = "test-key-not-real"

type captured struct {
	path, query, key string
	body             map[string]any
}

// fakeGemini answers every request with status and body, and records what
// the adapter sent.
func fakeGemini(t *testing.T, status int, body string) (*gemini.Client, *captured) {
	t.Helper()
	got := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.query, got.key = r.URL.Path, r.URL.RawQuery, r.Header.Get("x-goog-api-key")
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return gemini.New("gemini", srv.URL, "gemini-3.5-flash-lite", testKey, srv.Client()), got
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func ptr[T any](v T) *T { return &v }

func request() *openai.ChatRequest {
	return &openai.ChatRequest{Model: "gemini-3.5-flash-lite", Messages: []openai.Message{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "Hi"},
		{Role: "assistant", Content: "Hello."},
		{Role: "user", Content: "Name one primary color."},
	}}
}

func TestRequestTranslation(t *testing.T) {
	c, got := fakeGemini(t, 200, fixture(t, "chat_ok.json"))
	req := request()
	req.Temperature = ptr(0.0)
	req.MaxTokens = ptr(40)
	req.Stop = openai.Stop{"END"}

	if _, err := c.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	if got.path != "/models/gemini-3.5-flash-lite:generateContent" {
		t.Errorf("path = %s", got.path)
	}
	if got.key != testKey || strings.Contains(got.query, testKey) {
		t.Errorf("key must be in the x-goog-api-key header only (header %q, query %q)", got.key, got.query)
	}
	b, _ := json.Marshal(got.body)
	want := `{"contents":[{"parts":[{"text":"Hi"}],"role":"user"},{"parts":[{"text":"Hello."}],"role":"model"},{"parts":[{"text":"Name one primary color."}],"role":"user"}],"generationConfig":{"maxOutputTokens":40,"stopSequences":["END"],"temperature":0},"systemInstruction":{"parts":[{"text":"Be brief."}]}}`
	if string(b) != want {
		t.Errorf("sent  %s\nwant  %s", b, want)
	}
}

func TestChat(t *testing.T) {
	c, _ := fakeGemini(t, 200, fixture(t, "chat_ok.json"))

	resp, err := c.Chat(context.Background(), request())

	if err != nil {
		t.Fatal(err)
	}
	if ch := resp.Choices[0]; ch.Message.Content != "Red." || ch.FinishReason != "stop" || ch.Message.Role != "assistant" {
		t.Errorf("choice = %+v", ch)
	}
	if u := resp.Usage; u == nil || u.PromptTokens != 9 || u.CompletionTokens != 2 || u.TotalTokens != 11 {
		t.Errorf("usage = %+v, want 9 + 2 = 11", resp.Usage)
	}
	if resp.Model != "gemini-3.5-flash-lite" || resp.Object != "chat.completion" {
		t.Errorf("envelope = %q %q", resp.Model, resp.Object)
	}
}

// Recorded: with a tiny budget the model produced no text at all.
func TestChatOutOfTokensBeforeAnyText(t *testing.T) {
	c, _ := fakeGemini(t, 200, fixture(t, "chat_max_tokens.json"))

	resp, err := c.Chat(context.Background(), request())

	if err != nil {
		t.Fatal(err)
	}
	if ch := resp.Choices[0]; ch.Message.Content != "" || ch.FinishReason != "length" {
		t.Errorf("choice = %+v, want empty content and finish_reason length", ch)
	}
}

func TestStream(t *testing.T) {
	c, got := fakeGemini(t, 200, fixture(t, "stream_ok.sse"))
	req := request()
	req.StreamOptions = &openai.StreamOptions{IncludeUsage: true}

	s, err := c.ChatStream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var chunks []*openai.ChatChunk
	for {
		ch, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, ch)
	}

	if got.path != "/models/gemini-3.5-flash-lite:streamGenerateContent" || got.query != "alt=sse" {
		t.Errorf("url = %s?%s", got.path, got.query)
	}
	// 4 recorded events (the last has no text, only finishReason), then usage.
	if len(chunks) != 5 {
		t.Fatalf("got %d chunks, want 5", len(chunks))
	}
	var text strings.Builder
	for _, ch := range chunks[:4] {
		text.WriteString(ch.Choices[0].Delta.Content)
	}
	if text.String() != "1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20" {
		t.Errorf("content = %q", text.String())
	}
	if chunks[0].Choices[0].Delta.Role != "assistant" || chunks[1].Choices[0].Delta.Role != "" {
		t.Errorf("role must be on the first chunk only")
	}
	if fr := chunks[3].Choices[0].FinishReason; fr == nil || *fr != "stop" || chunks[3].HasContent() {
		t.Errorf("finish chunk = %+v", chunks[3].Choices[0])
	}
	// Usage is cumulative in the recording: the last event's counts are the total.
	if u := chunks[4].Usage; u == nil || u.PromptTokens != 17 || u.CompletionTokens != 50 || len(chunks[4].Choices) != 0 {
		t.Errorf("usage chunk = %+v", chunks[4])
	}
}

func TestFailures(t *testing.T) {
	// Gemini ends lines with \r\n (see the recording), so events are
	// separated by \r\n\r\n; the test bodies below keep that framing.
	const sep = "\r\n\r\n"
	events := strings.Split(strings.TrimSpace(fixture(t, "stream_ok.sse")), sep)
	// Not recorded (we can't safely trigger these on a personal key): bodies
	// in the shape of Google's documented google.rpc.Status errors.
	const rateLimited = `{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"32s"}]}}`
	const badKey = `{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`

	cases := []struct {
		name       string
		status     int
		body       string
		want       provider.Kind
		retryAfter time.Duration
	}{
		{"unknown model (recorded 404)", 404, fixture(t, "error_404.json"), provider.KindClient, 0},
		{"rate limited, delay in RetryInfo", 429, rateLimited, provider.KindRateLimited, 32 * time.Second},
		{"invalid API key is fatal, not a bad request", 400, badKey, provider.KindFatal, 0},
		{"server error", 503, `{"error":{"code":503,"status":"UNAVAILABLE"}}`, provider.KindTransient, 0},
		{"cut before finishReason", 200, events[0] + sep + events[1] + sep, provider.KindTransient, 0},
		{"malformed event", 200, events[0] + sep + "data: {not json" + sep, provider.KindTransient, 0},
		{"error event mid-stream", 200, events[0] + sep + `data: {"error":{"code":500,"message":"internal","status":"INTERNAL"}}` + sep, provider.KindTransient, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeGemini(t, tc.status, tc.body)
			s, err := c.ChatStream(context.Background(), request())
			if err == nil {
				defer s.Close()
				for err == nil {
					_, err = s.Recv()
				}
			}
			var pErr *provider.Error
			if !errors.As(err, &pErr) || pErr.Kind != tc.want {
				t.Fatalf("err = %v, want a %v *provider.Error", err, tc.want)
			}
			if pErr.RetryAfter != tc.retryAfter {
				t.Errorf("RetryAfter = %v, want %v", pErr.RetryAfter, tc.retryAfter)
			}
		})
	}
}
