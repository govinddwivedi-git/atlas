package index

import (
	"math/rand"
	"reflect"
	"testing"
)

func multiOf(t *testing.T, groups [][]Document, dels []*Bitset) *MultiReader {
	var segs []*Segment
	for _, g := range groups {
		segs = append(segs, openGroup(t, g))
	}
	m, err := NewMultiReader(segs, dels)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Without deletions a MultiReader is indistinguishable from one index over
// all the documents.
func TestMultiReaderMatchesMem(t *testing.T) {
	rng := rand.New(rand.NewSource(51))
	for trial := 0; trial < 30; trial++ {
		docs := randomDocs(rng, 1+rng.Intn(500), 5+rng.Intn(60))
		m := multiOf(t, splitDocs(rng, docs, 1+rng.Intn(6)), nil)
		assertSameReaders(t, memOf(t, docs), m, rng)
		if m.NumLive() != len(docs) {
			t.Fatal("NumLive")
		}
	}
}

// With deletions the postings are the full ones minus tombstoned documents.
func TestMultiReaderSkipsDeleted(t *testing.T) {
	rng := rand.New(rand.NewSource(52))
	for trial := 0; trial < 30; trial++ {
		docs := randomDocs(rng, 2+rng.Intn(500), 5+rng.Intn(40))
		groups := splitDocs(rng, docs, 1+rng.Intn(6))
		p := []float64{0.05, 0.3, 0.8, 1}[rng.Intn(4)]
		var dels []*Bitset
		for _, g := range groups {
			b := NewBitset(len(g))
			for i := range g {
				if rng.Float64() < p {
					b.Set(uint32(i))
				}
			}
			dels = append(dels, b)
		}
		m := multiOf(t, groups, dels)
		full := memOf(t, docs)
		for _, key := range full.Terms() {
			type post struct {
				d  DocID
				tf uint32
				ps []uint32
			}
			var want []post
			for it := full.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
				if !m.Deleted(it.DocID()) {
					want = append(want, post{it.DocID(), it.Freq(), append([]uint32(nil), it.Positions()...)})
				}
			}
			var got []post
			for it := m.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
				got = append(got, post{it.DocID(), it.Freq(), append([]uint32(nil), it.Positions()...)})
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("trial %d %v: got %d postings, want %d", trial, key, len(got), len(want))
			}
			// Advance lands on the first live posting >= target.
			it := m.Postings(key)
			for _, target := range []DocID{0, 3, 17, DocID(rng.Intn(len(docs) + 5))} {
				prev := it.DocID()
				got := it.Advance(target)
				lo := target
				if prev > lo && prev != NoMoreDocs {
					lo = prev
				}
				exp := NoMoreDocs
				if prev != NoMoreDocs {
					for _, w := range want {
						if w.d >= lo {
							exp = w.d
							break
						}
					}
				}
				if got != exp || it.DocID() != exp {
					t.Fatalf("%v: Advance(%d) from %d = %d, want %d", key, target, prev, got, exp)
				}
			}
		}
	}
}

func TestMultiReaderErrors(t *testing.T) {
	rng := rand.New(rand.NewSource(53))
	s := openGroup(t, randomDocs(rng, 10, 5))
	if _, err := NewMultiReader([]*Segment{s}, []*Bitset{NewBitset(3)}); err == nil {
		t.Error("mismatched tombstones accepted")
	}
	if _, err := NewMultiReader([]*Segment{s}, []*Bitset{nil, nil}); err == nil {
		t.Error("wrong number of tombstone sets accepted")
	}
	m, _ := NewMultiReader([]*Segment{s}, nil)
	if m.ExternalID(99) != "" || m.DocLen(FieldBody, 99) != 0 {
		t.Error("out-of-range doc")
	}
}

// ShallowAdvance must describe a real block: its last DocID is at or after the
// first posting >= target, and its bounds hold for every posting up to it.
func TestMultiShallowAdvanceBoundsHold(t *testing.T) {
	rng := rand.New(rand.NewSource(54))
	for trial := 0; trial < 30; trial++ {
		docs := randomDocs(rng, 300+rng.Intn(700), 3+rng.Intn(8))
		groups := splitDocs(rng, docs, 2+rng.Intn(4))
		var dels []*Bitset
		for _, g := range groups {
			b := NewBitset(len(g))
			for i := range g {
				if rng.Intn(4) == 0 {
					b.Set(uint32(i))
				}
			}
			dels = append(dels, b)
		}
		m := multiOf(t, groups, dels)
		for _, key := range memOf(t, docs).Terms() {
			var plain []DocID
			var tfs []uint32
			for it := m.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
				plain = append(plain, it.DocID())
				tfs = append(tfs, it.Freq())
			}
			it := m.Postings(key).(BlockMaxIterator)
			for i := 0; i < 6; i++ {
				target := DocID(rng.Intn(m.NumDocs() + 3))
				last, maxTF, minLen := it.ShallowAdvance(target)
				first := -1
				for j, d := range plain {
					if d >= target {
						first = j
						break
					}
				}
				if first < 0 {
					continue // only tombstoned postings remain; any answer is fine
				}
				// The block may end on a tombstoned document, so last can precede
				// the first live posting; it may never precede the target.
				if last == NoMoreDocs || last < target {
					t.Fatalf("%v target %d: block ends at %d", key, target, last)
				}
				for j := first; j < len(plain) && plain[j] <= last; j++ {
					if tfs[j] > maxTF || m.DocLen(key.Field, plain[j]) < minLen {
						t.Fatalf("%v: bounds (%d,%d) violated by doc %d (tf %d len %d), block ends %d",
							key, maxTF, minLen, plain[j], tfs[j], m.DocLen(key.Field, plain[j]), last)
					}
				}
			}
		}
	}
}
