package store_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/store"
)

// The cost of decision 36 (exact search within one tenant and scope) as
// the scope grows, against the local Postgres:
//
//	go test -run x -bench SemanticNearest -benchtime 300x ./internal/store
//
// Other tenants' rows (100,000 of them) are in the table too, so the
// index has something to filter out.
func BenchmarkSemanticNearest(b *testing.B) {
	url := os.Getenv("TOLLGATE_TEST_DATABASE_URL")
	if url == "" {
		b.Skip("TOLLGATE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		b.Fatal(err)
	}
	run := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	noise := run + "-others"
	if err := db.FillSemantic(ctx, noise, scope("noise"), 100_000); err != nil {
		b.Fatal(err)
	}
	defer db.DeleteSemanticTenant(context.WithoutCancel(ctx), noise)
	for _, n := range []int{100, 1_000, 10_000, 50_000} {
		ten := fmt.Sprintf("%s-%d", run, n)
		if err := db.FillSemantic(ctx, ten, scope("s"), n); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			q := make([]float32, 768)
			for i := range q {
				q[i] = rand.Float32() - 0.5
			}
			var d []time.Duration
			for b.Loop() {
				t0 := time.Now()
				if _, err := db.Nearest(ctx, ten, scope("s"), q, 5); err != nil {
					b.Fatal(err)
				}
				d = append(d, time.Since(t0))
			}
			slices.Sort(d)
			b.ReportMetric(float64(d[len(d)/2].Microseconds())/1000, "p50-ms")
			b.ReportMetric(float64(d[len(d)*99/100].Microseconds())/1000, "p99-ms")
			b.ReportMetric(0, "ns/op")
		})
		_ = db.DeleteSemanticTenant(ctx, ten)
	}
}
