// Command semantic-cache measures the semantic cache's threshold on a
// dataset of labelled question pairs (DESIGN.md §6.7, PLAN
// Stage 6), and writes the curve, a chart and a summary:
//
//	go run ./eval/semantic-cache        (or: make eval-cache)
//
// Every pair is embedded with the gateway's own Ollama client, for each
// candidate embedder (model and task prefix). For each threshold it counts:
//
//   - true hits:  "hit" pairs (paraphrases) at or above the threshold
//   - false hits: "miss" pairs (hard negatives) at or above the threshold
//
// The chosen threshold is the one with the most true hits (at least one)
// whose false-hit rate is at most -target (1%), on the English pairs. If
// none qualifies, the report says so and goes on at the best-separating
// threshold, labelled unsafe, to show what such a cache would get wrong. The Japanese pairs
// are reported separately: the embedder is trained mostly on English.
//
// Then a synthetic Zipf-distributed workload runs through the real cache
// code (internal/cache) to show the hit rate the threshold buys, and how
// many answers it serves to the wrong question.
package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kesharibhai84/tollgate/internal/cache"
	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/policy"
	"github.com/kesharibhai84/tollgate/internal/provider/ollama"
)

type pair struct {
	ID       int    `json:"id"`
	Label    string `json:"label"` // hit | miss
	Category string `json:"category"`
	Lang     string `json:"lang"`
	A        string `json:"a"`
	B        string `json:"b"`
	Reviewed bool   `json:"reviewed"`
	// Who checked the label: "claude" (the pairs' author, so not an
	// independent check) or a person's handle.
	ReviewedBy string `json:"reviewed_by,omitempty"`
}

// Thresholds swept: 0.800 to 0.990 in steps of 0.005, as integers in
// thousandths so the grid is exact.
var grid = func() []int {
	var g []int
	for t := 800; t <= 995; t += 5 {
		g = append(g, t)
	}
	return g
}()

