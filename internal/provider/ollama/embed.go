package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/kesharibhai84/tollgate/internal/provider"
)

// Embedder calls Ollama's /api/embed, for the semantic cache (decision 37).
type Embedder struct {
	id, url, model, prefix string
	http                   *http.Client
}

// NewEmbedder returns an embedder for model on the Ollama server at
// baseURL. prefix is put before every text: nomic-embed-text is trained
// with task prefixes such as "search_query: " (the eval in
// eval/semantic-cache compares them). hc must not have a Timeout.
func NewEmbedder(id, baseURL, model, prefix string, hc *http.Client) *Embedder {
	return &Embedder{id: id, url: strings.TrimRight(baseURL, "/") + "/api/embed", model: model, prefix: prefix, http: hc}
}

// ID implements provider.Embedder.
func (e *Embedder) ID() string { return e.id }

// Embed implements provider.Embedder.
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	in := make([]string, len(texts))
	for i, t := range texts {
		in[i] = e.prefix + t
	}
	resp, err := postJSON(ctx, e.http, e.id, e.url, struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{e.model, in})
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.Drain(resp.Body)
		resp.Body.Close()
	}()
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, provider.TransportError(ctx, e.id, resp.StatusCode, fmt.Errorf("decode embeddings: %w", err))
	}
	if len(out.Embeddings) != len(texts) {
		return nil, &provider.Error{Provider: e.id, Kind: provider.KindTransient, StatusCode: resp.StatusCode,
			Err: fmt.Errorf("%d embeddings for %d texts", len(out.Embeddings), len(texts))}
	}
	return out.Embeddings, nil
}
