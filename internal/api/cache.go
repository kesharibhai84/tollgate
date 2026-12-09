package api

import (
	"net/http"
	"strings"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/exec"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// serveHit answers from the cache (decision 39): the stored answer, as JSON
// or replayed as SSE, with the audit headers of the provider that produced
// it and no attempts. A hit costs nothing, so the budget isn't touched.
func (s *Server) serveHit(w http.ResponseWriter, req *openai.ChatRequest, hit *cache.Hit, tr *exec.Trace, d policy.Decision, clientWantsUsage bool) {
	tr.Provider, tr.Region, tr.Attempts = hit.Entry.Provider, hit.Entry.Region, 0
	resp := hit.Response(s.cfg.Clock.Now())
	auditHeaders(w, tr, d)
	w.Header().Set("X-Tollgate-Cache", string(hit.Kind))
	if !req.Stream {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	out := newSSEWriter(w, s.cfg.StreamIdleTimeout)
	defer out.close()
	for _, c := range replay(resp, clientWantsUsage) {
		if out.sendJSON(c) != nil {
			return // client gone
		}
	}
	_ = out.send([]byte("[DONE]"))
}

// replay turns a stored answer into the chunks a provider would have sent:
// the role, the content, the finish reason, and the usage if the client
// asked for it.
func replay(resp *openai.ChatResponse, withUsage bool) []openai.ChatChunk {
	ch := resp.Choices[0]
	finish := ch.FinishReason
	mk := func(d openai.Delta, fr *string) openai.ChatChunk {
		return openai.ChatChunk{ID: resp.ID, Object: "chat.completion.chunk", Created: resp.Created, Model: resp.Model,
			Choices: []openai.ChunkChoice{{Delta: d, FinishReason: fr}}}
	}
	out := []openai.ChatChunk{mk(openai.Delta{Role: "assistant"}, nil)}
	if ch.Message.Content != "" {
		out = append(out, mk(openai.Delta{Content: ch.Message.Content}, nil))
	}
	out = append(out, mk(openai.Delta{}, &finish))
	if withUsage && resp.Usage != nil {
		out = append(out, openai.ChatChunk{ID: resp.ID, Object: "chat.completion.chunk", Created: resp.Created,
			Model: resp.Model, Choices: []openai.ChunkChoice{}, Usage: resp.Usage})
	}
	return out
}

// answer collects a stream's chunks into the complete answer the cache
// stores. It is complete only if a finish reason arrived.
type answer struct {
	id, model string
	created   int64
	content   strings.Builder
	finish    string
}

func (a *answer) add(c *openai.ChatChunk) {
	if a.id == "" {
		a.id, a.model, a.created = c.ID, c.Model, c.Created
	}
	for _, ch := range c.Choices {
		a.content.WriteString(ch.Delta.Content)
		if ch.FinishReason != nil {
			a.finish = *ch.FinishReason
		}
	}
}

// response is the collected answer, or nil if it never finished.
func (a *answer) response(u *openai.Usage) *openai.ChatResponse {
	if a.finish == "" {
		return nil
	}
	return &openai.ChatResponse{ID: a.id, Object: "chat.completion", Created: a.created, Model: a.model,
		Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: a.content.String()}, FinishReason: a.finish}},
		Usage:   u}
}
