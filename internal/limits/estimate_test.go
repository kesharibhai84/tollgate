package limits_test

import (
	"testing"

	"github.com/kesharibhai84/tollgate/internal/limits"
	"github.com/kesharibhai84/tollgate/internal/openai"
)

// The input bound is bytes, not characters: Japanese takes 3 bytes per
// character in UTF-8 and often about one token per character, which a
// "4 characters per token" estimate would undercount 4×.
func TestMaxInputTokensIsAByteBound(t *testing.T) {
	req := &openai.ChatRequest{Messages: []openai.Message{
		{Role: "system", Content: "be brief"}, // 8 bytes
		{Role: "user", Content: "こんにちは"},      // 5 characters, 15 bytes
	}}
	if got, want := limits.MaxInputTokens(req), int64(8+8+15+8); got != want {
		t.Errorf("MaxInputTokens = %d, want %d (bytes + 8 per message)", got, want)
	}
}

func TestMaxOutputTokens(t *testing.T) {
	a, b := 10, 20
	for _, c := range []struct {
		req  openai.ChatRequest
		want int64
	}{
		{openai.ChatRequest{}, 0},
		{openai.ChatRequest{MaxTokens: &a}, 10},
		{openai.ChatRequest{MaxTokens: &a, MaxCompletionTokens: &b}, 20}, // the newer name wins
	} {
		if got := limits.MaxOutputTokens(&c.req); got != c.want {
			t.Errorf("MaxOutputTokens(%+v) = %d, want %d", c.req, got, c.want)
		}
	}
}