func main() {
	data := flag.String("data", "eval/semantic-cache/pairs.jsonl", "labelled pairs (JSONL)")
	out := flag.String("out", "eval/semantic-cache/results", "output directory")
	base := flag.String("ollama", "http://127.0.0.1:11434", "Ollama base URL")
	candidates := flag.String("candidates", defaultCandidates, "model|prefix pairs to compare, separated by ;")
	target := flag.Float64("target", 0.01, "maximum false-hit rate")
	requests := flag.Int("requests", 10000, "requests in the Zipf workload")
	flag.Parse()

	pairs, err := load(*data)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}
	unreviewed, byClaude := 0, 0
	for _, p := range pairs {
		switch {
		case !p.Reviewed:
			unreviewed++
		case p.ReviewedBy == "claude":
			byClaude++
		}
	}

	ctx := context.Background()
	hc := &http.Client{}
	var runs []run
	for _, cand := range strings.Split(*candidates, ";") {
		model, prefix, ok := strings.Cut(cand, "|")
		if !ok {
			log.Fatalf("candidate %q: want model|prefix", cand)
		}
		e := ollama.NewEmbedder("eval", *base, model, prefix, hc)
		vecs, err := embedAll(ctx, e, pairs)
		if err != nil {
			log.Fatalf("embedding with %s: %v (is Ollama running? ollama pull %s)", cand, err, model)
		}
		sims := map[int]float64{}
		for _, p := range pairs {
			sims[p.ID] = cache.Cosine(vecs[p.A], vecs[p.B])
		}
		runs = append(runs, run{model: model, prefix: prefix, sims: sims, vecs: vecs,
			pick: choose(pairs, sims, "en", *target, nil), sep: separation(pairs, sims), auc: auc(pairs, sims, "en")})
	}
	// The candidate with the most true hits under the target. If none meets
	// it, the report goes on at the best-separating candidate and threshold,
	// labelled unsafe, to show what a semantic cache would get wrong.
	best, safe := 0, false
	for i, r := range runs {
		if r.pick.threshold > 0 && (!safe || r.pick.trueHits > runs[best].pick.trueHits) {
			best, safe = i, true
		}
	}
	if !safe {
		for i, r := range runs {
			if r.sep.j() > runs[best].sep.j() {
				best = i
			}
		}
	}
	chosen := runs[best]
	ref := chosen.pick
	if !safe {
		ref = chosen.sep
	}

	// Outputs.
	var curve [][]string
	for _, r := range runs {
		for _, t := range grid {
			c := count(pairs, r.sims, "en", t, nil)
			curve = append(curve, []string{r.model, strings.TrimSpace(r.prefix), th(t), f4(c.tpr()), f4(c.fpr()),
				strconv.Itoa(c.tp), strconv.Itoa(c.fp), strconv.Itoa(c.pos), strconv.Itoa(c.neg)})
		}
	}
	must(writeCSV(filepath.Join(*out, "curve.csv"),
		[]string{"model", "prefix", "threshold", "true_hit_rate", "false_hit_rate", "true_hits", "false_hits", "hit_pairs", "miss_pairs"}, curve))
	var scored [][]string
	for _, p := range pairs {
		row := []string{strconv.Itoa(p.ID), p.Label, p.Category, p.Lang}
		for _, r := range runs {
			row = append(row, f4(r.sims[p.ID]))
		}
		scored = append(scored, append(row, p.A, p.B))
	}
	header := []string{"id", "label", "category", "lang"}
	for _, r := range runs {
		header = append(header, "sim:"+r.name())
	}
	must(writeCSV(filepath.Join(*out, "pairs_scored.csv"), append(header, "a", "b"), scored))
	must(os.WriteFile(filepath.Join(*out, "chart.svg"), []byte(chart(pairs, chosen.sims, ref, safe, *target, chosen.name())), 0o644))

	// The summary.
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	en := filter(pairs, func(p pair) bool { return p.Lang == "en" })
	w("# Semantic cache threshold eval\n\n")
	w("Generated by `make eval-cache` (`go run ./eval/semantic-cache`) on %s, with local Ollama embedding models.\n\n", time.Now().UTC().Format("2006-01-02"))
	w("**Dataset:** %d pairs (`pairs.jsonl`): %d English (%d should hit, %d must not hit), %d Japanese. Written for this project by Claude.",
		len(pairs), len(en), len(filter(en, isHit)), len(en)-len(filter(en, isHit)), len(pairs)-len(en))
	if byClaude > 0 {
		w(" %d pairs were checked by Claude, which also wrote them, so that check isn't independent; %d were checked by a person.", byClaude, len(pairs)-unreviewed-byClaude)
	}
	if unreviewed > 0 {
		w(" **%d pairs are not marked reviewed yet: these numbers are provisional.**", unreviewed)
	}
	w("\n\n**Rule:** the threshold with the most true hits (at least one) whose false-hit rate is at most %.0f%%, on the English pairs; thresholds from %s to %s in steps of 0.005.\n\n", *target*100, th(grid[0]), th(grid[len(grid)-1]))
	w("## Embedders compared\n\nAUC is the chance that a random paraphrase pair scores above a random hard negative (1.0 separates them perfectly, 0.5 is a coin toss); it doesn't depend on a threshold.\n\n")
	w("| Embedder | AUC | Threshold meeting the target | True-hit rate there | Best separation (max true − false) |\n|---|---|---|---|---|\n")
	for _, r := range runs {
		meets := "none"
		rate := "–"
		if r.pick.threshold > 0 {
			meets, rate = th(r.pick.threshold), fmt.Sprintf("%.1f%% (%d/%d), false hits %d/%d", 100*r.pick.c.tpr(), r.pick.c.tp, r.pick.c.pos, r.pick.c.fp, r.pick.c.neg)
		}
		w("| %s | %.3f | %s | %s | at %s: %.1f%% true, %.1f%% false |\n", r.name(), r.auc, meets, rate, th(r.sep.threshold), 100*r.sep.c.tpr(), 100*r.sep.c.fpr())
	}
	c := ref.c
	if !safe {
		w("\n**No embedder and threshold meets the target: on this data the semantic cache can't serve paraphrases without also serving more than %.0f%% wrong answers.** The rest of this report uses the best-separating embedder, %s at %s, to show what it would get wrong. That point is *not* safe: %.1f%% of paraphrases hit, and %.1f%% of hard negatives do too.\n\n",
			*target*100, chosen.name(), th(ref.threshold), 100*c.tpr(), 100*c.fpr())
	} else {
		lo, hi := wilson(c.fp, c.neg)
		w("\n**Chosen: %s, threshold %s.** True-hit rate %.1f%%; false hits %d of %d (%.2f%%; 95%% Wilson interval %.2f%%–%.2f%%).\n\n",
			chosen.name(), th(ref.threshold), 100*c.tpr(), c.fp, c.neg, 100*c.fpr(), 100*lo, 100*hi)
		w("With %d negatives, the dataset can't show a false-hit rate below about %.1f%% with 95%% confidence even at zero false hits: that is the limit of %d labelled pairs.\n\n", c.neg, 100*(1-math.Pow(0.05, 1/float64(c.neg))), len(pairs))
	}

	// Two-fold check: choose on half the pairs, measure on the other half.
	if safe {
		heldOut(w, pairs, chosen.sims, *target)
	}
	w("\n## The curve (%s)\n\n![true-hit and false-hit rate by threshold](chart.svg)\n\n| Threshold | True-hit rate | False-hit rate |\n|---|---|---|\n", chosen.name())
	for _, t := range grid {
		if t%20 == 0 || t == ref.threshold {
			cc := count(pairs, chosen.sims, "en", t, nil)
			mark := ""
			if t == ref.threshold {
				mark = " ← " + refName(safe)
			}
			w("| %s%s | %.1f%% | %.2f%% |\n", th(t), mark, 100*cc.tpr(), 100*cc.fpr())
		}
	}
	w("\nFull curve for every embedder: `curve.csv`. Every pair's similarity under each embedder: `pairs_scored.csv`.\n")

	// What it gets wrong.
	t := float64(ref.threshold) / 1000
	w("\n## Hard negatives by category, at %s\n\n| Category | False hits | Highest similarity |\n|---|---|---|\n", th(ref.threshold))
	cats := map[string][]float64{}
	for _, p := range en {
		if p.Label == "miss" {
			cats[p.Category] = append(cats[p.Category], chosen.sims[p.ID])
		}
	}
	for _, k := range sortedKeys(cats) {
		n := 0
		for _, s := range cats[k] {
			if s >= t {
				n++
			}
		}
		w("| %s | %d/%d | %.3f |\n", k, n, len(cats[k]), slices.Max(cats[k]))
	}
	w("\n**The negatives closest to the threshold** (a false hit if above it):\n\n| Similarity | Category | Pair |\n|---|---|---|\n")
	for _, p := range top(filter(en, func(p pair) bool { return p.Label == "miss" }), chosen.sims, 10, true) {
		w("| %.3f | %s | %s / %s |\n", chosen.sims[p.ID], p.Category, p.A, p.B)
	}
	w("\n**The paraphrases it misses most clearly:**\n\n| Similarity | Pair |\n|---|---|\n")
	for _, p := range top(filter(en, isHit), chosen.sims, 8, false) {
		w("| %.3f | %s / %s |\n", chosen.sims[p.ID], p.A, p.B)
	}

	ja := count(pairs, chosen.sims, "ja", ref.threshold, nil)
	w("\n## Japanese (reported, not used to choose)\n\nAt %s: true hits %d/%d, false hits %d/%d.\n", th(ref.threshold), ja.tp, ja.pos, ja.fp, ja.neg)
	w("\n| Similarity | Label | Pair |\n|---|---|---|\n")
	for _, p := range top(filter(pairs, func(p pair) bool { return p.Lang == "ja" }), chosen.sims, 20, true) {
		w("| %.3f | %s | %s / %s |\n", chosen.sims[p.ID], p.Label, p.A, p.B)
	}

	// Zipf workload through the real cache.
	w("\n## Synthetic Zipf workload\n\n")
	wl, err := workload(pairs, chosen.vecs, t, *requests)
	if err != nil {
		log.Fatal(err)
	}
	w("%d requests from %d distinct questions (a question is a set of paraphrases joined by \"hit\" pairs, or a single text). Popularity is Zipf (s = 1.1) over the questions in a fixed random order; each request uses one of its question's phrasings, uniformly. Seeded, so it's reproducible. It runs through `internal/cache` with in-memory stores, the threshold above, and the real embeddings.\n\n",
		*requests, wl.questions)
	w("| Cache | Hit rate | Exact hits | Semantic hits | Answers served to a different question |\n|---|---|---|---|---|\n")
	for _, r := range wl.rows {
		w("| %s | %.1f%% | %d | %d | %d (%.2f%% of hits) |\n", r.name, 100*float64(r.exact+r.semantic)/float64(*requests), r.exact, r.semantic, r.wrong, pctOf(r.wrong, r.exact+r.semantic))
	}

	must(os.WriteFile(filepath.Join(*out, "summary.md"), []byte(b.String()), 0o644))
	fmt.Print(b.String())
}

