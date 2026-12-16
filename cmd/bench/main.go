// Command bench measures index build and query cost. Nothing here is a claim
// about other machines: every report records the CPU, Go version and commit.
//
//	go run ./cmd/bench build -beir data/scifact
//	go run ./cmd/bench query -beir data/scifact -index index/scifact
//
// build: builds the SciFact segment under several memory budgets, several
// times each, and checks that the output bytes are identical for every budget.
//
// query: runs the SciFact train queries (never the test split) through the
// in-memory index and through the memory-mapped on-disk segment, alternating
// full passes, and reports per-query latency percentiles.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "build":
		err = buildCmd(os.Args[2:])
	case "query":
		err = queryCmd(os.Args[2:])
	case "segments":
		err = segmentsCmd(os.Args[2:])
	case "cluster":
		err = clusterCmd(os.Args[2:])
	case "algos":
		err = algosCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bench build|query|algos|segments|cluster [flags]")
	os.Exit(2)
}

// ---------------------------------------------------------------- build ----

// budgets are in bytes of *estimated* postings memory; 0 means unlimited
// (a single run, nothing spilled).
var budgets = []int64{64 << 10, 1 << 20, 16 << 20, 64 << 20, 0}

// BuildSample is one build.
type BuildSample struct {
	Seconds       float64 `json:"seconds"`
	Runs          int     `json:"runs"`
	PeakEstimate  int64   `json:"peak_estimate_bytes"`
	HeapGrowthMax uint64  `json:"heap_growth_max_bytes"` // informational, see report note
	OutputSHA256  string  `json:"output_sha256"`
}

// BuildRow aggregates the repetitions for one budget.
type BuildRow struct {
	Budget        int64         `json:"budget_bytes"` // 0 = unlimited
	Samples       []BuildSample `json:"samples"`
	MedianSeconds float64       `json:"median_seconds"`
}

// BuildReport is the file bench build writes.
type BuildReport struct {
	runinfo.Info
	Dataset                  string           `json:"dataset"`
	Docs                     int              `json:"docs"`
	Analyzer                 analysis.Options `json:"analyzer"`
	Reps                     int              `json:"reps"`
	AnalyzeOnlyMedianSeconds float64          `json:"analyze_only_median_seconds"`
	Rows                     []BuildRow       `json:"rows"`
	OutputIdentical          bool             `json:"output_identical_across_budgets"`
	Note                     string           `json:"note"`
}

func buildCmd(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	beir := fs.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	reps := fs.Int("reps", 3, "repetitions per budget")
	work := fs.String("work", "", "scratch directory (default: system temp)")
	out := fs.String("out", "results", "directory for result files")
	fs.Parse(args)
	if *reps < 1 {
		return fmt.Errorf("-reps must be at least 1")
	}
	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	opts := analysis.Options{Identifiers: false, CamelCase: true} // the frozen Phase 1 configuration
	an := analysis.New(opts)

	rep := BuildReport{
		Info: runinfo.Collect(), Dataset: *beir, Docs: len(ds.Docs), Analyzer: opts, Reps: *reps,
		Note: "seconds = wall time of analyze + add + flush + merge + fsync into a fresh directory; " +
			"peak_estimate is the builder's own accounting (8 B/posting, 4 B/position, 128 B+len per term); " +
			"heap_growth_max is the largest runtime HeapAlloc seen by a 5 ms sampler above the level before the build, " +
			"so it is a coarse lower bound that also counts GC garbage not yet collected.",
	}

	warnPower(rep.Info)

	// How much of the build is analysis? Subtract this from the rows to see the
	// indexing-only cost.
	var an1 []float64
	for r := 0; r < *reps; r++ {
		start := time.Now()
		for _, d := range ds.Docs {
			_ = an.Analyze(d.Title)
			_ = an.Analyze(d.Text)
		}
		an1 = append(an1, time.Since(start).Seconds())
	}
	rep.AnalyzeOnlyMedianSeconds = median(an1)

	rep.Rows = make([]BuildRow, len(budgets))
	for i, b := range budgets {
		rep.Rows[i].Budget = b
	}
	// Repetition is the outer loop so slow drift (thermal, background load)
	// spreads over every budget instead of favouring one.
	for r := 0; r < *reps; r++ {
		for i, b := range budgets {
			s, err := buildOnce(ds, an, &opts, b, *work)
			if err != nil {
				return fmt.Errorf("budget %d: %w", b, err)
			}
			rep.Rows[i].Samples = append(rep.Rows[i].Samples, s)
		}
	}

	rep.OutputIdentical = true
	ref := rep.Rows[0].Samples[0].OutputSHA256
	fmt.Printf("%-12s %6s %14s %14s %12s\n", "budget", "runs", "median s", "peak estimate", "heap growth")
	for i := range rep.Rows {
		row := &rep.Rows[i]
		var secs []float64
		var peak int64
		var heap uint64
		for _, s := range row.Samples {
			secs = append(secs, s.Seconds)
			peak, heap = max(peak, s.PeakEstimate), max(heap, s.HeapGrowthMax)
			if s.OutputSHA256 != ref {
				rep.OutputIdentical = false
			}
		}
		row.MedianSeconds = median(secs)
		fmt.Printf("%-12s %6d %14.3f %14s %12s\n", budgetName(row.Budget), row.Samples[0].Runs, row.MedianSeconds, mib(peak), mib(int64(heap)))
	}
	fmt.Printf("analysis alone: %.3f s (median of %d)\n", rep.AnalyzeOnlyMedianSeconds, *reps)
	fmt.Printf("output identical across all budgets and repetitions: %t (sha256 %s)\n", rep.OutputIdentical, ref[:16])
	name, err := runinfo.WriteReport(*out, "bench_build", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	if !rep.OutputIdentical {
		return fmt.Errorf("segment bytes differ between budgets: this is a bug")
	}
	return nil
}

func buildOnce(ds *dataset.Dataset, an *analysis.Analyzer, opts *analysis.Options, budget int64, work string) (BuildSample, error) {
	dir, err := os.MkdirTemp(work, "atlas-bench-*")
	if err != nil {
		return BuildSample{}, err
	}
	defer os.RemoveAll(dir)

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	var mu sync.Mutex
	var peak uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(5 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				mu.Lock()
				peak = max(peak, m.HeapAlloc)
				mu.Unlock()
			}
		}
	}()

	start := time.Now()
	b, err := index.NewBuilder(index.BuilderOptions{MemBudget: budget, TempDir: dir, Analyzer: opts})
	if err != nil {
		close(stop)
		<-done
		return BuildSample{}, err
	}
	for _, d := range ds.Docs {
		if err := b.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			b.Abort()
			close(stop)
			<-done
			return BuildSample{}, err
		}
	}
	segDir := filepath.Join(dir, "seg")
	st, err := b.Finish(segDir)
	secs := time.Since(start).Seconds()
	close(stop)
	<-done
	if err != nil {
		return BuildSample{}, err
	}
	h, err := hashDir(segDir)
	if err != nil {
		return BuildSample{}, err
	}
	mu.Lock()
	defer mu.Unlock()
	growth := uint64(0)
	if peak > base {
		growth = peak - base
	}
	return BuildSample{Seconds: secs, Runs: st.Runs, PeakEstimate: st.PeakBytes, HeapGrowthMax: growth, OutputSHA256: h}, nil
}

