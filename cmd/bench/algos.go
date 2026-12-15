package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

// bench algos: exhaustive vs WAND vs Block-Max WAND on the same on-disk index
// and the same queries, with per-query latency and the work each one did.
//
// Every pass also checks that the three algorithms returned identical hits
// (document, order and score bits); a difference aborts the run, so no timing
// is ever reported for a wrong answer.

var algorithms = []search.Algorithm{search.AlgoExhaustive, search.AlgoWAND, search.AlgoBlockMaxWAND}

// AlgoRow is one algorithm on one query set.
type AlgoRow struct {
	Algorithm string  `json:"algorithm"`
	Latency   Latency `json:"latency"`
	// Per-query averages of the work counters.
	PostingsScored float64 `json:"postings_scored_per_query"`
	DocsScored     float64 `json:"docs_scored_per_query"`
	BlocksDecoded  float64 `json:"blocks_decoded_per_query"`
	BlockMaxSkips  float64 `json:"block_max_skips_per_query"`
	FilterRejected float64 `json:"filter_rejected_per_query"`
	AvgHits        float64 `json:"avg_hits_per_query"`
}

// AlgoSet is one (query set, k) experiment.
type AlgoSet struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	K           int       `json:"k"`
	Queries     int       `json:"queries"`
	Docs        int       `json:"docs"`
	Rows        []AlgoRow `json:"rows"`
}

// AlgoReport is the file bench algos writes.
type AlgoReport struct {
	runinfo.Info
	Passes        int       `json:"passes_per_algorithm"`
	Clock         string    `json:"per_query_clock"`
	ClockResNS    int64     `json:"per_query_clock_resolution_ns"`
	Params        string    `json:"bm25_params"`
	ResultsMatch  bool      `json:"all_algorithms_returned_identical_hits"`
	SyntheticSeed int64     `json:"synthetic_seed,omitempty"`
	Sets          []AlgoSet `json:"sets"`
	Note          string    `json:"note"`
}

type queryItem struct {
	name string
	q    search.Query
}