func load(path string) ([]pair, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ps []pair
	sc := bufio.NewScanner(f)
	ids := map[int]bool{}
	for n := 1; sc.Scan(); n++ {
		var p pair
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if (p.Label != "hit" && p.Label != "miss") || p.A == "" || p.B == "" || ids[p.ID] {
			return nil, fmt.Errorf("%s:%d: needs a unique id, label hit or miss, and both texts", path, n)
		}
		ids[p.ID] = true
		ps = append(ps, p)
	}
	return ps, sc.Err()
}

func embedAll(ctx context.Context, e *ollama.Embedder, ps []pair) (map[string][]float32, error) {
	var texts []string
	seen := map[string]bool{}
	for _, p := range ps {
		for _, t := range []string{p.A, p.B} {
			if !seen[t] {
				seen[t] = true
				texts = append(texts, t)
			}
		}
	}
	vecs := map[string][]float32{}
	for i := 0; i < len(texts); i += 64 {
		batch := texts[i:min(i+64, len(texts))]
		vs, err := e.Embed(ctx, batch)
		if err != nil {
			return nil, err
		}
		for j, v := range vs {
			vecs[batch[j]] = v
		}
	}
	return vecs, nil
}

// defaultCandidates are the embedders compared by default: nomic-embed-text
// (the gateway's) with each of its task prefixes, and two other local
// models without prefixes.
const defaultCandidates = "nomic-embed-text|;nomic-embed-text|search_query: ;nomic-embed-text|clustering: ;nomic-embed-text|classification: ;mxbai-embed-large|;bge-m3|"

