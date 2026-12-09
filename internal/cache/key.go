package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// keyVersion changes when the canonical form changes, so old entries are
// never read with a new meaning.
const keyVersion = 1

// generation is everything in a request that changes the answer
// (decision 33). stream, stream_options and user are not: a streamed
// request can be answered from a non-streamed one and back.
type generation struct {
	V           int              `json:"v"`
	Model       string           `json:"model"`
	Messages    []openai.Message `json:"messages"`
	Temperature *float64         `json:"temperature"` // nil (the provider's default) is not 0
	TopP        *float64         `json:"top_p"`
	MaxTokens   *int             `json:"max_tokens"`
	Stop        []string         `json:"stop"`
}

func generationOf(req *openai.ChatRequest, msgs []openai.Message) generation {
	g := generation{V: keyVersion, Model: req.Model, Messages: msgs, Temperature: req.Temperature,
		TopP: req.TopP, MaxTokens: req.MaxTokens, Stop: req.Stop}
	if req.MaxCompletionTokens != nil { // the newer name wins, as upstream
		g.MaxTokens = req.MaxCompletionTokens
	}
	if g.Messages == nil {
		g.Messages = []openai.Message{}
	}
	if g.Stop == nil {
		g.Stop = []string{} // absent and empty mean the same
	}
	return g
}

// hash is SHA-256 of g's JSON. Go encodes struct fields in declaration
// order, so the same request always gives the same bytes.
func hash(g generation) []byte {
	b, err := json.Marshal(g)
	if err != nil {
		panic("cache: encoding a request can't fail: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// ExactKey is the Redis key of req's exact entry for tenant. The tenant is
// a hash tag, as for the limits: everything of one tenant lives together.
func ExactKey(tenant string, req *openai.ChatRequest) string {
	return "cache:x:{" + tenant + "}:" + hex.EncodeToString(hash(generationOf(req, req.Messages)))
}

// singleTurn returns the final user message of a request made of system
// messages followed by exactly one user message; ok is false for anything
// else (decision 35).
func singleTurn(req *openai.ChatRequest) (user string, ok bool) {
	n := len(req.Messages)
	if n == 0 || req.Messages[n-1].Role != "user" {
		return "", false
	}
	for _, m := range req.Messages[:n-1] {
		if m.Role != "system" && m.Role != "developer" {
			return "", false
		}
	}
	return req.Messages[n-1].Content, true
}

// Scope is the semantic cache's scope key: everything in the request but
// the final user message (model, system prompt, parameters). Entries match
// only within one scope (decision 35).
func Scope(req *openai.ChatRequest) []byte {
	return hash(generationOf(req, req.Messages[:len(req.Messages)-1]))
}

// cacheable says whether a request may be answered from the cache under
// the tenant's settings (decision 32): one choice, and temperature 0
// unless the tenant caches sampled answers.
func cacheable(req *openai.ChatRequest, c policy.Cache) bool {
	if req.N != nil && *req.N != 1 {
		return false
	}
	if c.Sampled {
		return true
	}
	return req.Temperature != nil && *req.Temperature == 0
}
