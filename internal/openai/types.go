// Package openai defines the subset of the OpenAI Chat Completions wire format
// that the gateway accepts and returns.
//
// These types are also the gateway's canonical request shape: every provider
// adapter translates from them to its provider's native API, so the rest of
// the gateway never deals with provider-specific formats.
package openai

import (
	"encoding/json"
	"errors"
)

// ChatRequest is the body of POST /v1/chat/completions.
//
// Optional numeric fields are pointers so that "not sent" can be told apart
// from an explicit zero (temperature: 0 is meaningful and common).
type ChatRequest struct {
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	Temperature         *float64       `json:"temperature,omitempty"`
	TopP                *float64       `json:"top_p,omitempty"`
	MaxTokens           *int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int           `json:"max_completion_tokens,omitempty"`
	Stop                Stop           `json:"stop,omitempty"`
	Stream              bool           `json:"stream,omitempty"`
	StreamOptions       *StreamOptions `json:"stream_options,omitempty"`
	User                string         `json:"user,omitempty"`
	N                   *int           `json:"n,omitempty"`
}

// Message is one turn of the conversation. Only plain-text content is
// supported; multi-part (vision) content is a non-goal for v1.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

// StreamOptions controls streaming behaviour.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// Stop holds stop sequences. On the wire OpenAI accepts either a single
// string or an array of strings, so it needs a custom unmarshaller.
type Stop []string

// UnmarshalJSON accepts null, "a string" or ["several", "strings"].
func (s *Stop) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = Stop{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("stop must be a string or an array of strings")
	}
	*s = many
	return nil
}

// ChatResponse is a non-streaming chat completion.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"` // always "chat.completion"
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice is one generated answer. The gateway only supports n = 1, so a
// response always has exactly one.
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Usage reports token counts. Metering and budgets are built on these.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ErrorResponse is the error envelope OpenAI SDKs parse. Matching it exactly
// is what makes client-side error handling work unchanged against the gateway.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the inner error object. Param and Code serialise as null when
// unset, as OpenAI's do.
type ErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

// Values for ErrorBody.Type.
const (
	ErrTypeInvalidRequest = "invalid_request_error"
	ErrTypeServer         = "server_error"
)