type run struct {
	model, prefix string
	sims          map[int]float64 // pair id -> cosine similarity
	vecs          map[string][]float32
	pick          choice  // meets the target; threshold 0 if nothing does
	sep           choice  // the best separation: most true hits minus false hits
	auc           float64 // English pairs
}

func (r run) name() string {
	if r.prefix == "" {
		return r.model
	}
	return r.model + " + `" + strings.TrimSpace(r.prefix) + "`"
}

func refName(safe bool) string {
	if safe {
		return "chosen"
	}
	return "best separation (not safe)"
}

// separation is the threshold maximising true-hit rate − false-hit rate
// (Youden's J) on the English pairs.
func separation(ps []pair, sims map[int]float64) choice {
	var best choice
	bestJ := math.Inf(-1)
	for _, t := range grid {
		c := count(ps, sims, "en", t, nil)
		if j := c.tpr() - c.fpr(); j > bestJ {
			best, bestJ = choice{threshold: t, trueHits: c.tp, c: c}, j
		}
	}
	return best
}

func (c choice) j() float64 { return c.c.tpr() - c.c.fpr() }

// auc is the probability that a random "hit" pair of lang scores above a
// random "miss" pair (ties count half).
func auc(ps []pair, sims map[int]float64, lang string) float64 {
	var pos, neg []float64
	for _, p := range ps {
		if p.Lang != lang {
			continue
		}
		if p.Label == "hit" {
			pos = append(pos, sims[p.ID])
		} else {
			neg = append(neg, sims[p.ID])
		}
	}
	var win float64
	for _, a := range pos {
		for _, b := range neg {
			switch {
			case a > b:
				win++
			case a == b:
				win += 0.5
			}
		}
	}
	return win / float64(len(pos)*len(neg))
}

