package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

// bench segments: what does reading through several segments cost, and what
// does merging them cost? The SciFact documents are cut into N consecutive
// segments, read through a MultiReader, and compared with the single merged
// segment. With no deletions every N must return bit-identical hits to N=1
// (a mismatch aborts the run). A final row deletes 20% of the documents.

type SegRow struct {
	Label        string  `json:"label"`
	Segments     int     `json:"segments"`
	DeletedPct   int     `json:"deleted_percent"`
	Latency      Latency `json:"latency_wand_k10"`
	MergeSeconds float64 `json:"merge_seconds_median,omitempty"`
	MergedBytes  int64   `json:"merged_bytes,omitempty"`
}

type SegReport struct {
	runinfo.Info
	Passes       int      `json:"passes"`
	Queries      int      `json:"queries"`
	Docs         int      `json:"docs"`
	Clock        string   `json:"per_query_clock"`
	ResultsMatch bool     `json:"all_split_counts_returned_identical_hits"`
	Rows         []SegRow `json:"rows"`
	Note         string   `json:"note"`
}

func segmentsCmd(args []string) error {
	fs := flag.NewFlagSet("segments", flag.ExitOnError)
	beir := fs.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	passes := fs.Int("passes", 5, "measured passes per configuration")
	work := fs.String("work", "", "scratch directory (default: system temp)")
	out := fs.String("out", "results", "directory for result files")
	fs.Parse(args)

	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	queries, err := ds.QueriesFor("train")
	if err != nil {
		return err
	}
	opts := analysis.Options{Identifiers: false, CamelCase: true}
	an := analysis.New(opts)
	docs := make([]index.Document, len(ds.Docs))
	for i, d := range ds.Docs {
		docs[i] = index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}
	}
	dir, err := os.MkdirTemp(*work, "atlas-segs-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	// split writes docs as n consecutive segments.
	split := func(tag string, n int) ([]*index.Segment, error) {
		var segs []*index.Segment
		for i := 0; i < n; i++ {
			lo, hi := len(docs)*i/n, len(docs)*(i+1)/n
			m := index.NewMem()
			for _, d := range docs[lo:hi] {
				if _, err := m.Add(d); err != nil {
					return nil, err
				}
			}
			p := filepath.Join(dir, fmt.Sprintf("%s-%03d", tag, i))
			if err := index.WriteSegment(p, m); err != nil {
				return nil, err
			}
			s, err := index.OpenSegment(p, false)
			if err != nil {
				return nil, err
			}
			segs = append(segs, s)
		}
		return segs, nil
	}

	rep := SegReport{
		Info: runinfo.Collect(), Passes: *passes, Queries: len(queries), Docs: len(docs), Clock: clockName, ResultsMatch: true,
		Note: "Single thread, warm cache, WAND k=10 on SciFact train queries (tuning split). Per-query time covers statistics, " +
			"scoring and top-k. Configurations run in rotating order each pass. merge_seconds is the median of 3 merges of the " +
			"N segments into one, including fsync. The 20%-deleted row: documents chosen at random (fixed seed); its hits differ " +
			"from the merged row by design (deleted documents still count in statistics until merged) so no equality is claimed there.",
	}
	warnPower(rep.Info)

	type config struct {
		row  SegRow
		r    index.Reader
		segs []*index.Segment
		lat  []float64
	}
	var cfgs []*config
	for _, n := range []int{1, 2, 4, 8, 16, 32, 64} {
		segs, err := split(fmt.Sprintf("n%d", n), n)
		if err != nil {
			return err
		}
		mr, err := index.NewMultiReader(segs, nil)
		if err != nil {
			return err
		}
		c := &config{row: SegRow{Label: fmt.Sprintf("%d segments", n), Segments: n}, r: mr, segs: segs}
		if n > 1 {
			var times []float64
			for rep := 0; rep < 3; rep++ {
				p := filepath.Join(dir, fmt.Sprintf("merge-%d-%d", n, rep))
				t0 := time.Now()
				if err := index.MergeSegments(p, segs, nil); err != nil {
					return err
				}
				times = append(times, time.Since(t0).Seconds())
				if rep == 0 {
					c.row.MergedBytes = dirSize(p)
				}
			}
			c.row.MergeSeconds = median(times)
		}
		cfgs = append(cfgs, c)
	}
	// 20% deleted, 8 segments, and the merge of exactly those.
	segs8, err := split("del8", 8)
	if err != nil {
		return err
	}
	rng := rand.New(rand.NewSource(7))
	dels := make([]*index.Bitset, len(segs8))
	for i, s := range segs8 {
		dels[i] = index.NewBitset(s.NumDocs())
		for d := 0; d < s.NumDocs(); d++ {
			if rng.Intn(5) == 0 {
				dels[i].Set(uint32(d))
			}
		}
	}
	mr, err := index.NewMultiReader(segs8, dels)
	if err != nil {
		return err
	}
	cfgs = append(cfgs, &config{row: SegRow{Label: "8 segments, 20% deleted", Segments: 8, DeletedPct: 20}, r: mr})
	mp := filepath.Join(dir, "merged-del")
	t0 := time.Now()
	if err := index.MergeSegments(mp, segs8, dels); err != nil {
		return err
	}
	mergeDel := time.Since(t0).Seconds()
	mseg, err := index.OpenSegment(mp, false)
	if err != nil {
		return err
	}
	cfgs = append(cfgs, &config{row: SegRow{Label: "same, after merging (1 segment)", Segments: 1, MergeSeconds: mergeDel, MergedBytes: dirSize(mp)}, r: mseg})

	pass := func(c *config, record bool) [32]byte {
		runtime.GC()
		h := sha256.New()
		for _, q := range queries {
			keys := search.QueryKeys(an, q.Text)
			t0 := nowNS()
			res := search.Run(search.AlgoWAND, c.r, search.CollectStats(c.r, keys), search.DefaultParams, search.Query{Keys: keys}, 10)
			d := float64(nowNS()-t0) / 1e3
			if record {
				c.lat = append(c.lat, d)
			}
			for _, hit := range res.Hits {
				fmt.Fprintf(h, "%s:%x,", hit.ExtID, hit.Score)
			}
			h.Write([]byte{'\n'})
		}
		var fp [32]byte
		copy(fp[:], h.Sum(nil))
		return fp
	}
	var base [32]byte
	for i, c := range cfgs {
		fp := pass(c, false) // warm-up
		if i == 0 {
			base = fp
		}
		if c.row.DeletedPct == 0 && c.row.Label != "same, after merging (1 segment)" && fp != base {
			return fmt.Errorf("%s returned different hits than 1 segment: this is a bug", c.row.Label)
		}
	}
	for ps := 0; ps < *passes; ps++ {
		for j := range cfgs {
			c := cfgs[(ps+j)%len(cfgs)]
			fp := pass(c, true)
			if c.row.DeletedPct == 0 && c.row.Label != "same, after merging (1 segment)" && fp != base {
				return fmt.Errorf("%s pass %d: different hits: this is a bug", c.row.Label, ps)
			}
		}
	}
	fmt.Printf("%-34s %8s %8s %8s %8s | %10s\n", "", "mean µs", "p50 µs", "p95 µs", "p99 µs", "merge s")
	for _, c := range cfgs {
		c.row.Latency = summarize(c.lat)
		rep.Rows = append(rep.Rows, c.row)
		l := c.row.Latency
		fmt.Printf("%-34s %8.0f %8.0f %8.0f %8.0f | %10.3f\n", c.row.Label, l.MeanUS, l.P50US, l.P95US, l.P99US, c.row.MergeSeconds)
	}
	name, err := runinfo.WriteReport(*out, "bench_segments", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	return nil
}

func dirSize(dir string) int64 {
	var n int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}
