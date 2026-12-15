package index

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

// splitDocs cuts docs into consecutive groups of random sizes.
func splitDocs(rng *rand.Rand, docs []Document, parts int) [][]Document {
	cuts := map[int]bool{}
	for len(cuts) < parts-1 && len(cuts) < len(docs)-1 {
		cuts[1+rng.Intn(len(docs)-1)] = true
	}
	var out [][]Document
	start := 0
	for i := 1; i <= len(docs); i++ {
		if i == len(docs) || cuts[i] {
			out = append(out, docs[start:i])
			start = i
		}
	}
	return out
}

func openGroup(t *testing.T, docs []Document) *Segment {
	s, _ := writeAndOpen(t, memOf(t, docs))
	return s
}

func sameFiles(t *testing.T, a, b string) {
	t.Helper()
	for _, name := range segmentFiles {
		x, err1 := os.ReadFile(filepath.Join(a, name))
		y, err2 := os.ReadFile(filepath.Join(b, name))
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if !bytes.Equal(x, y) {
			t.Fatalf("%s differs: %d vs %d bytes", name, len(x), len(y))
		}
	}
}

// Merging segments (with deletions) must give byte-for-byte the segment that a
// fresh build of the surviving documents gives.
func TestMergeEqualsFreshBuild(t *testing.T) {
	rng := rand.New(rand.NewSource(41))
	for trial := 0; trial < 40; trial++ {
		docs := randomDocs(rng, 20+rng.Intn(500), 5+rng.Intn(60))
		groups := splitDocs(rng, docs, 1+rng.Intn(6))
		var srcs []*Segment
		var dels []*Bitset
		var live []Document
		pDelete := []float64{0, 0.1, 0.5, 0.9}[rng.Intn(4)]
		for _, g := range groups {
			srcs = append(srcs, openGroup(t, g))
			bs := NewBitset(len(g))
			for i, d := range g {
				if rng.Float64() < pDelete {
					bs.Set(uint32(i))
				} else {
					live = append(live, d)
				}
			}
			dels = append(dels, bs)
		}
		if len(live) == 0 {
			continue
		}
		merged := filepath.Join(t.TempDir(), "merged")
		if err := MergeSegments(merged, srcs, dels); err != nil {
			t.Fatalf("trial %d: %v", trial, err)
		}
		fresh := filepath.Join(t.TempDir(), "fresh")
		if err := WriteSegment(fresh, memOf(t, live)); err != nil {
			t.Fatal(err)
		}
		sameFiles(t, merged, fresh)

		seg, err := OpenSegment(merged, true)
		if err != nil {
			t.Fatal(err)
		}
		assertSameReaders(t, memOf(t, live), seg, rng)
		seg.Close()
	}
}

func TestMergeEdgeCases(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	docs := randomDocs(rng, 30, 10)
	a, b := openGroup(t, docs[:10]), openGroup(t, docs[10:])
	out := func() string { return filepath.Join(t.TempDir(), "m") }

	// Everything deleted: refused, nothing left behind.
	all := NewBitset(10)
	for i := 0; i < 10; i++ {
		all.Set(uint32(i))
	}
	d := out()
	if err := MergeSegments(d, []*Segment{a}, []*Bitset{all}); err == nil {
		t.Error("merging only deleted documents accepted")
	}
	if _, err := os.Stat(d); err == nil {
		t.Error("a failed merge left a directory behind")
	}
	// Tombstones of the wrong size.
	if err := MergeSegments(out(), []*Segment{a, b}, []*Bitset{NewBitset(3), nil}); err == nil {
		t.Error("wrong-sized tombstones accepted")
	}
	if err := MergeSegments(out(), nil, nil); err == nil {
		t.Error("no segments accepted")
	}
	// Different analyzers cannot be merged.
	opts := analysis.Options{CamelCase: true}
	dirA := filepath.Join(t.TempDir(), "a")
	w, err := newSegmentWriter(dirA, []string{"x"}, [NumFields][]uint32{{1}, {1}})
	if err != nil {
		t.Fatal(err)
	}
	w.meta.Analyzer = &opts
	if err := w.addTerm(TermKey{FieldBody, "t"}, []uint32{0}, []uint32{1}, []uint32{0}); err != nil {
		t.Fatal(err)
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	other, err := OpenSegment(dirA, true)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := MergeSegments(out(), []*Segment{a, other}, nil); err == nil {
		t.Error("segments with different analyzers merged")
	}
	// A single segment with no deletions merges to identical bytes.
	one := out()
	if err := MergeSegments(one, []*Segment{a}, nil); err != nil {
		t.Fatal(err)
	}
	fresh := out()
	if err := WriteSegment(fresh, memOf(t, docs[:10])); err != nil {
		t.Fatal(err)
	}
	sameFiles(t, one, fresh)
}

func TestBitset(t *testing.T) {
	b := NewBitset(130)
	for _, d := range []uint32{0, 63, 64, 129} {
		if !b.Set(d) || b.Set(d) {
			t.Fatalf("Set(%d) must report newly-set once", d)
		}
	}
	if b.Set(130) || b.Has(130) || b.Has(9999) {
		t.Error("out of range")
	}
	if b.Count() != 4 || !b.Has(63) || b.Has(62) {
		t.Errorf("count %d", b.Count())
	}
	var nilSet *Bitset
	if nilSet.Has(0) {
		t.Error("nil set has no members")
	}
	p := filepath.Join(t.TempDir(), "d")
	if err := writeBitset(p, b); err != nil {
		t.Fatal(err)
	}
	got, err := readBitset(p, 130)
	if err != nil || got.Count() != 4 || !got.Has(129) || got.Has(128) {
		t.Fatalf("round trip: %v %+v", err, got)
	}
	if _, err := readBitset(p, 131); err == nil {
		t.Error("wrong document count accepted")
	}
	// A flipped byte is caught by the checksum.
	raw, _ := os.ReadFile(p)
	raw[len(raw)-6] ^= 0x10
	os.WriteFile(p, raw, 0o644)
	if _, err := readBitset(p, 130); err == nil {
		t.Error("corruption not detected")
	}
	// Stray high bits are refused.
	bad := b.encode()
	bad[len(bad)-1] = 0x80
	if _, err := decodeBitset(bad, 130); err == nil {
		t.Error("bits beyond the last document accepted")
	}
}