type counts struct{ tp, fp, pos, neg int }

func (c counts) tpr() float64 { return ratio(c.tp, c.pos) }
func (c counts) fpr() float64 { return ratio(c.fp, c.neg) }

// count tallies pairs of lang (and keep, if set) at threshold t (in
// thousandths). The cache serves at similarity >= threshold.
func count(ps []pair, sims map[int]float64, lang string, t int, keep func(pair) bool) counts {
	var c counts
	for _, p := range ps {
		if p.Lang != lang || keep != nil && !keep(p) {
			continue
		}
		above := sims[p.ID] >= float64(t)/1000
		if p.Label == "hit" {
			c.pos++
			if above {
				c.tp++
			}
		} else {
			c.neg++
			if above {
				c.fp++
			}
		}
	}
	return c
}

type choice struct {
	threshold int // thousandths; 0 if none meets the target
	trueHits  int
	c         counts
}

// choose applies the rule: most true hits with false-hit rate <= target,
// and at least one true hit; among equals, the higher (safer) threshold.
func choose(ps []pair, sims map[int]float64, lang string, target float64, keep func(pair) bool) choice {
	var best choice
	for _, t := range grid {
		c := count(ps, sims, lang, t, keep)
		// A threshold that serves no paraphrase "meets" any target and is
		// useless, so it doesn't count.
		if c.tp > 0 && c.fpr() <= target && (best.threshold == 0 || c.tp >= best.trueHits) {
			best = choice{threshold: t, trueHits: c.tp, c: c}
		}
	}
	return best
}

// wilson is the 95% Wilson score interval for k successes in n trials.
func wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	const z = 1.96
	p, nf := float64(k)/float64(n), float64(n)
	d := 1 + z*z/nf
	mid := (p + z*z/(2*nf)) / d
	half := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / d
	return math.Max(0, mid-half), math.Min(1, mid+half)
}

// heldOut chooses a threshold on half the English pairs (by id parity)
// and measures it on the other half, both ways round.
func heldOut(w func(string, ...any), pairs []pair, sims map[int]float64, target float64) {
	w("## Held-out check\n\nThe threshold chosen on one half of the English pairs (by id parity), measured on the other half:\n\n| Chosen on | Threshold | Held-out true-hit rate | Held-out false hits |\n|---|---|---|---|\n")
	for _, fold := range []int{0, 1} {
		in := func(p pair) bool { return p.ID%2 == fold }
		out := func(p pair) bool { return p.ID%2 != fold }
		pk := choose(pairs, sims, "en", target, in)
		if pk.threshold == 0 {
			w("| %s ids | none meets the target | | |\n", parity(fold))
			continue
		}
		h := count(pairs, sims, "en", pk.threshold, out)
		w("| %s ids | %s | %.1f%% (%d/%d) | %d/%d |\n", parity(fold), th(pk.threshold), 100*h.tpr(), h.tp, h.pos, h.fp, h.neg)
	}
}

// --- workload ---

type wlRow struct {
	name                   string
	exact, semantic, wrong int
}

