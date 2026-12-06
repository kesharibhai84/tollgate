// Package openaicompat is a Provider for any upstream that speaks the OpenAI
// Chat Completions API: the mock, and later a local llama.cpp server.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

// Client calls one OpenAI-compatible upstream.
type Client struct {
	id      string
	baseURL string
	apiKey  string
	http    *http.Client
}

// New returns a client for the upstream at baseURL (without /v1). apiKey may
// be empty. hc must not have a Timeout set: deadlines come from the ctx
// passed to Chat, so one place controls them.
func New(id, baseURL, apiKey string, hc *http.Client) *Client {
	return &Client{id: id, baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, http: hc}
}

// ID implements provider.Provider.
func (c *Client) ID() string { return c.id }

// Chat implements provider.Provider.
//
// STAGE 1 (in progress): only the success path is implemented. Classifying
// failures into provider.Error kinds is written after the failure tests in
// internal/api/handler_failure_test.go exist.
func (c *Client) Chat(ctx context.Context, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	var out openai.ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode upstream response: %w", err)
	}
	return &out, nil
}
