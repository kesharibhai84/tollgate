package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

func TestChatCompletionSuccess(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	resp, body := postChat(t, env.GatewayURL, validBody)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if resp.Header.Get("X-Request-Id") == "" {
		t.Error("missing X-Request-Id header")
	}
	var out openai.ChatResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Model != "mock-model" || out.Object != "chat.completion" {
		t.Errorf("model = %q, object = %q", out.Model, out.Object)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "mock reply to: hello" {
		t.Errorf("choices = %+v", out.Choices)
	}
	if out.Usage == nil || out.Usage.TotalTokens == 0 {
		t.Errorf("usage = %+v, want token counts passed through", out.Usage)
	}
	if got := env.Mock.Stats().Requests; got != 1 {
		t.Errorf("mock saw %d requests, want 1", got)
	}
}

func TestRequestIDsAreUnique(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	r1, _ := postChat(t, env.GatewayURL, validBody)
	r2, _ := postChat(t, env.GatewayURL, validBody)
	if r1.Header.Get("X-Request-Id") == r2.Header.Get("X-Request-Id") {
		t.Errorf("two requests got the same X-Request-Id %q", r1.Header.Get("X-Request-Id"))
	}
}

func TestHealthz(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	resp, err := http.Get(env.GatewayURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}
