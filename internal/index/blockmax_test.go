package index

import (
	"math/rand"
	"testing"
)

// brute computes, from the postings, the bounds a BlockMaxIterator must report
// for the block holding the first posting >= target, with blocks of 128.
func bruteBlock(m *Mem, key TermKey, from, target DocID) (last DocID, maxTF, minLen uint32) {
	pl := m.postings[key]
	// first posting >= max(target, current doc)
	start := -1
	for i, d := range pl.docs {
		if d >= target && d >= from {
			start = i
			break
		}
	}
	if start < 0 {
		return NoMoreDocs, 0, 0
	}
	lo := start / 128 * 128
	hi := min(lo+128, len(pl.docs))
	minLen = ^uint32(0)
	for i := lo; i < hi; i++ {
		maxTF = max(maxTF, pl.tfs[i])
		minLen = min(minLen, m.lens[key.Field][pl.docs[i]])
	}
	return pl.docs[hi-1], maxTF, minLen
}

// Memory and disk iterators must report exactly the bounds a brute-force pass
// over the postings gives, for random targets, from random current positions,
// and without moving the iterator.
func TestBlockMaxIteratorsAgreeWithBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(21))
	m := memOf(t, randomDocs(rng, 700, 40))
	seg, _ := writeAndOpen(t, m)
	var multi int
	for _, key := range m.Terms() {
		df := m.DF(key)
		if df > 128 {
			multi++
		}
		for _, name := range []string{"mem", "disk"} {
			var it BlockMaxIterator
			if name == "mem" {
				it = m.Postings(key).(BlockMaxIterator)
			} else {
				it = seg.Postings(key).(BlockMaxIterator)
			}
			// whole-list bounds
			var wantTF uint32
			wantLen := ^uint32(0)
			pl := m.postings[key]
			for i, d := range pl.docs {
				wantTF = max(wantTF, pl.tfs[i])
				wantLen = min(wantLen, m.lens[key.Field][d])
			}
			if tf, ln := it.ListBounds(); tf != wantTF || ln != wantLen {
				t.Fatalf("%s %v: list bounds (%d,%d), want (%d,%d)", name, key, tf, ln, wantTF, wantLen)
			}
			// Walk forward; at each step compare shallow results for a few targets
			// and check the iterator did not move.
			for step := 0; it.DocID() != NoMoreDocs; step++ {
				cur := it.DocID()
				for _, target := range []DocID{0, cur, cur + 1, cur + DocID(rng.Intn(300)), DocID(m.NumDocs()) + 5} {
					last, tf, ln := it.ShallowAdvance(target)
					wl, wtf, wln := bruteBlock(m, key, cur, target)
					if last != wl || tf != wtf || ln != wln {
						t.Fatalf("%s %v at doc %d target %d: got (%d,%d,%d), want (%d,%d,%d)", name, key, cur, target, last, tf, ln, wl, wtf, wln)
					}
					if it.DocID() != cur {
						t.Fatalf("%s %v: ShallowAdvance moved the iterator", name, key)
					}
				}
				it.Advance(cur + 1 + DocID(rng.Intn(60)))
			}
			if last, _, _ := it.ShallowAdvance(0); last != NoMoreDocs {
				t.Fatalf("%s %v: exhausted iterator reports block ending at %d", name, key, last)
			}
		}
	}
	if multi < 5 {
		t.Fatalf("only %d multi-block terms: corpus too small", multi)
	}
}

// A shallow advance must not decode blocks; Next and Advance do.
func TestShallowAdvanceDecodesNothing(t *testing.T) {
	rng := rand.New(rand.NewSource(22))
	m := memOf(t, randomDocs(rng, 700, 40))
	seg, _ := writeAndOpen(t, m)
	for _, key := range m.Terms() {
		if m.DF(key) <= 400 {
			continue
		}
		it := seg.Postings(key).(*diskIter)
		before := it.BlocksDecoded()
		if before != 1 {
			t.Fatalf("a new iterator has decoded %d blocks, want 1", before)
		}
		it.ListBounds()
		for target := DocID(0); target < 700; target += 37 {
			it.ShallowAdvance(target)
		}
		if got := it.BlocksDecoded(); got != before {
			t.Fatalf("shallow calls decoded %d blocks", got-before)
		}
		it.Advance(600)
		if it.BlocksDecoded() <= before {
			t.Fatal("Advance across blocks decoded nothing")
		}
		return
	}
	t.Fatal("no term with more than 400 postings")
}
