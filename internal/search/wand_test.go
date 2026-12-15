package search

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

var pruned = []Algorithm{AlgoWAND, AlgoBlockMaxWAND}

// skewedCorpus builds documents whose words follow a rough Zipf law, so some
// lists are long (many 128-blocks) and some short, which is the situation
// pruning is for.
func skewedCorpus(rng *rand.Rand, nDocs, vocabSize int) (docs []index.Document, vocab []string) {
	vocab = make([]string, vocabSize)
	for i := range vocab {
		vocab[i] = fmt.Sprintf("w%03d", i)
	}
	word := func() string {
		x := rng.Float64()
		return vocab[int(float64(vocabSize)*x*x*x)]
	}
	for i := 0; i < nDocs; i++ {
		tt := make([]string, 1+rng.Intn(5))
		for j := range tt {
			tt[j] = word()
		}
		bb := make([]string, rng.Intn(60))
		for j := range bb {
			bb[j] = word()
		}
		docs = append(docs, index.Document{ExtID: fmt.Sprintf("doc%05d", i), Title: toks(tt...), Body: toks(bb...)})
	}
	return docs, vocab
}

func randomKeys(rng *rand.Rand, vocab []string, n int) []index.TermKey {
	var keys []index.TermKey
	for _, w := range rng.Perm(len(vocab))[:n] {
		for f := uint8(0); f < index.NumFields; f++ {
			keys = append(keys, index.TermKey{Field: f, Term: vocab[w]})
		}
	}
	sortKeys(keys)
	return keys
}

func randomParams(rng *rand.Rand) Params {
	return Params{K1: 0.2 + 2.5*rng.Float64(), B: []float64{0, 0.3, 0.75, 1}[rng.Intn(4)], TitleBoost: []float64{0, 0.3, 1, 2, 5}[rng.Intn(5)]}
}

// sameHits compares the ranked lists exactly: same documents, same order,
// bit-identical scores.
func sameHits(t *testing.T, label string, want, got Result) {
	t.Helper()
	if !reflect.DeepEqual(want.Hits, got.Hits) {
		t.Fatalf("%s: hits differ\nwant %+v\ngot  %+v", label, want.Hits, got.Hits)
	}
}

// WAND and Block-Max WAND must return exactly what the exhaustive search
// returns, on both the in-memory and the on-disk index, for random corpora,
// parameters (including b=0, b=1 and a zero title weight), k and queries.
func TestPrunedSearchMatchesExhaustive(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	var work [3]int // docs scored per algorithm, over the whole test
	for trial := 0; trial < 25; trial++ {
		docs, vocab := skewedCorpus(rng, 100+rng.Intn(900), 10+rng.Intn(80))
		m := build(t, docs...)
		seg := writeAndOpen(t, m)
		for q := 0; q < 25; q++ {
			keys := randomKeys(rng, vocab, 1+rng.Intn(min(8, len(vocab))))
			if rng.Intn(5) == 0 {
				keys = append(keys, tk(index.FieldBody, "absent"))
				sortKeys(keys)
			}
			p := randomParams(rng)
			k := []int{1, 3, 10, 50, 200, 2000}[rng.Intn(6)]
			for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
				st := CollectStats(r, keys)
				want := ExhaustiveQuery(r, st, p, Query{Keys: keys}, k)
				for _, algo := range pruned {
					got := Run(algo, r, st, p, Query{Keys: keys}, k)
					sameHits(t, fmt.Sprintf("trial %d q %d %s %v k=%d %+v", trial, q, name, algo, k, p), want, got)
					if got.Counters.DocsScored > want.Counters.DocsScored {
						t.Fatalf("%v scored more documents (%d) than exhaustive (%d)", algo, got.Counters.DocsScored, want.Counters.DocsScored)
					}
					if name == "disk" {
						work[algo] += got.Counters.DocsScored
					}
				}
				if name == "disk" {
					work[AlgoExhaustive] += want.Counters.DocsScored
				}
			}
		}
		if err := seg.Err(); err != nil {
			t.Fatal(err)
		}
	}
	// A pruning algorithm that never prunes would pass everything above.
	t.Logf("documents scored (disk, all queries): exhaustive %d, wand %d, block-max wand %d", work[AlgoExhaustive], work[AlgoWAND], work[AlgoBlockMaxWAND])
	if work[AlgoWAND] >= work[AlgoExhaustive] || work[AlgoBlockMaxWAND] >= work[AlgoExhaustive] {
		t.Fatalf("no pruning happened: %v", work)
	}
}

