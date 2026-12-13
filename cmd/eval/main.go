// Command eval measures retrieval quality (NDCG@10, Recall@100) of the
// engine on a BEIR dataset.
//
//	go run ./cmd/eval -split train -title-boost 0,1,2,3        # tuning grid
//	go run ./cmd/eval -split test                              # one frozen config
//	go run ./cmd/eval -index index/scifact                     # query an on-disk index
//
// Rules enforced here, not left to discipline:
//   - The test split runs exactly one configuration. A grid is refused, so
//     nothing can be tuned on test.
//   - Every test-split run is appended to results/test_ledger.jsonl.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/eval"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

// Config is one evaluated configuration.
type Config struct {
	K1          float64 `json:"k1"`
	B           float64 `json:"b"`
	TitleBoost  float64 `json:"title_boost"`
	Identifiers bool    `json:"identifiers"`
	CamelCase   bool    `json:"camel_case"`
}

// Run is the outcome for one configuration.
type Run struct {
	Config     Config            `json:"config"`
	Split      string            `json:"split"`
	NDCG10     float64           `json:"ndcg_at_10"`
	Recall100  float64           `json:"recall_at_100"`
	NumQueries int               `json:"num_queries"`
	Skipped    int               `json:"skipped_no_judgments"`
	BuildMS    float64           `json:"index_build_ms"`
	SearchMS   float64           `json:"search_total_ms"`
	PerQuery   []eval.QueryScore `json:"per_query,omitempty"`
}

// Meta is the run information plus what identifies the data that was used.
type Meta struct {
	runinfo.Info
	DataSHA256 map[string]string `json:"dataset_file_sha256"`
	ArchiveSHA string            `json:"dataset_archive_sha256,omitempty"`

	// Set when the queries ran against an on-disk index instead of one built in
	// memory: which index, and the hash of every segment file it read.
	IndexDir        string            `json:"index_dir,omitempty"`
	IndexSegment    string            `json:"index_segment,omitempty"`
	IndexFileSHA256 map[string]string `json:"index_file_sha256,omitempty"`
}

// Report is what a single invocation writes.
type Report struct {
	Meta Meta  `json:"meta"`
	Runs []Run `json:"runs"`
}

