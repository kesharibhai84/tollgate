package api

import (
	"encoding/json"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

const benchBody = `{"model":"mock-model","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"temperature":0.2,"max_tokens":64}`

// BenchmarkDecodeChatRequest is our decode: a pass to check field names
// against the allow-list, a typed pass, then validation.
func BenchmarkDecodeChatRequest(b *testing.B) {
	body := []byte(benchBody)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeChatRequest(body); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeSinglePass is the baseline: one json.Unmarshal into the
// struct, no allow-list. The difference is the price of naming unknown
// fields in error.param (NOTES.md, "decoded twice").
func BenchmarkDecodeSinglePass(b *testing.B) {
	body := []byte(benchBody)
	b.ReportAllocs()
	for b.Loop() {
		var req openai.ChatRequest
		if err := json.Unmarshal(body, &req); err != nil {
			b.Fatal(err)
		}
	}
}