// Many documents with exactly equal scores: the k-th place is decided by the
// external ID tie-break, so a document whose bound only *equals* the threshold
// must not be skipped.
func TestPrunedSearchTies(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	for trial := 0; trial < 30; trial++ {
		var docs []index.Document
		n := 150 + rng.Intn(400)
		for i := 0; i < n; i++ {
			// Three document shapes only, so scores take three values (per term set).
			var body []analysis.Token
			switch rng.Intn(3) {
			case 0:
				body = toks("aa", "bb", "cc")
			case 1:
				body = toks("aa", "bb", "dd")
			default:
				body = toks("aa", "ee", "ff")
			}
			// External IDs in shuffled order, so ID order is unrelated to doc order.
			docs = append(docs, index.Document{ExtID: fmt.Sprintf("id%06d", rng.Intn(1_000_000)*1000+i), Body: body})
		}
		m := build(t, docs...)
		seg := writeAndOpen(t, m)
		keys := []index.TermKey{tk(index.FieldBody, "aa"), tk(index.FieldBody, "bb"), tk(index.FieldBody, "cc"), tk(index.FieldBody, "ee")}
		sortKeys(keys)
		for _, k := range []int{1, 2, 5, 17, 100, n} {
			for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
				st := CollectStats(r, keys)
				want := ExhaustiveQuery(r, st, DefaultParams, Query{Keys: keys}, k)
				for _, algo := range pruned {
					sameHits(t, fmt.Sprintf("trial %d %s %v k=%d", trial, name, algo, k), want, Run(algo, r, st, DefaultParams, Query{Keys: keys}, k))
				}
			}
		}
	}
}

// UpperBound must dominate Score for every tf <= maxTF and docLen >= minLen.
func TestUpperBoundDominatesScore(t *testing.T) {
	rng := rand.New(rand.NewSource(8))
	for i := 0; i < 200000; i++ {
		p := randomParams(rng)
		avg := 1 + 500*rng.Float64()
		sc := TermScorer{Weight: p.FieldWeight(uint8(rng.Intn(2))) * (0.01 + 8*rng.Float64()), K1: p.K1, B: p.B, AvgLen: avg}
		maxTF := 1 + uint32(rng.Intn(60))
		minLen := uint32(rng.Intn(1000))
		ub := sc.UpperBound(maxTF, minLen)
		for j := 0; j < 8; j++ {
			tf := 1 + uint32(rng.Intn(int(maxTF)))
			ln := minLen + uint32(rng.Intn(2000))
			if s := sc.Score(tf, ln); s > ub {
				t.Fatalf("Score(%d,%d)=%.17g exceeds UpperBound(%d,%d)=%.17g with %+v", tf, ln, s, maxTF, minLen, ub, sc)
			}
		}
		// The bound is also nearly tight: it is attained by (maxTF, minLen).
		if s := sc.Score(maxTF, minLen); s > ub || ub > s*(1+2e-9)+1e-300 {
			t.Fatalf("bound %.17g is not within the slack of its own score %.17g", ub, s)
		}
	}
}

