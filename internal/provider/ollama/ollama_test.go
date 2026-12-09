package ollama_test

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

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/ollama"
)

// fakeOllama answers every request with status and body, and records the
// request body it received.
func fakeOllama(t *testing.T, status int, body string) (*ollama.Client, *map[string]any) {
	t.Helper()
	got := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Errorf("path = %s, want /api/chat", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return ollama.New("ollama", srv.URL, "llama3.2:1b", srv.Client()), &got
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
	return &openai.ChatRequest{Model: "local", Messages: []openai.Message{
		{Role: "system", Content: "be brief"}, {Role: "user", Content: "Say hi"}}}
}

func TestRequestTranslation(t *testing.T) {
	c, got := fakeOllama(t, 200, fixture(t, "chat_ok.json"))
	req := request()
	req.Temperature = ptr(0.0) // an explicit 0 must be sent, not dropped
	req.MaxTokens = ptr(100)
	req.MaxCompletionTokens = ptr(5) // the newer name wins
	req.Stop = openai.Stop{"\n"}

	if _, err := c.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	b, _ := json.Marshal(*got)
	want := `{"messages":[{"content":"be brief","role":"system"},{"content":"Say hi","role":"user"}],"model":"llama3.2:1b","options":{"num_predict":5,"stop":["\n"],"temperature":0},"stream":false}`
	if string(b) != want {
		t.Errorf("sent  %s\nwant  %s", b, want)
	}
}

func TestChat(t *testing.T) {
	c, _ := fakeOllama(t, 200, fixture(t, "chat_ok.json"))

	resp, err := c.Chat(context.Background(), request())

	if err != nil {
		t.Fatal(err)
	}
	ch := resp.Choices[0]
	if ch.Message.Content != "Hi. How can I" || ch.Message.Role != "assistant" || ch.FinishReason != "length" {
		t.Errorf("choice = %+v", ch)
	}
	if u := resp.Usage; u == nil || u.PromptTokens != 27 || u.CompletionTokens != 5 || u.TotalTokens != 32 {
		t.Errorf("usage = %+v, want 27 + 5 = 32", resp.Usage)
	}
	if !strings.HasPrefix(resp.ID, "chatcmpl-") || resp.Object != "chat.completion" || resp.Model != "llama3.2:1b" {
		t.Errorf("envelope = %q %q %q", resp.ID, resp.Object, resp.Model)
	}
}

func TestStream(t *testing.T) {
	c, got := fakeOllama(t, 200, fixture(t, "stream_ok.ndjson"))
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

	if (*got)["stream"] != true {
		t.Errorf("request stream = %v, want true", (*got)["stream"])
	}
	// "Hello", ".", the done line (finish_reason), then the usage chunk.
	if len(chunks) != 4 {
		t.Fatalf("got %d chunks, want 4", len(chunks))
	}
	if d := chunks[0].Choices[0].Delta; d.Role != "assistant" || d.Content != "Hello" {
		t.Errorf("first delta = %+v, want role and the first content together", d)
	}
	if d := chunks[1].Choices[0].Delta; d.Role != "" || d.Content != "." {
		t.Errorf("second delta = %+v", d)
	}
	if fr := chunks[2].Choices[0].FinishReason; fr == nil || *fr != "stop" {
		t.Errorf("finish chunk = %+v", chunks[2].Choices[0])
	}
	if u := chunks[3].Usage; u == nil || u.PromptTokens != 32 || u.CompletionTokens != 3 || len(chunks[3].Choices) != 0 {
		t.Errorf("usage chunk = %+v", chunks[3])
	}
	for _, ch := range chunks {
		if ch.ID != chunks[0].ID || ch.Object != "chat.completion.chunk" {
			t.Errorf("chunk envelope %q %q differs from the first chunk's", ch.ID, ch.Object)
		}
	}
}

func TestFailures(t *testing.T) {
	ok := strings.Split(strings.TrimSpace(fixture(t, "stream_ok.ndjson")), "\n")
	cases := []struct {
		name   string
		status int
		body   string
		want   provider.Kind
	}{
		{"unknown model (404)", 404, fixture(t, "error_404.json"), provider.KindClient},
		{"server error (500)", 500, `{"error":"boom"}`, provider.KindTransient},
		{"cut before done", 200, ok[0] + "\n" + ok[1] + "\n", provider.KindTransient},
		{"error line mid-stream", 200, ok[0] + "\n" + `{"error":"out of memory"}` + "\n", provider.KindTransient},
		{"malformed line", 200, ok[0] + "\n{not json\n", provider.KindTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeOllama(t, tc.status, tc.body)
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
		})
	}
}

func TestEmbed(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"model":"nomic-embed-text","embeddings":[[0.6,0.8],[1,0]]}`)
	}))
	defer srv.Close()
	e := ollama.NewEmbedder("embed", srv.URL+"/", "nomic-embed-text", "search_query: ", srv.Client())
	vs, err := e.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 || vs[0][1] != 0.8 {
		t.Errorf("vectors = %v", vs)
	}
	if in, _ := got["input"].([]any); len(in) != 2 || in[0] != "search_query: a" || got["model"] != "nomic-embed-text" {
		t.Errorf("request = %v, want the prefix on every input", got)
	}
}

func TestEmbedFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"server error":    {500, `{"error":"boom"}`},
		"wrong count":     {200, `{"embeddings":[[1]]}`},
		"not json":        {200, `nope`},
		"model not found": {404, `{"error":"model not found"}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := ollama.NewEmbedder("embed", srv.URL, "m", "", srv.Client()).Embed(context.Background(), []string{"a", "b"})
			var pe *provider.Error
			if !errors.As(err, &pe) || pe.Provider != "embed" {
				t.Fatalf("err = %v, want a provider.Error from embed", err)
			}
		})
	}
}