func main() {
	dataDir := flag.String("data", filepath.Join("data", "scifact"), "BEIR dataset directory")
	split := flag.String("split", "train", "qrels split to evaluate: train (tuning) or test (final)")
	k1s := flag.String("k1", "1.2", "BM25 k1; comma list allowed on the train split")
	bs := flag.String("b", "0.75", "BM25 b; comma list allowed on the train split")
	boosts := flag.String("title-boost", "2.0", "title weight; comma list allowed on the train split")
	idents := flag.String("identifiers", "true", "emit full identifier tokens; true,false allowed on train")
	camels := flag.String("camel", "true", "split camelCase; true,false allowed on train")
	outDir := flag.String("out", "results", "directory for result files")
	indexDir := flag.String("index", "", "query this on-disk index (built by cmd/indexer) instead of building one in memory")
	flag.Parse()

	if *indexDir != "" {
		// The analyzer is fixed by the index; a flag that disagrees with it
		// would silently evaluate something else.
		var bad []string
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "identifiers" || f.Name == "camel" {
				bad = append(bad, "-"+f.Name)
			}
		})
		if len(bad) > 0 {
			fmt.Fprintf(os.Stderr, "error: %s cannot be combined with -index: the analyzer comes from the index\n", strings.Join(bad, ", "))
			os.Exit(2)
		}
	}
	if err := run(*dataDir, *split, *k1s, *bs, *boosts, *idents, *camels, *indexDir, *outDir); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(dataDir, split, k1s, bs, boosts, idents, camels, indexDir, outDir string) error {
	configs, err := parseConfigs(k1s, bs, boosts, idents, camels)
	if err != nil {
		return err
	}
	var seg *index.Segment
	var segName string
	if indexDir != "" {
		if seg, segName, err = openOnlySegment(indexDir); err != nil {
			return err
		}
		defer seg.Close()
		an := seg.Meta().Analyzer
		if an == nil {
			return fmt.Errorf("%s: segment does not record its analyzer options; rebuild it with the current cmd/indexer", indexDir)
		}
		// The index decides the analyzer; the grid collapses over it.
		configs = dedupe(configs, func(c Config) Config { c.Identifiers, c.CamelCase = an.Identifiers, an.CamelCase; return c })
	}
	if split == "test" && len(configs) != 1 {
		return fmt.Errorf("the test split runs exactly one configuration (got %d); tuning on test is not allowed", len(configs))
	}

	ds, err := dataset.Load(dataDir)
	if err != nil {
		return err
	}
	queries, err := ds.QueriesFor(split)
	if err != nil {
		return err
	}
	meta, err := buildMeta(dataDir)
	if err != nil {
		return err
	}
	if seg != nil {
		if n := seg.Meta().NumDocs; n != len(ds.Docs) {
			return fmt.Errorf("%s holds %d documents but %s has %d: the index was built from different data", indexDir, n, dataDir, len(ds.Docs))
		}
		if err := addIndexMeta(&meta, indexDir, segName); err != nil {
			return err
		}
	}
	fmt.Printf("dataset %s: %d docs, %d %s queries | %s | %s\n", dataDir, len(ds.Docs), len(queries), split, meta.GoVersion, meta.CPUModel)

	report := Report{Meta: meta}
	var built index.Reader
	var builtFor analysis.Options
	var buildMS float64
	fmt.Printf("%-6s %-5s %-6s %-6s %-6s | %-8s %-10s\n", "k1", "b", "boost", "ident", "camel", "NDCG@10", "Recall@100")
	for _, c := range configs {
		opts := analysis.Options{Identifiers: c.Identifiers, CamelCase: c.CamelCase}
		an := analysis.New(opts)
		if seg != nil {
			built = seg
		} else if built == nil || builtFor != opts { // k1/b/boost are query-time; reuse the index
			start := time.Now()
			m, err := buildIndex(ds, an)
			if err != nil {
				return err
			}
			built = m
			builtFor, buildMS = opts, ms(time.Since(start))
		}
		params := search.Params{K1: c.K1, B: c.B, TitleBoost: c.TitleBoost}

		start := time.Now()
		sum := eval.Evaluate(queries, ds.Qrels[split], func(text string) []string {
			keys := search.QueryKeys(an, text)
			res := search.Exhaustive(built, search.CollectStats(built, keys), params, keys, 100)
			ids := make([]string, len(res.Hits))
			for i, h := range res.Hits {
				ids[i] = h.ExtID
			}
			return ids
		})
		r := Run{Config: c, Split: split, NDCG10: sum.NDCG10, Recall100: sum.Recall100,
			NumQueries: sum.NumQueries, Skipped: sum.Skipped, BuildMS: buildMS, SearchMS: ms(time.Since(start))}
		if len(configs) == 1 {
			r.PerQuery = sum.PerQuery
		}
		report.Runs = append(report.Runs, r)
		fmt.Printf("%-6g %-5g %-6g %-6t %-6t | %-8.4f %-10.4f\n", c.K1, c.B, c.TitleBoost, c.Identifiers, c.CamelCase, r.NDCG10, r.Recall100)
	}
	return writeReport(outDir, split, report)
}

// openOnlySegment opens the single segment of an index. Phase 2 indexes have
// exactly one; more is refused rather than silently reading part of the data.
func openOnlySegment(indexDir string) (*index.Segment, string, error) {
	m, err := index.RecoverIndex(indexDir)
	if err != nil {
		return nil, "", err
	}
	if len(m.Segments) != 1 {
		return nil, "", fmt.Errorf("%s has %d segments; evaluation reads exactly one", indexDir, len(m.Segments))
	}
	seg, err := index.OpenSegment(filepath.Join(indexDir, m.Segments[0]), true)
	if err != nil {
		return nil, "", err
	}
	return seg, m.Segments[0], nil
}