// Real data: every SciFact train query, two values of k, on the segment
// produced by a multi-run SPIMI merge. (Train only: the test split is not used.)
func TestPrunedSearchSciFactTrain(t *testing.T) {
	dir := filepath.Join("..", "..", "data", "scifact")
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("dataset not downloaded (%v); run the fetch step first", err)
	}
	ds, err := dataset.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := analysis.Options{Identifiers: false, CamelCase: true}
	an := analysis.New(opts)
	b, err := index.NewBuilder(index.BuilderOptions{MemBudget: 4 << 20, TempDir: t.TempDir(), Analyzer: &opts})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds.Docs {
		if err := b.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			t.Fatal(err)
		}
	}
	segDir := filepath.Join(t.TempDir(), "seg")
	if _, err := b.Finish(segDir); err != nil {
		t.Fatal(err)
	}
	seg, err := index.OpenSegment(segDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	queries, err := ds.QueriesFor("train")
	if err != nil {
		t.Fatal(err)
	}
	p := Params{K1: 1.2, B: 0.75, TitleBoost: 0.3} // the frozen Phase 1 configuration
	for _, k := range []int{10, 100} {
		var tot [3]Counters
		for _, q := range queries {
			keys := QueryKeys(an, q.Text)
			st := CollectStats(seg, keys)
			want := ExhaustiveQuery(seg, st, p, Query{Keys: keys}, k)
			tot[AlgoExhaustive] = addCounters(tot[AlgoExhaustive], want.Counters)
			for _, algo := range pruned {
				got := Run(algo, seg, st, p, Query{Keys: keys}, k)
				sameHits(t, fmt.Sprintf("query %s %v k=%d", q.ID, algo, k), want, got)
				tot[algo] = addCounters(tot[algo], got.Counters)
			}
		}
		for _, a := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
			t.Logf("k=%-3d %-15v postings scored %8d  docs scored %7d  blocks decoded %7d  block-max skips %6d",
				k, a, tot[a].PostingsScored, tot[a].DocsScored, tot[a].BlocksDecoded, tot[a].BlockMaxSkips)
		}
	}
	if err := seg.Err(); err != nil {
		t.Fatal(err)
	}
}

func addCounters(a, b Counters) Counters {
	return Counters{a.PostingsScored + b.PostingsScored, a.DocsScored + b.DocsScored, a.BlocksDecoded + b.BlocksDecoded, a.BlockMaxSkips + b.BlockMaxSkips, a.FilterRejected + b.FilterRejected}
}

func TestPrunedSearchEdgeCases(t *testing.T) {
	m := build(t, index.Document{ExtID: "a", Body: toks("x", "y")}, index.Document{ExtID: "b", Body: toks("x")})
	for _, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
		for _, keys := range [][]index.TermKey{nil, {tk(1, "nothere")}, {tk(1, "x")}, {tk(1, "x"), tk(1, "x")}} {
			for _, k := range []int{0, -1, 1, 5} {
				st := CollectStats(m, keys)
				got := Run(algo, m, st, DefaultParams, Query{Keys: keys}, k)
				want := ExhaustiveQuery(m, st, DefaultParams, Query{Keys: keys}, k)
				if !reflect.DeepEqual(want.Hits, got.Hits) {
					t.Errorf("%v keys=%v k=%d: %+v vs %+v", algo, keys, k, got.Hits, want.Hits)
				}
			}
		}
	}
}

// Floating-point BM25 is not exactly monotone: with b=1 and an empty document
// the score of tf+1 can round one ulp below the score of tf (found by search;
// these are real cases). A bound without slack would then be smaller than a
// real score and WAND could drop a document that belongs in the results.
func TestUpperBoundNeedsSlack(t *testing.T) {
	for _, c := range []struct {
		sc TermScorer
		tf uint32
	}{
		{TermScorer{Weight: 2.5176780116951134, K1: 2.1118374621636984, B: 1, AvgLen: 849.3368217489391}, 195},
		{TermScorer{Weight: 5.300662476132485, K1: 2.2926942801870323, B: 1, AvgLen: 971.7090012756887}, 45},
		{TermScorer{Weight: 5.1987272410336365, K1: 2.8148796156676803, B: 1, AvgLen: 48.83065616630786}, 56},
	} {
		if !(c.sc.Score(c.tf+1, 0) < c.sc.Score(c.tf, 0)) {
			t.Fatalf("%+v: the float non-monotonicity this test documents is gone; revisit boundSlack", c.sc)
		}
		// maxTF = tf+1 bounds every tf' <= tf+1, in particular tf.
		if ub, s := c.sc.UpperBound(c.tf+1, 0), c.sc.Score(c.tf, 0); ub < s {
			t.Errorf("%+v: UpperBound(%d,0)=%.17g is below Score(%d,0)=%.17g", c.sc, c.tf+1, ub, c.tf, s)
		}
	}
}

