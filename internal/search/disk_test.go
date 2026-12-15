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

// The disk segment must be indistinguishable from the in-memory index it was
// built from: same hits, bit-identical scores, same amount of work. Every later
// optimization (WAND, Block-Max WAND) is checked against Exhaustive, so this is
// what lets them be checked against the disk reader too.

func writeAndOpen(t *testing.T, m *index.Mem) *index.Segment {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "seg")
	if err := index.WriteSegment(dir, m); err != nil {
		t.Fatal(err)
	}
	seg, err := index.OpenSegment(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seg.Close() })
	return seg
}

func sameResult(t *testing.T, label string, mem, disk Result) {
	t.Helper()
	// Score is compared with ==, i.e. bit for bit. BlocksDecoded is a property
	// of the disk format only (memory has no blocks), so it is left out.
	mem.Counters.BlocksDecoded, disk.Counters.BlocksDecoded = 0, 0
	if !reflect.DeepEqual(mem, disk) {
		t.Fatalf("%s: results differ\nmem  %+v\ndisk %+v", label, mem, disk)
	}
}

func TestDiskMatchesMemoryRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 40; trial++ {
		// Vocabulary sizes and document counts chosen so some terms span many
		// 128-posting blocks and others are rare or absent.
		vocab := make([]string, 5+rng.Intn(60))
		for i := range vocab {
			vocab[i] = fmt.Sprintf("w%02d", i)
		}
		randToks := func(n int) []analysis.Token {
			ts := make([]string, n)
			for i := range ts {
				// Skewed: low-numbered words are frequent.
				ts[i] = vocab[int(float64(len(vocab))*rng.Float64()*rng.Float64())]
			}
			return toks(ts...)
		}
		var docs []index.Document
		for i := 0; i < 1+rng.Intn(700); i++ {
			docs = append(docs, index.Document{
				ExtID: fmt.Sprintf("doc%04d", i),
				Title: randToks(rng.Intn(6)),
				Body:  randToks(rng.Intn(40)),
			})
		}
		m := build(t, docs...)
		seg := writeAndOpen(t, m)

		for q := 0; q < 25; q++ {
			var keys []index.TermKey
			for _, w := range rng.Perm(len(vocab))[:1+rng.Intn(min(6, len(vocab)))] {
				for f := uint8(0); f < index.NumFields; f++ {
					keys = append(keys, index.TermKey{Field: f, Term: vocab[w]})
				}
			}
			if rng.Intn(4) == 0 {
				keys = append(keys, tk(index.FieldBody, "absent"))
			}
			sortKeys(keys)
			k := 1 + rng.Intn(120)
			mem := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, k)
			disk := Exhaustive(seg, CollectStats(seg, keys), DefaultParams, keys, k)
			sameResult(t, fmt.Sprintf("trial %d query %d", trial, q), mem, disk)
		}
		if err := seg.Err(); err != nil {
			t.Fatalf("trial %d: segment reported %v", trial, err)
		}
	}
}

// On the real corpus: every SciFact train query, top 100, built through the
// SPIMI builder with a small budget so the segment really comes from a merge.
// Only train queries are used; the test split is not touched here.
func TestDiskMatchesMemorySciFactTrain(t *testing.T) {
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

	m := index.NewMem()
	b, err := index.NewBuilder(index.BuilderOptions{MemBudget: 4 << 20, TempDir: t.TempDir(), Analyzer: &opts})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds.Docs {
		doc := index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}
		if _, err := m.Add(doc); err != nil {
			t.Fatal(err)
		}
		if err := b.Add(doc); err != nil {
			t.Fatal(err)
		}
	}
	segDir := filepath.Join(t.TempDir(), "seg")
	st, err := b.Finish(segDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Runs < 2 {
		t.Fatalf("only %d run(s): the merge path was not exercised", st.Runs)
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
	if len(queries) != 809 {
		t.Fatalf("%d train queries, want 809", len(queries))
	}
	var scored int
	for _, q := range queries {
		keys := QueryKeys(an, q.Text)
		mem := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, 100)
		disk := Exhaustive(seg, CollectStats(seg, keys), DefaultParams, keys, 100)
		sameResult(t, "query "+q.ID, mem, disk)
		scored += disk.Counters.PostingsScored
	}
	if err := seg.Err(); err != nil {
		t.Fatal(err)
	}
	if scored == 0 {
		t.Fatal("no postings scored: the comparison was vacuous")
	}
	t.Logf("%d queries identical; %d postings scored in total", len(queries), scored)
}
