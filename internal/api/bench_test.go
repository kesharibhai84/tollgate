package api_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/api"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// stubProvider answers instantly from memory, so the benchmark measures only
// the gateway's own work: read the body, validate, call, encode the reply.
type stubProvider struct{ resp *openai.ChatResponse }

func (p stubProvider) ID() string { return "stub" }
func (p stubProvider) Chat(context.Context, *openai.ChatRequest) (*openai.ChatResponse, error) {
	return p.resp, nil
}
func (p stubProvider) ChatStream(context.Context, *openai.ChatRequest) (provider.Stream, error) {
	return nil, errors.New("stubProvider does not stream")
}

// BenchmarkGatewayOverhead is the Stage 1 overhead metric: the cost of one
// non-streaming request through the full handler chain (request ID, panic
// recovery, routing, decode, validation, deadline, encode), with no network.
func BenchmarkGatewayOverhead(b *testing.B) {
	resp := &openai.ChatResponse{
		ID: "chatcmpl-bench", Object: "chat.completion", Model: "mock-model",
		Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: "mock reply to: hello"}, FinishReason: "stop"}},
		Usage:   &openai.Usage{PromptTokens: 1, CompletionTokens: 4, TotalTokens: 5},
	}
	models := map[string]provider.Provider{"mock-model": stubProvider{resp}}
	h := api.New(defaultConfig(), models, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()

	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(validBody))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status = %d: %s", w.Code, w.Body)
		}
	}
}