// All scores zero (title-only terms, title weight 0): the ranking is decided
// purely by the external-ID tie-break, so nothing may be pruned on the
// strength of a bound equal to the threshold.
func TestPrunedSearchAllScoresZero(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	var docs []index.Document
	for i := 0; i < 600; i++ {
		docs = append(docs, index.Document{
			ExtID: fmt.Sprintf("id%07d", rng.Intn(10_000_000)*1000+i),
			Title: toks("aa", "bb"),
			Body:  toks("cc"),
		})
	}
	m := build(t, docs...)
	seg := writeAndOpen(t, m)
	keys := []index.TermKey{tk(index.FieldTitle, "aa"), tk(index.FieldTitle, "bb")}
	p := Params{K1: 1.2, B: 0.75, TitleBoost: 0}
	for _, k := range []int{1, 5, 50, 700} {
		for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
			st := CollectStats(r, keys)
			want := ExhaustiveQuery(r, st, p, Query{Keys: keys}, k)
			if len(want.Hits) != min(k, len(docs)) || want.Hits[0].Score != 0 {
				t.Fatalf("setup: %d hits, first score %v", len(want.Hits), want.Hits[0].Score)
			}
			for _, algo := range pruned {
				sameHits(t, fmt.Sprintf("%s %v k=%d", name, algo, k), want, Run(algo, r, st, p, Query{Keys: keys}, k))
			}
		}
	}
}

// Block skipping stress: many multi-block lists and small k, so Block-Max WAND
// skips constantly and any off-by-one in where it resumes shows up as a missing
// or misranked hit.
func TestBlockMaxWANDSkipsStress(t *testing.T) {
	rng := rand.New(rand.NewSource(77))
	var skips int
	for trial := 0; trial < 6; trial++ {
		docs, vocab := skewedCorpus(rng, 6000, 12+rng.Intn(20))
		m := build(t, docs...)
		seg := writeAndOpen(t, m)
		for q := 0; q < 120; q++ {
			keys := randomKeys(rng, vocab, 2+rng.Intn(min(6, len(vocab)-2)))
			p := randomParams(rng)
			k := []int{1, 2, 5, 10, 25}[rng.Intn(5)]
			for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
				st := CollectStats(r, keys)
				want := ExhaustiveQuery(r, st, p, Query{Keys: keys}, k)
				got := Run(AlgoBlockMaxWAND, r, st, p, Query{Keys: keys}, k)
				sameHits(t, fmt.Sprintf("trial %d q %d %s k=%d %+v", trial, q, name, k, p), want, got)
				skips += got.Counters.BlockMaxSkips
			}
		}
	}
	t.Logf("block-max skips taken: %d", skips)
	if skips < 1000 {
		t.Fatalf("only %d block skips; the stress test is not exercising the skip path", skips)
	}
}

// The best document sits at the first posting of a block, exactly where a
// block skip has to resume. "common" is in every document; "rare" is in every
// document from 5 on, with an outlier frequency at doc 5 (which sets the
// threshold and gives block 0 of "rare" a high bound) and a bigger one at doc
// 261, the first posting of its block 2. Skipping one document too far loses it.
func TestBlockMaxWANDResumesAtBlockBoundary(t *testing.T) {
	const n = 400
	var docs []index.Document
	for i := 0; i < n; i++ {
		body := []string{"common"}
		if i >= 5 {
			tf := 1
			switch i {
			case 5:
				tf = 10
			case 261:
				tf = 50
			}
			for j := 0; j < tf; j++ {
				body = append(body, "rare")
			}
		}
		docs = append(docs, index.Document{ExtID: fmt.Sprintf("d%04d", i), Body: toks(body...)})
	}
	m := build(t, docs...)
	seg := writeAndOpen(t, m)
	keys := []index.TermKey{tk(index.FieldBody, "common"), tk(index.FieldBody, "rare")}
	p := Params{K1: 1.2, B: 0, TitleBoost: 1} // no length normalisation: only tf matters
	for _, k := range []int{1, 2, 3} {
		for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
			st := CollectStats(r, keys)
			want := ExhaustiveQuery(r, st, p, Query{Keys: keys}, k)
			if want.Hits[0].ExtID != "d0261" {
				t.Fatalf("setup: best hit is %s, want d0261", want.Hits[0].ExtID)
			}
			got := Run(AlgoBlockMaxWAND, r, st, p, Query{Keys: keys}, k)
			sameHits(t, fmt.Sprintf("%s k=%d", name, k), want, got)
			if k == 1 && got.Counters.BlockMaxSkips == 0 {
				t.Fatalf("%s: no block skip happened, so the case tests nothing", name)
			}
		}
	}
}
