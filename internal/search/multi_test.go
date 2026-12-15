package search

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

// Segments cut from one corpus, read through a MultiReader, must rank exactly
// like one index over the whole corpus (no deletions), and with deletions must
// rank like the full index with the deleted documents filtered out. WAND and
// Block-Max WAND must agree with Exhaustive on it.

func multiFixture(t *testing.T, rng *rand.Rand, withDeletes bool) (*index.Mem, *index.MultiReader, map[string]bool, []string, []index.Document) {
	vocab := make([]string, 5+rng.Intn(50))
	for i := range vocab {
		vocab[i] = fmt.Sprintf("w%02d", i)
	}
	randToks := func(n int) []analysis.Token {
		ts := make([]string, n)
		for i := range ts {
			ts[i] = vocab[int(float64(len(vocab))*rng.Float64()*rng.Float64())]
		}
		return toks(ts...)
	}
	var docs []index.Document
	for i := 0; i < 2+rng.Intn(800); i++ {
		docs = append(docs, index.Document{ExtID: fmt.Sprintf("doc%04d", i), Title: randToks(rng.Intn(6)), Body: randToks(rng.Intn(40))})
	}
	full := build(t, docs...)

	var segs []*index.Segment
	var dels []*index.Bitset
	deleted := map[string]bool{}
	pDel := 0.0
	if withDeletes {
		pDel = []float64{0.1, 0.4, 0.9}[rng.Intn(3)]
	}
	for start := 0; start < len(docs); {
		end := min(len(docs), start+1+rng.Intn(len(docs)/2+1))
		g := docs[start:end]
		segs = append(segs, writeAndOpen(t, build(t, g...)))
		b := index.NewBitset(len(g))
		for i, d := range g {
			if rng.Float64() < pDel {
				b.Set(uint32(i))
				deleted[d.ExtID] = true
			}
		}
		dels = append(dels, b)
		start = end
	}
	m, err := index.NewMultiReader(segs, dels)
	if err != nil {
		t.Fatal(err)
	}
	return full, m, deleted, vocab, docs
}

func randKeys(rng *rand.Rand, vocab []string) []index.TermKey {
	var keys []index.TermKey
	for _, w := range rng.Perm(len(vocab))[:1+rng.Intn(min(6, len(vocab)))] {
		for f := uint8(0); f < index.NumFields; f++ {
			keys = append(keys, index.TermKey{Field: f, Term: vocab[w]})
		}
	}
	sortKeys(keys)
	return keys
}

func TestMultiReaderSearchMatchesSingleIndex(t *testing.T) {
	rng := rand.New(rand.NewSource(61))
	for trial := 0; trial < 25; trial++ {
		full, m, _, vocab, _ := multiFixture(t, rng, false)
		for q := 0; q < 20; q++ {
			keys := randKeys(rng, vocab)
			k := 1 + rng.Intn(60)
			want := Exhaustive(full, CollectStats(full, keys), DefaultParams, keys, k)
			for _, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
				got := Run(algo, m, CollectStats(m, keys), DefaultParams, Query{Keys: keys}, k)
				if !reflect.DeepEqual(got.Hits, want.Hits) {
					t.Fatalf("trial %d q %d %v: hits differ\n got %v\nwant %v", trial, q, algo, got.Hits, want.Hits)
				}
			}
		}
		if err := m.Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMultiReaderSearchWithDeletes(t *testing.T) {
	rng := rand.New(rand.NewSource(62))
	for trial := 0; trial < 25; trial++ {
		full, m, deleted, vocab, _ := multiFixture(t, rng, true)
		for q := 0; q < 20; q++ {
			keys := randKeys(rng, vocab)
			st := CollectStats(m, keys)
			// Oracle: the full index, all hits, minus deleted documents.
			// Statistics are the same by design (deleted docs still count).
			all := Exhaustive(full, CollectStats(full, keys), DefaultParams, keys, full.NumDocs())
			var live []Hit
			for _, h := range all.Hits {
				if !deleted[h.ExtID] {
					live = append(live, h)
				}
			}
			k := 1 + rng.Intn(60)
			want := live[:min(k, len(live))]
			for _, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
				got := Run(algo, m, st, DefaultParams, Query{Keys: keys}, k)
				if len(got.Hits) != len(want) {
					t.Fatalf("trial %d q %d %v: %d hits, want %d", trial, q, algo, len(got.Hits), len(want))
				}
				for i, h := range got.Hits {
					if h.ExtID != want[i].ExtID || h.Score != want[i].Score {
						t.Fatalf("trial %d q %d %v hit %d: %v want %v", trial, q, algo, i, h, want[i])
					}
					if deleted[h.ExtID] {
						t.Fatalf("deleted document %s returned", h.ExtID)
					}
				}
			}
		}
	}
}

// After MergeSegments the deleted documents are gone from the statistics too,
// so search equals a fresh index of the live documents, bit for bit.
func TestMergedSearchEqualsFreshBuild(t *testing.T) {
	rng := rand.New(rand.NewSource(63))
	for trial := 0; trial < 15; trial++ {
		_, m, deleted, vocab, docs := multiFixture(t, rng, true)
		var live []index.Document
		for _, d := range docs {
			if !deleted[d.ExtID] {
				live = append(live, d)
			}
		}
		if len(live) == 0 {
			continue
		}
		segs, dels := m.Parts()
		dir := filepath.Join(t.TempDir(), "merged")
		if err := index.MergeSegments(dir, segs, dels); err != nil {
			t.Fatal(err)
		}
		merged, err := index.OpenSegment(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		fresh := build(t, live...)
		for q := 0; q < 20; q++ {
			keys := randKeys(rng, vocab)
			k := 1 + rng.Intn(60)
			want := Exhaustive(fresh, CollectStats(fresh, keys), DefaultParams, keys, k)
			for _, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
				got := Run(algo, merged, CollectStats(merged, keys), DefaultParams, Query{Keys: keys}, k)
				if len(got.Hits) != len(want.Hits) {
					t.Fatalf("%v: %d hits want %d", algo, len(got.Hits), len(want.Hits))
				}
				for i := range got.Hits {
					if got.Hits[i].ExtID != want.Hits[i].ExtID || got.Hits[i].Score != want.Hits[i].Score {
						t.Fatalf("%v hit %d: %v want %v", algo, i, got.Hits[i], want.Hits[i])
					}
				}
			}
		}
		merged.Close()
	}
}
