package policy_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

// benchSnapshot has 100 tenants, so lookups aren't measured on a toy map.
func benchSnapshot(b *testing.B) *policy.Snapshot {
	b.Helper()
	ps := []*policy.Policy{}
	for i := range 100 {
		ps = append(ps, &policy.Policy{Tenant: fmt.Sprintf("tenant-%d", i), Residency: policy.Residency{
			AllowedRegions: []string{"jp", "local"}, DenyProviders: []string{"gemini"}}})
	}
	s, err := policy.NewSnapshot(ps...)
	if err != nil {
		b.Fatal(err)
	}
	return s
}

// Evaluate runs once per request.
func BenchmarkEvaluate(b *testing.B) {
	s := benchSnapshot(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Evaluate("tenant-42"); err != nil {
			b.Fatal(err)
		}
	}
}

// Allows runs once per candidate per request.
func BenchmarkAllows(b *testing.B) {
	d, _ := benchSnapshot(b).Evaluate("tenant-42")
	b.ReportAllocs()
	for b.Loop() {
		if !d.Allows("mock-jp", "jp") {
			b.Fatal("refused")
		}
	}
}

// The guard runs on every upstream call: pinned check, live snapshot load,
// live evaluation and check.
func BenchmarkGuardCheck(b *testing.B) {
	st := policy.NewStore()
	s := benchSnapshot(b)
	st.Set(s)
	d, _ := s.Evaluate("tenant-42")
	ctx := policy.WithDecision(context.Background(), d)
	g := policy.Guard(&countingProvider{id: "mock-jp"}, "jp", st, nil)
	req := &openai.ChatRequest{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := g.Chat(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
