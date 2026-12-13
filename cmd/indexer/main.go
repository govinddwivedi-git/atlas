// Command indexer builds an on-disk index from a BEIR dataset with SPIMI and
// reports its size.
//
//	go run ./cmd/indexer -beir data/scifact -index index/scifact
//	go run ./cmd/indexer -stats index/scifact        # size report of an existing index
//
// The index directory holds a MANIFEST and segment directories (see
// internal/index). Phase 2 builds exactly one segment per index directory.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
)

// Report is written next to the other results.
type Report struct {
	runinfo.Info
	IndexDir    string            `json:"index_dir"`
	Segment     string            `json:"segment"`
	Analyzer    *analysis.Options `json:"analyzer"`
	Budget      int64             `json:"mem_budget_bytes"`
	Build       *BuildInfo        `json:"build,omitempty"`
	CorpusBytes int64             `json:"corpus_text_bytes,omitempty"`
	Meta        index.SegmentMeta `json:"segment_meta"`
	Sizes       index.SizeReport  `json:"sizes"`
	FileSHA256  map[string]string `json:"segment_file_sha256"`
}

// BuildInfo describes one build.
type BuildInfo struct {
	Seconds     float64 `json:"seconds"`
	Runs        int     `json:"runs"`
	PeakBytes   int64   `json:"peak_estimate_bytes"`
	MaxDocBytes int64   `json:"max_doc_estimate_bytes"`
}

func main() {
	beir := flag.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory to index")
	indexDir := flag.String("index", filepath.Join("index", "scifact"), "index directory to create")
	budget := flag.Int64("budget", 64<<20, "SPIMI memory budget in estimated bytes (0 = one run)")
	identifiers := flag.Bool("identifiers", false, "analyzer: emit full identifier tokens (default off: the frozen SciFact setting)")
	camel := flag.Bool("camel", true, "analyzer: split camelCase")
	replace := flag.Bool("replace", false, "delete an existing index in -index first (only if it holds a MANIFEST)")
	statsOnly := flag.String("stats", "", "print the size report of this existing index directory and exit")
	out := flag.String("out", "results", "directory for the JSON report")
	flag.Parse()

	var err error
	if *statsOnly != "" {
		err = stats(*statsOnly, nil, *out, 0, 0)
	} else {
		err = build(*beir, *indexDir, *budget, analysis.Options{Identifiers: *identifiers, CamelCase: *camel}, *replace, *out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func build(beir, indexDir string, budget int64, opts analysis.Options, replace bool, outDir string) error {
	if err := prepareIndexDir(indexDir, replace); err != nil {
		return err
	}
	ds, err := dataset.Load(beir)
	if err != nil {
		return err
	}
	an := analysis.New(opts)
	var corpusBytes int64
	var info BuildInfo

	start := time.Now()
	_, err = index.Publish(indexDir, func(segDir string) error {
		b, err := index.NewBuilder(index.BuilderOptions{MemBudget: budget, Analyzer: &opts})
		if err != nil {
			return err
		}
		for _, d := range ds.Docs {
			corpusBytes += int64(len(d.Title) + len(d.Text))
			if err := b.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
				b.Abort()
				return err
			}
		}
		st, err := b.Finish(segDir)
		info = BuildInfo{Runs: st.Runs, PeakBytes: st.PeakBytes, MaxDocBytes: st.MaxDocBytes}
		return err
	})
	if err != nil {
		return err
	}
	info.Seconds = time.Since(start).Seconds()
	fmt.Printf("indexed %d documents from %s in %.2fs (%d runs merged, peak estimate %d bytes)\n",
		len(ds.Docs), beir, info.Seconds, info.Runs, info.PeakBytes)
	return stats(indexDir, &info, outDir, corpusBytes, budget)
}

// prepareIndexDir refuses to touch an existing index unless asked to, and then
// only a directory that is recognizably an Atlas index.
func prepareIndexDir(dir string, replace bool) error {
	m, err := index.ReadManifest(dir)
	if err != nil {
		return err
	}
	if len(m.Segments) == 0 {
		return nil
	}
	if !replace {
		return fmt.Errorf("%s already holds an index (%d segment(s)); pass -replace to rebuild it", dir, len(m.Segments))
	}
	return os.RemoveAll(dir)
}

func stats(indexDir string, build *BuildInfo, outDir string, corpusBytes, budget int64) error {
	m, err := index.RecoverIndex(indexDir)
	if err != nil {
		return err
	}
	if len(m.Segments) != 1 {
		return fmt.Errorf("%s has %d segments; Phase 2 reads exactly one", indexDir, len(m.Segments))
	}
	segDir := filepath.Join(indexDir, m.Segments[0])
	seg, err := index.OpenSegment(segDir, true)
	if err != nil {
		return err
	}
	defer seg.Close()
	sizes, err := seg.Sizes()
	if err != nil {
		return err
	}
	hashes := map[string]string{}
	for name := range sizes.Files {
		if hashes[name], err = dataset.FileSHA256(filepath.Join(segDir, name)); err != nil {
			return err
		}
	}
	meta := seg.Meta()
	rep := Report{Info: runinfo.Collect(), IndexDir: indexDir, Segment: m.Segments[0], Analyzer: meta.Analyzer,
		Budget: budget, Build: build, CorpusBytes: corpusBytes, Meta: meta, Sizes: sizes, FileSHA256: hashes}
	printSizes(rep)

	name, err := runinfo.WriteReport(outDir, "index", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	return nil
}

func printSizes(r Report) {
	s := r.Sizes
	fmt.Printf("\nsegment %s: %d docs, %d terms, %d postings, %d positions, %d blocks\n",
		r.Segment, r.Meta.NumDocs, r.Meta.NumTerms, r.Meta.NumPostings, r.Meta.NumPositions, r.Meta.NumBlocks)
	if r.Analyzer != nil {
		fmt.Printf("analyzer: identifiers=%v camel=%v\n", r.Analyzer.Identifiers, r.Analyzer.CamelCase)
	}
	fmt.Printf("\n%-14s %12s %14s %8s\n", "file", "on disk", "fixed-width", "ratio")
	row := func(name string, disk, raw int64) {
		ratio := "-"
		if raw > 0 {
			ratio = fmt.Sprintf("%.2fx", float64(raw)/float64(disk))
		}
		fmt.Printf("%-14s %12d %14d %8s\n", name, disk, raw, ratio)
	}
	row("terms.dict", s.Files["terms.dict"], s.Raw.Dict)
	row("postings.bin", s.Files["postings.bin"], s.Raw.Postings)
	row("positions.bin", s.Files["positions.bin"], s.Raw.Positions)
	row("doclens.bin", s.Files["doclens.bin"], s.Raw.DocLens)
	row("ids.bin", s.Files["ids.bin"], s.Raw.IDs)
	fmt.Printf("%-14s %12d\n", "seg.meta", s.Files["seg.meta"])
	row("total", s.Total, s.Raw.Total)
	fmt.Printf("\npostings.bin: %d bytes of skip tables (%.1f%%), %d bytes of encoded blocks\n",
		s.SkipTableBytes, 100*float64(s.SkipTableBytes)/float64(s.Files["postings.bin"]), s.BlockDataBytes)
	if r.CorpusBytes > 0 {
		fmt.Printf("raw corpus text (titles + bodies): %d bytes; index is %.1f%% of it\n",
			r.CorpusBytes, 100*float64(s.Total)/float64(r.CorpusBytes))
	}
}
