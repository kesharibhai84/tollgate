package mockllm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
)

const chatBody = `{"model":"mock-model","messages":[{"role":"user","content":"hello there"}]}`

func post(t *testing.T, ctx context.Context, url string, hdr map[string]string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(chatBody))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return http.DefaultClient.Do(req)
}

func TestDefaultScenarioReturnsCompletion(t *testing.T) {
	m := mockllm.New()
	srv := httptest.NewServer(m)
	defer srv.Close()

	resp, err := post(t, t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out openai.ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if got := out.Choices[0].Message.Content; got != "mock reply to: hello there" {
		t.Errorf("content = %q", got)
	}
	if out.Usage == nil || out.Usage.PromptTokens != 2 || out.Usage.TotalTokens != out.Usage.PromptTokens+out.Usage.CompletionTokens {
		t.Errorf("usage = %+v", out.Usage)
	}
	if got := m.Stats().Requests; got != 1 {
		t.Errorf("Requests = %d, want 1", got)
	}
}

func TestStatusScenarioSendsRetryAfter(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{Status: 429, RetryAfter: "7"})
	srv := httptest.NewServer(m)
	defer srv.Close()

	resp, err := post(t, t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("status = %d, Retry-After = %q; want 429, 7", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestHeaderOverridesScenario(t *testing.T) {
	m := mockllm.New()
	srv := httptest.NewServer(m)
	defer srv.Close()

	resp, err := post(t, t.Context(), srv.URL, map[string]string{"X-Mock-Status": "503"})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
}

func TestRawBodyIsSentVerbatim(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{RawBody: "{not json"})
	srv := httptest.NewServer(m)
	defer srv.Close()

	resp, err := post(t, t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "{not json" {
		t.Fatalf("status = %d, body = %q", resp.StatusCode, b)
	}
}

// The gateway's timeout tests rely on this: when the caller abandons a slow
// request, the mock must count it as cancelled.
func TestCallerCancellationIsCounted(t *testing.T) {
	m := mockllm.New()
	m.SetScenario(mockllm.Scenario{Hang: true})
	srv := httptest.NewServer(m)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := post(t, ctx, srv.URL, nil); err == nil {
		t.Fatal("expected the request to fail when its context expired")
	}

	deadline := time.Now().Add(2 * time.Second)
	for m.Stats().Cancelled != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("Cancelled = %d, want 1", m.Stats().Cancelled)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAdminScenarioRejectsUnknownFields(t *testing.T) {
	m := mockllm.New()
	srv := httptest.NewServer(m)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/admin/scenario", strings.NewReader(`{"stauts":500}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a typo'd field", resp.StatusCode)
	}
}