func addIndexMeta(m *Meta, indexDir, segName string) error {
	dir := filepath.Join(indexDir, segName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	m.IndexDir, m.IndexSegment, m.IndexFileSHA256 = filepath.ToSlash(indexDir), segName, map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if m.IndexFileSHA256[e.Name()], err = dataset.FileSHA256(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// dedupe maps every config and drops repeats, keeping first-seen order.
func dedupe(cs []Config, f func(Config) Config) []Config {
	seen := map[Config]bool{}
	var out []Config
	for _, c := range cs {
		if c = f(c); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func buildIndex(ds *dataset.Dataset, an *analysis.Analyzer) (*index.Mem, error) {
	m := index.NewMem()
	for _, d := range ds.Docs {
		if _, err := m.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func buildMeta(dataDir string) (Meta, error) {
	hashes := map[string]string{}
	files, _ := filepath.Glob(filepath.Join(dataDir, "*.jsonl"))
	qr, _ := filepath.Glob(filepath.Join(dataDir, "qrels", "*.tsv"))
	for _, f := range append(files, qr...) {
		h, err := dataset.FileSHA256(f)
		if err != nil {
			return Meta{}, err
		}
		hashes[filepath.ToSlash(strings.TrimPrefix(f, dataDir+string(filepath.Separator)))] = h
	}
	m := Meta{Info: runinfo.Collect(), DataSHA256: hashes}
	// If the original archive is present next to the data, record its hash too.
	if h, err := dataset.FileSHA256(filepath.Join(filepath.Dir(dataDir), "downloads", filepath.Base(dataDir)+".zip")); err == nil {
		m.ArchiveSHA = h
	}
	return m, nil
}

func writeReport(outDir, split string, r Report) error {
	name, err := runinfo.WriteReport(outDir, split, r)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	if split != "test" {
		return nil
	}
	// Test-split runs are recorded in an append-only ledger.
	line, err := json.Marshal(struct {
		Meta Meta   `json:"meta"`
		Run  Run    `json:"run"`
		File string `json:"report_file"`
	}{r.Meta, withoutPerQuery(r.Runs[0]), filepath.Base(name)})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(outDir, "test_ledger.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	fmt.Println("appended to", filepath.Join(outDir, "test_ledger.jsonl"))
	return nil
}

func withoutPerQuery(r Run) Run { r.PerQuery = nil; return r }

// parseConfigs expands the comma lists into the cartesian product, in a fixed
// order so repeated invocations print rows in the same order.
func parseConfigs(k1s, bs, boosts, idents, camels string) ([]Config, error) {
	k1, err := floats(k1s)
	if err != nil {
		return nil, fmt.Errorf("-k1: %w", err)
	}
	b, err := floats(bs)
	if err != nil {
		return nil, fmt.Errorf("-b: %w", err)
	}
	tb, err := floats(boosts)
	if err != nil {
		return nil, fmt.Errorf("-title-boost: %w", err)
	}
	id, err := bools(idents)
	if err != nil {
		return nil, fmt.Errorf("-identifiers: %w", err)
	}
	cm, err := bools(camels)
	if err != nil {
		return nil, fmt.Errorf("-camel: %w", err)
	}
	var out []Config
	for _, i := range id {
		for _, c := range cm {
			for _, x := range k1 {
				for _, y := range b {
					for _, z := range tb {
						out = append(out, Config{K1: x, B: y, TitleBoost: z, Identifiers: i, CamelCase: c})
					}
				}
			}
		}
	}
	return out, nil
}

func floats(s string) ([]float64, error) {
	var out []float64
	for _, p := range strings.Split(s, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func bools(s string) ([]bool, error) {
	var out []bool
	for _, p := range strings.Split(s, ",") {
		v, err := strconv.ParseBool(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