type wlResult struct {
	questions int
	rows      []wlRow
}

// fixedEmbedder answers from precomputed vectors (same model and prefix).
type fixedEmbedder map[string][]float32

func (fixedEmbedder) ID() string { return "eval-embed" }

func (f fixedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, ok := f[t]
		if !ok {
			return nil, fmt.Errorf("no vector for %q", t)
		}
		out[i] = v
	}
	return out, nil
}

func workload(ps []pair, vecs map[string][]float32, threshold float64, n int) (wlResult, error) {
	// Questions: union-find over English "hit" pairs.
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == "" || parent[x] == x {
			parent[x] = x
			return x
		}
		parent[x] = find(parent[x])
		return parent[x]
	}
	for _, p := range ps {
		if p.Lang != "en" {
			continue
		}
		find(p.A)
		find(p.B)
		if p.Label == "hit" {
			parent[find(p.A)] = find(p.B)
		}
	}
	groups := map[string][]string{}
	for t := range parent {
		r := find(t)
		groups[r] = append(groups[r], t)
	}
	roots := sortedKeys(groups)
	for _, r := range roots {
		slices.Sort(groups[r])
	}
	rng := rand.New(rand.NewPCG(20261209, 6))
	rng.Shuffle(len(roots), func(i, j int) { roots[i], roots[j] = roots[j], roots[i] })
	zipf := rand.NewZipf(rng, 1.1, 1, uint64(len(roots)-1))
	type req struct{ text, question string }
	reqs := make([]req, n)
	for i := range reqs {
		q := roots[zipf.Uint64()]
		texts := groups[q]
		reqs[i] = req{text: texts[rng.IntN(len(texts))], question: q}
	}

	res := wlResult{questions: len(roots)}
	for _, mode := range []struct {
		name  string
		yaml  string
		embed bool
	}{
		{"exact only", "cache:\n  exact: true\n", false},
		{"exact + semantic", "cache:\n  exact: true\n  semantic: true\n", true},
	} {
		pol, err := policy.Parse(strings.NewReader("tenant: eval\nresidency:\n  allowed_regions: [local]\n" + mode.yaml))
		if err != nil {
			return res, err
		}
		snap, err := policy.NewSnapshot(pol)
		if err != nil {
			return res, err
		}
		st := policy.NewStore()
		st.Set(snap)
		pm := policy.NewMetrics(nil)
		c := cache.New(cache.Options{KV: cache.NewMemoryKV(nil), Vectors: cache.NewMemoryVectors(nil),
			Embedder: policy.GuardEmbedder(fixedEmbedder(vecs), "local", st, pm), EmbedderRegion: "local",
			Policies: st, PolicyMetrics: pm,
			Config: config.Cache{ExactTTL: time.Hour, SemanticTTL: time.Hour, SemanticThreshold: threshold,
				EmbedTimeout: 5 * time.Second, LookupTimeout: 5 * time.Second}})
		d, err := snap.Evaluate("eval")
		if err != nil {
			return res, err
		}
		ctx := policy.WithDecision(context.Background(), d)
		zero := 0.0
		row := wlRow{name: mode.name}
		for _, r := range reqs {
			q := &openai.ChatRequest{Model: "m", Temperature: &zero, Messages: []openai.Message{{Role: "user", Content: r.text}}}
			hit, pend := c.Lookup(ctx, d, q)
			if hit == nil {
				if pend == nil {
					return res, errors.New("workload request not cacheable")
				}
				// The "answer" names the question it answers.
				c.Store(ctx, pend, &openai.ChatResponse{Object: "chat.completion", Choices: []openai.Choice{{
					Message: openai.Message{Role: "assistant", Content: r.question}, FinishReason: "stop"}}}, "local-model", "local")
				continue
			}
			if hit.Kind == cache.KindExact {
				row.exact++
			} else {
				row.semantic++
			}
			if hit.Entry.Response.Choices[0].Message.Content != r.question {
				row.wrong++
			}
		}
		res.rows = append(res.rows, row)
	}
	return res, nil
}

