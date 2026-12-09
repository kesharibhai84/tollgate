package store_test

import (
	"crypto/sha256"
	"math"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/openai"
)

// unit returns a 768-dimensional unit vector in the plane of the first two
// axes, at angle degrees: the similarity of two is cos(difference).
func unit(degrees float64) []float32 {
	v := make([]float32, 768)
	r := degrees * math.Pi / 180
	v[0], v[1] = float32(math.Cos(r)), float32(math.Sin(r))
	return v
}

func entry(text string) cache.Entry {
	return cache.Entry{Provider: "mock-jp", Region: "jp", Created: time.Now().UTC(),
		Response: &openai.ChatResponse{Object: "chat.completion",
			Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: text}, FinishReason: "stop"}}}}
}

func scope(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func TestSemanticNearest(t *testing.T) {
	db, ctx := openDB(t), t.Context()
	ten, other := tenant(t), tenant(t)+"-other"
	for _, r := range []struct {
		tenant, scope string
		deg           float64
		text          string
	}{
		{ten, "s", 0, "a"},
		{ten, "s", 10, "b"},
		{ten, "s", 60, "c"},
		{ten, "s2", 1, "other scope"},
		{other, "s", 1, "other tenant"},
	} {
		if err := db.Insert(ctx, r.tenant, scope(r.scope), unit(r.deg), entry(r.text), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	ms, err := db.Nearest(ctx, ten, scope("s"), unit(2), 5)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range ms {
		got = append(got, m.Entry.Response.Choices[0].Message.Content)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("matches %v, want [a b c]: most similar first, only this tenant and scope", got)
	}
	if want := math.Cos(2 * math.Pi / 180); math.Abs(ms[0].Similarity-want) > 1e-6 {
		t.Errorf("similarity %v, want %v", ms[0].Similarity, want)
	}
	if ms[0].Entry.Provider != "mock-jp" || ms[0].Entry.Region != "jp" {
		t.Errorf("entry %+v lost its provenance", ms[0].Entry)
	}
}

func TestSemanticExpiryAndPrune(t *testing.T) {
	db, ctx := openDB(t), t.Context()
	ten := tenant(t)
	if err := db.Insert(ctx, ten, scope("s"), unit(0), entry("short"), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	ms, err := db.Nearest(ctx, ten, scope("s"), unit(0), 5)
	if err != nil || len(ms) != 0 {
		t.Fatalf("expired entry returned: %v, %v", ms, err)
	}
	n, err := db.PruneSemantic(ctx, 1000)
	if err != nil || n < 1 {
		t.Fatalf("pruned %d, err %v; want >= 1", n, err)
	}
}
