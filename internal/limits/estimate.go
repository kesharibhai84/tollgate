package limits

import "github.com/kesharibhai84/tollgate/internal/openai"

// perMessageTokens covers the tokens a chat template adds around each
// message (role markers, separators).
const perMessageTokens = 8

// MaxInputTokens is an upper bound on a request's input tokens: a token
// always covers at least one byte of UTF-8, so the byte count can't be
// exceeded by the text itself (decision 25). It overestimates English
// about 4×; reconcile refunds the difference.
func MaxInputTokens(req *openai.ChatRequest) int64 {
	n := int64(0)
	for _, m := range req.Messages {
		n += int64(len(m.Content)) + perMessageTokens
	}
	return n
}

// MaxOutputTokens is the request's output cap: max_completion_tokens, else
// max_tokens; 0 if neither is set.
func MaxOutputTokens(req *openai.ChatRequest) int64 {
	switch {
	case req.MaxCompletionTokens != nil:
		return int64(*req.MaxCompletionTokens)
	case req.MaxTokens != nil:
		return int64(*req.MaxTokens)
	}
	return 0
}