// --- chart ---

// chart draws the true-hit and false-hit rates against the threshold, as
// an SVG for the repository (no script: GitHub doesn't run any). Colours
// are the dataviz reference palette's slots 1 and 2, validated for light
// and dark; the false-hit line is also dashed, and both are labelled
// directly, so identity never rests on colour alone.
func chart(ps []pair, sims map[int]float64, pick choice, safe bool, target float64, prefix string) string {
	const W, H, L, R, T, B = 720, 440, 64, 32, 72, 84
	pw, ph := float64(W-L-R), float64(H-T-B)
	x := func(t int) float64 { return L + pw*float64(t-800)/195 }
	y := func(v float64) float64 { return T + ph*(1-v) }
	var s strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&s, format, a...) }
	p(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" font-family="system-ui, -apple-system, sans-serif" role="img" aria-labelledby="t d">`, W, H, W, H)
	p(`<title id="t">Semantic cache: true-hit and false-hit rate by similarity threshold</title>`)
	p(`<desc id="d">English pairs, embedder %s. %s %s: true-hit rate %.1f%%, false-hit rate %.2f%%. Data: curve.csv.</desc>`, esc(prefix), refName(safe), th(pick.threshold), 100*pick.c.tpr(), 100*pick.c.fpr())
	p(`<style>
.bg{fill:#ffffff}.tx{fill:#191919}.t2{fill:#666666}.grid{stroke:#e6e6e6}.axis{stroke:#999999}
.s1{stroke:#257de0}.f1{fill:#257de0}.s2{stroke:#f47230}.f2{fill:#f47230}.ring{stroke:#ffffff}.pick{stroke:#666666}
@media (prefers-color-scheme: dark){.bg{fill:#191919}.tx{fill:#efefef}.t2{fill:#9c9c9c}.grid{stroke:#333333}.axis{stroke:#666666}
.s1{stroke:#338ced}.f1{fill:#338ced}.s2{stroke:#e76624}.f2{fill:#e76624}.ring{stroke:#191919}.pick{stroke:#9c9c9c}}
</style>`)
	p(`<rect class="bg" width="%d" height="%d"/>`, W, H)
	p(`<text class="tx" x="%d" y="22" font-size="15" font-weight="600">True hits vs false hits by threshold</text>`, L)
	p(`<text class="t2" x="%d" y="38" font-size="12">English pairs · %s · a pair is served when similarity ≥ threshold</text>`, L, esc(prefix))
	for _, v := range []float64{0, .25, .5, .75, 1} {
		p(`<line class="grid" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke-width="1"/>`, L, L+pw, y(v), y(v))
		p(`<text class="t2" x="%d" y="%.1f" font-size="11" text-anchor="end">%.0f%%</text>`, L-8, y(v)+4, v*100)
	}
	for t := 800; t <= 990; t += 20 {
		p(`<text class="t2" x="%.1f" y="%d" font-size="11" text-anchor="middle">%s</text>`, x(t), H-B+18, th(t)[:4])
	}
	p(`<line class="axis" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke-width="1"/>`, L, L+pw, y(0), y(0))
	p(`<text class="t2" x="%.1f" y="%d" font-size="12" text-anchor="middle">cosine similarity threshold</text>`, L+pw/2, H-B+38)
	// The 1% target.
	p(`<line class="grid" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke-width="1" stroke-dasharray="2 3" style="stroke:#999999"/>`, L, L+pw, y(target), y(target))
	p(`<text class="t2" x="%d" y="%.1f" font-size="11">%.0f%% false-hit target</text>`, L+6, y(target)-5, target*100) // left: the lines are high there
	// The chosen threshold.
	if pick.threshold > 0 {
		p(`<line class="pick" x1="%.1f" x2="%.1f" y1="%d" y2="%.1f" stroke-width="1" stroke-dasharray="4 3"/>`, x(pick.threshold), x(pick.threshold), T, y(0))
		p(`<text class="tx" x="%.1f" y="%d" font-size="11" text-anchor="middle">%s %s</text>`, x(pick.threshold), T-8, refName(safe), th(pick.threshold))
	}
	series := func(cls, dash string, val func(counts) float64, name string) {
		var pts []string
		for _, t := range grid {
			c := count(ps, sims, "en", t, nil)
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(t), y(val(c))))
		}
		p(`<polyline class="%s" fill="none" stroke-width="2" stroke-linejoin="round" stroke-linecap="round" %s points="%s"/>`, cls, dash, strings.Join(pts, " "))
		for _, t := range grid { // native tooltips per point
			c := count(ps, sims, "en", t, nil)
			p(`<circle cx="%.1f" cy="%.1f" r="6" fill="transparent"><title>%s at %s: %.1f%%</title></circle>`, x(t), y(val(c)), name, th(t), 100*val(c))
		}
		first := count(ps, sims, "en", grid[0], nil) // labelled where the lines are far apart
		p(`<text class="tx" x="%.1f" y="%.1f" font-size="12">%s</text>`, x(grid[0])+6, y(val(first))-8, name)
	}
	series("s1", "", counts.tpr, "true-hit rate")
	series("s2", `stroke-dasharray="6 4"`, counts.fpr, "false-hit rate")
	if pick.threshold > 0 {
		for _, m := range []struct {
			cls string
			v   float64
		}{{"f1", pick.c.tpr()}, {"f2", pick.c.fpr()}} {
			p(`<circle class="%s ring" cx="%.1f" cy="%.1f" r="5" stroke-width="2"/>`, m.cls, x(pick.threshold), y(m.v))
		}
		p(`<text class="tx" x="%.1f" y="%.1f" font-size="12">%.1f%%</text>`, x(pick.threshold)+8, y(pick.c.tpr())-8, 100*pick.c.tpr())
		p(`<text class="tx" x="%.1f" y="%.1f" font-size="12">%.1f%%</text>`, x(pick.threshold)+8, y(pick.c.fpr())-8, 100*pick.c.fpr())
	}
	// Legend.
	p(`<g transform="translate(%d,%d)"><line class="s1" x1="0" x2="18" y1="0" y2="0" stroke-width="2"/><text class="tx" x="24" y="4" font-size="12">true-hit rate (paraphrases served)</text>`, L, H-B+62)
	p(`<line class="s2" x1="250" x2="268" y1="0" y2="0" stroke-width="2" stroke-dasharray="6 4"/><text class="tx" x="274" y="4" font-size="12">false-hit rate (wrong answers served)</text></g>`)
	p(`</svg>`)
	return s.String()
}

// --- helpers ---

func isHit(p pair) bool { return p.Label == "hit" }

func filter(ps []pair, keep func(pair) bool) []pair {
	var out []pair
	for _, p := range ps {
		if keep(p) {
			out = append(out, p)
		}
	}
	return out
}

// top returns n pairs by similarity, highest first (or lowest first).
func top(ps []pair, sims map[int]float64, n int, highest bool) []pair {
	ps = slices.Clone(ps)
	sort.SliceStable(ps, func(i, j int) bool {
		if highest {
			return sims[ps[i].ID] > sims[ps[j].ID]
		}
		return sims[ps[i].ID] < sims[ps[j].ID]
	})
	return ps[:min(n, len(ps))]
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func pctOf(a, b int) float64 { return 100 * ratio(a, b) }

func th(t int) string     { return fmt.Sprintf("%.3f", float64(t)/1000) }
func f4(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }

func parity(fold int) string {
	if fold == 0 {
		return "even"
	}
	return "odd"
}

func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "").Replace(s)
}

func writeCSV(path string, header []string, rows [][]string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	_ = w.Write(header)
	_ = w.WriteAll(rows)
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