// hashDir hashes every file name and content in a stable order.
func hashDir(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, e := range entries { // ReadDir sorts by name
		fmt.Fprintf(h, "%s\x00", e.Name())
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", err
		}
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---------------------------------------------------------------- query ----

// Latency summarizes per-query wall time in microseconds.
type Latency struct {
	Queries int     `json:"queries"`
	MeanUS  float64 `json:"mean_us"`
	P50US   float64 `json:"p50_us"`
	P95US   float64 `json:"p95_us"`
	P99US   float64 `json:"p99_us"`
	MaxUS   float64 `json:"max_us"`
}

// QueryReport is the file bench query writes.
type QueryReport struct {
	runinfo.Info
	Dataset        string           `json:"dataset"`
	IndexDir       string           `json:"index_dir"`
	Segment        string           `json:"segment"`
	Analyzer       analysis.Options `json:"analyzer"`
	Split          string           `json:"split"`
	Queries        int              `json:"queries"`
	TopK           int              `json:"top_k"`
	Passes         int              `json:"passes_per_index"`
	Clock          string           `json:"per_query_clock"`
	ClockResNS     int64            `json:"per_query_clock_resolution_ns"`
	Memory         Latency          `json:"memory"`
	Disk           Latency          `json:"disk_mmap"`
	MemoryPassSecs []float64        `json:"memory_pass_seconds"`
	DiskPassSecs   []float64        `json:"disk_pass_seconds"`
	PostingsScored int              `json:"postings_scored_per_pass"`
	ResultsMatch   bool             `json:"results_identical"`
	Note           string           `json:"note"`
}

func queryCmd(args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	beir := fs.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	idx := fs.String("index", filepath.Join("index", "scifact"), "index directory built by cmd/indexer")
	passes := fs.Int("passes", 5, "measured passes per index (after one discarded warm-up pass each)")
	out := fs.String("out", "results", "directory for result files")
	fs.Parse(args)

	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	queries, err := ds.QueriesFor("train") // tuning split only; the test split is not benchmarked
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
	if seg.Meta().NumDocs != len(ds.Docs) {
		return fmt.Errorf("index has %d docs, dataset %d", seg.Meta().NumDocs, len(ds.Docs))
	}
	an := analysis.New(*opts)

	mem := index.NewMem()
	for _, d := range ds.Docs {
		if _, err := mem.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			return err
		}
	}

	const k = 100
	// pass runs every query once. The timed section is the whole query path
	// after parsing: analysis, statistics, scoring, top-k.
	pass := func(r index.Reader) (lat []float64, total float64, scored int, fp [32]byte) {
		runtime.GC()
		lat = make([]float64, 0, len(queries))
		h := sha256.New()
		start := time.Now()
		for _, q := range queries {
			t0 := nowNS()
			keys := search.QueryKeys(an, q.Text)
			res := search.Exhaustive(r, search.CollectStats(r, keys), search.DefaultParams, keys, k)
			lat = append(lat, float64(nowNS()-t0)/1e3)
			scored += res.Counters.PostingsScored
			for _, hit := range res.Hits {
				fmt.Fprintf(h, "%s:%x,", hit.ExtID, hit.Score)
			}
			h.Write([]byte{'\n'})
		}
		total = time.Since(start).Seconds()
		copy(fp[:], h.Sum(nil))
		return
	}

	// Warm-up: the first pass over a fresh process pays page faults and cache
	// misses that later passes do not; it is run for both and discarded.
	_, _, _, fpMem := pass(mem)
	_, _, scoredDisk, fpDisk := pass(seg)

	rep := QueryReport{
		Info: runinfo.Collect(), Dataset: *beir, IndexDir: filepath.ToSlash(*idx), Segment: m.Segments[0],
		Analyzer: *opts, Split: "train", Queries: len(queries), TopK: k, Passes: *passes,
		ResultsMatch: fpMem == fpDisk, PostingsScored: scoredDisk, Clock: clockName, ClockResNS: clockResolutionNS(),
		Note: "Single thread, one process. Warm cache only: opening the segment verified every CRC, which read every file, " +
			"so its pages are resident in the OS cache, and a discarded warm-up pass ran first. " +
			"A cold-cache run is not measured. Both paths use the same exhaustive scorer; the difference is the postings source " +
			"(Go slices vs. varint blocks decoded from a memory map). " +
			"The two indexes were queried in alternating passes to spread machine drift evenly.",
	}
	warnPower(rep.Info)
	var memLat, diskLat []float64
	for i := 0; i < *passes; i++ {
		l, tot, _, fp := pass(mem)
		memLat, rep.MemoryPassSecs = append(memLat, l...), append(rep.MemoryPassSecs, tot)
		rep.ResultsMatch = rep.ResultsMatch && fp == fpMem
		l, tot, _, fp = pass(seg)
		diskLat, rep.DiskPassSecs = append(diskLat, l...), append(rep.DiskPassSecs, tot)
		rep.ResultsMatch = rep.ResultsMatch && fp == fpDisk
	}
	if err := seg.Err(); err != nil {
		return err
	}
	rep.Memory, rep.Disk = summarize(memLat), summarize(diskLat)

	fmt.Printf("%d train queries, top %d, %d passes each, warm cache | %s | %s\n", len(queries), k, *passes, rep.GoVersion, rep.CPUModel)
	fmt.Printf("per-query clock: %s, resolution %d ns\n", rep.Clock, rep.ClockResNS)
	fmt.Printf("%-12s %9s %9s %9s %9s %9s\n", "", "mean µs", "p50 µs", "p95 µs", "p99 µs", "max µs")
	for _, r := range []struct {
		n string
		l Latency
	}{{"memory", rep.Memory}, {"disk (mmap)", rep.Disk}} {
		fmt.Printf("%-12s %9.0f %9.0f %9.0f %9.0f %9.0f\n", r.n, r.l.MeanUS, r.l.P50US, r.l.P95US, r.l.P99US, r.l.MaxUS)
	}
	fmt.Printf("results identical between memory and disk in every pass: %t\n", rep.ResultsMatch)
	name, err := runinfo.WriteReport(*out, "bench_query", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	if !rep.ResultsMatch {
		return fmt.Errorf("memory and disk results differ: this is a bug")
	}
	return nil
}

// ------------------------------------------------------------- helpers ----

// warnPower tells the operator, before the long part of a run, that its timings
// will not be comparable with runs on mains power. The report records it too.
func warnPower(i runinfo.Info) {
	if i.PowerSource == "battery" {
		fmt.Fprintln(os.Stderr, "WARNING: running on battery; the CPU is probably throttled and these timings are not comparable with runs on AC power")
	}
}

func summarize(xs []float64) Latency {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	var sum float64
	for _, x := range s {
		sum += x
	}
	return Latency{Queries: len(s), MeanUS: sum / float64(len(s)), P50US: pct(s, 0.50), P95US: pct(s, 0.95), P99US: pct(s, 0.99), MaxUS: s[len(s)-1]}
}

// pct is the nearest-rank percentile of a sorted slice.
func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(p*float64(len(sorted)) + 0.999999999)
	rank = min(max(rank, 1), len(sorted))
	return sorted[rank-1]
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func budgetName(b int64) string {
	if b == 0 {
		return "unlimited"
	}
	return mib(b)
}

func mib(b int64) string {
	if b < 1<<20 {
		return fmt.Sprintf("%d KiB", b>>10)
	}
	return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
}