func algosCmd(args []string) error {
	fs := flag.NewFlagSet("algos", flag.ExitOnError)
	beir := fs.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	idx := fs.String("index", filepath.Join("index", "scifact"), "SciFact index built by cmd/indexer")
	passes := fs.Int("passes", 5, "measured passes per algorithm (after one discarded warm-up each)")
	synDocs := fs.Int("synthetic-docs", 200000, "size of the synthetic Zipf collection; 0 skips it")
	work := fs.String("work", "", "scratch directory (default: system temp)")
	out := fs.String("out", "results", "directory for result files")
	fs.Parse(args)

	params := search.Params{K1: 1.2, B: 0.75, TitleBoost: 0.3} // the frozen Phase 1 configuration
	rep := AlgoReport{
		Info: runinfo.Collect(), Passes: *passes, Clock: clockName, ClockResNS: clockResolutionNS(),
		Params: fmt.Sprintf("%+v", params), ResultsMatch: true,
		Note: "Single thread, warm cache (see bench query), one process. Per-query time covers statistics, scoring and top-k, " +
			"not query parsing. Algorithms are run in rotating order each pass. Counters are per-query averages. " +
			"A blocks-decoded count is for the on-disk index and includes the first block of every list.",
	}
	warnPower(rep.Info)

	// ---- SciFact on disk ----
	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	train, err := ds.QueriesFor("train") // tuning split only
	if err != nil {
		return err
	}
	m, err := index.RecoverIndex(*idx)
	if err != nil {
		return err
	}
	if len(m.Segments) != 1 {
		return fmt.Errorf("%s has %d segments; bench reads exactly one", *idx, len(m.Segments))
	}
	seg, err := index.OpenSegment(filepath.Join(*idx, m.Segments[0]), true)
	if err != nil {
		return err
	}
	defer seg.Close()
	opts := seg.Meta().Analyzer
	if opts == nil {
		return fmt.Errorf("segment does not record its analyzer; rebuild with cmd/indexer")
	}
	an := analysis.New(*opts)

	var plain, phrase []queryItem
	for _, q := range train {
		plain = append(plain, queryItem{q.ID, search.Query{Keys: search.QueryKeys(an, q.Text)}})
		if text, ok := quoteFirstBigram(q.Text); ok {
			phrase = append(phrase, queryItem{q.ID, search.NewQuery(seg, an, text)})
		}
	}
	for _, k := range []int{10, 100} {
		set, err := runAlgoSet("scifact-train", "SciFact train queries (real claims, 5,183 abstracts), on-disk segment", seg, plain, params, k, *passes)
		if err != nil {
			return err
		}
		rep.Sets = append(rep.Sets, set)
	}
	set, err := runAlgoSet("scifact-train-phrase",
		fmt.Sprintf("the same queries with their first two words quoted as a phrase (%d of them have two words); phrase = filter", len(phrase)),
		seg, phrase, params, 10, *passes)
	if err != nil {
		return err
	}
	rep.Sets = append(rep.Sets, set)

	// ---- synthetic ----
	if *synDocs > 0 {
		const seed = 20261215
		rep.SyntheticSeed = seed
		dir, err := os.MkdirTemp(*work, "atlas-synth-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		syn, queries, err := buildSynthetic(dir, *synDocs, seed)
		if err != nil {
			return err
		}
		defer syn.Close()
		for _, k := range []int{10, 100} {
			set, err := runAlgoSet("synthetic-zipf",
				fmt.Sprintf("SYNTHETIC: %d generated documents, Zipf(1.07) over 50,000 words, 2 to 6 query words drawn from the same distribution; not a real corpus", *synDocs),
				syn, queries, params, k, *passes)
			if err != nil {
				return err
			}
			rep.Sets = append(rep.Sets, set)
		}
	}

	name, err := runinfo.WriteReport(*out, "bench_algos", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	return nil
}

// quoteFirstBigram turns "a b c d" into `"a b" c d`.
func quoteFirstBigram(text string) (string, bool) {
	w := strings.Fields(text)
	if len(w) < 3 {
		return "", false
	}
	return `"` + w[0] + " " + w[1] + `" ` + strings.Join(w[2:], " "), true
}

func runAlgoSet(name, desc string, r index.Reader, items []queryItem, p search.Params, k, passes int) (AlgoSet, error) {
	set := AlgoSet{Name: name, Description: desc, K: k, Queries: len(items), Docs: r.NumDocs()}
	type acc struct {
		lat []float64
		c   search.Counters
		hit int
	}
	accs := make([]acc, len(algorithms))
	ref := map[int][32]byte{} // pass -> fingerprint of the first algorithm

	pass := func(ai int, record bool) ([32]byte, error) {
		runtime.GC()
		h := sha256.New()
		a := &accs[ai]
		for _, it := range items {
			t0 := nowNS()
			st := search.CollectStats(r, it.q.Keys)
			res := search.Run(algorithms[ai], r, st, p, it.q, k)
			d := float64(nowNS()-t0) / 1e3
			if record {
				a.lat = append(a.lat, d)
				a.c.PostingsScored += res.Counters.PostingsScored
				a.c.DocsScored += res.Counters.DocsScored
				a.c.BlocksDecoded += res.Counters.BlocksDecoded
				a.c.BlockMaxSkips += res.Counters.BlockMaxSkips
				a.c.FilterRejected += res.Counters.FilterRejected
				a.hit += len(res.Hits)
			}
			for _, hit := range res.Hits {
				fmt.Fprintf(h, "%d:%x,", hit.Doc, hit.Score)
			}
			h.Write([]byte{'\n'})
		}
		var fp [32]byte
		copy(fp[:], h.Sum(nil))
		return fp, nil
	}

	// Warm-up pass per algorithm, discarded, also the first equality check.
	var warm [32]byte
	for ai := range algorithms {
		fp, _ := pass(ai, false)
		if ai == 0 {
			warm = fp
		} else if fp != warm {
			return set, fmt.Errorf("%s k=%d: %v returned different hits than exhaustive: this is a bug", name, k, algorithms[ai])
		}
	}
	for ps := 0; ps < passes; ps++ {
		for j := range algorithms {
			ai := (ps + j) % len(algorithms) // rotate the order
			fp, _ := pass(ai, true)
			if fp != warm {
				return set, fmt.Errorf("%s k=%d pass %d: %v returned different hits: this is a bug", name, k, ps, algorithms[ai])
			}
		}
	}
	_ = ref

	n := float64(len(items) * passes)
	fmt.Printf("\n%s, k=%d: %d queries x %d passes | %s\n", name, k, len(items), passes, desc)
	fmt.Printf("%-15s %8s %8s %8s %8s | %10s %9s %8s %8s %8s\n", "", "mean µs", "p50 µs", "p95 µs", "p99 µs", "postings", "docs", "blocks", "skips", "rejected")
	for ai, algo := range algorithms {
		a := accs[ai]
		row := AlgoRow{
			Algorithm: algo.String(), Latency: summarize(a.lat),
			PostingsScored: float64(a.c.PostingsScored) / n, DocsScored: float64(a.c.DocsScored) / n,
			BlocksDecoded: float64(a.c.BlocksDecoded) / n, BlockMaxSkips: float64(a.c.BlockMaxSkips) / n,
			FilterRejected: float64(a.c.FilterRejected) / n, AvgHits: float64(a.hit) / n,
		}
		set.Rows = append(set.Rows, row)
		l := row.Latency
		fmt.Printf("%-15s %8.0f %8.0f %8.0f %8.0f | %10.0f %9.0f %8.1f %8.1f %8.1f\n", row.Algorithm, l.MeanUS, l.P50US, l.P95US, l.P99US,
			row.PostingsScored, row.DocsScored, row.BlocksDecoded, row.BlockMaxSkips, row.FilterRejected)
	}
	return set, nil
}

// buildSynthetic generates a Zipfian collection, builds it through the SPIMI
// builder into dir and opens it. The same seed gives the same collection.
func buildSynthetic(dir string, nDocs int, seed int64) (*index.Segment, []queryItem, error) {
	const vocab = 50000
	rng := rand.New(rand.NewSource(seed))
	zipf := rand.NewZipf(rng, 1.07, 1, vocab-1)
	words := make([]string, vocab)
	for i := range words {
		words[i] = fmt.Sprintf("t%d", i)
	}
	tokens := func(n int) []analysis.Token {
		out := make([]analysis.Token, n)
		for i := range out {
			out[i] = analysis.Token{Term: words[zipf.Uint64()], Pos: uint32(i)}
		}
		return out
	}
	b, err := index.NewBuilder(index.BuilderOptions{MemBudget: 64 << 20, TempDir: dir})
	if err != nil {
		return nil, nil, err
	}
	for i := 0; i < nDocs; i++ {
		doc := index.Document{ExtID: fmt.Sprintf("s%08d", i), Title: tokens(3 + rng.Intn(6)), Body: tokens(30 + rng.Intn(140))}
		if err := b.Add(doc); err != nil {
			b.Abort()
			return nil, nil, err
		}
	}
	segDir := filepath.Join(dir, "seg")
	if _, err := b.Finish(segDir); err != nil {
		return nil, nil, err
	}
	seg, err := index.OpenSegment(segDir, true)
	if err != nil {
		return nil, nil, err
	}
	var qs []queryItem
	for i := 0; i < 1000; i++ {
		seen := map[string]bool{}
		var keys []index.TermKey
		for n := 2 + rng.Intn(5); n > 0; n-- {
			w := words[zipf.Uint64()]
			if seen[w] {
				continue
			}
			seen[w] = true
			for f := uint8(0); f < index.NumFields; f++ {
				keys = append(keys, index.TermKey{Field: f, Term: w})
			}
		}
		qs = append(qs, queryItem{fmt.Sprint(i), search.Query{Keys: keys}})
	}
	return seg, qs, nil
}
