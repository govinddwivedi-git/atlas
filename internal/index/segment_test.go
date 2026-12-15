package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// randomDocs makes documents with a skewed vocabulary, so a few hot terms occur
// in most documents (postings lists longer than one 128-block) and most terms
// are rare. Positions mimic the analyzer: they never decrease, may jump (stop
// words) and may repeat (identifier tokens sharing a position).
func randomDocs(rng *rand.Rand, nDocs, vocab int) []Document {
	randToks := func(n int) []analysis.Token {
		toks := make([]analysis.Token, n)
		pos := uint32(0)
		for i := range toks {
			toks[i] = analysis.Token{Term: fmt.Sprintf("t%03d", rng.Intn(1+rng.Intn(vocab))), Pos: pos}
			pos += uint32(rng.Intn(3)) // 0 repeats the position, 2 leaves a gap
		}
		return toks
	}
	docs := make([]Document, nDocs)
	for i := range docs {
		docs[i] = Document{ExtID: fmt.Sprintf("doc-%05d", i), Title: randToks(rng.Intn(5)), Body: randToks(rng.Intn(40))}
	}
	rng.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
	return docs
}

func memOf(t testing.TB, docs []Document) *Mem {
	t.Helper()
	m := NewMem()
	for _, d := range docs {
		if _, err := m.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// writeAndOpen writes m as a segment in a fresh directory and opens it.
func writeAndOpen(t testing.TB, m *Mem) (*Segment, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "seg")
	if err := WriteSegment(dir, m); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSegment(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// assertSameReaders checks that two Readers are indistinguishable: global
// statistics, document data, and for every term the document frequency and the
// postings (doc, tf, positions), both walked with Next and with random Advance.
func assertSameReaders(t *testing.T, want *Mem, got Reader, rng *rand.Rand) {
	t.Helper()
	if got.NumDocs() != want.NumDocs() {
		t.Fatalf("NumDocs = %d, want %d", got.NumDocs(), want.NumDocs())
	}
	for f := uint8(0); f < NumFields; f++ {
		if got.TotalLen(f) != want.TotalLen(f) {
			t.Fatalf("TotalLen(%d) = %d, want %d", f, got.TotalLen(f), want.TotalLen(f))
		}
		for d := 0; d < want.NumDocs(); d++ {
			if got.DocLen(f, DocID(d)) != want.DocLen(f, DocID(d)) {
				t.Fatalf("DocLen(%d,%d) = %d, want %d", f, d, got.DocLen(f, DocID(d)), want.DocLen(f, DocID(d)))
			}
		}
	}
	for d := 0; d < want.NumDocs(); d++ {
		if got.ExternalID(DocID(d)) != want.ExternalID(DocID(d)) {
			t.Fatalf("ExternalID(%d) = %q, want %q", d, got.ExternalID(DocID(d)), want.ExternalID(DocID(d)))
		}
	}

	for _, key := range want.Terms() {
		if got.DF(key) != want.DF(key) {
			t.Fatalf("DF(%v) = %d, want %d", key, got.DF(key), want.DF(key))
		}
		// Lockstep walk with Next.
		a, b := want.Postings(key), got.Postings(key)
		for a.DocID() != NoMoreDocs {
			if b.DocID() != a.DocID() || b.Freq() != a.Freq() || !reflect.DeepEqual(b.Positions(), a.Positions()) {
				t.Fatalf("%v: doc %d/%d freq %d/%d positions %v/%v", key, b.DocID(), a.DocID(), b.Freq(), a.Freq(), b.Positions(), a.Positions())
			}
			a.Next()
			b.Next()
		}
		if b.DocID() != NoMoreDocs {
			t.Fatalf("%v: segment has extra postings after doc %d", key, b.DocID())
		}
		// Differential walk with random Advance and Next, never backwards.
		a, b = want.Postings(key), got.Postings(key)
		for a.DocID() != NoMoreDocs {
			if rng.Intn(3) == 0 {
				a.Next()
				b.Next()
			} else {
				target := a.DocID() + DocID(rng.Intn(60))
				a.Advance(target)
				b.Advance(target)
			}
			if a.DocID() != b.DocID() {
				t.Fatalf("%v: after skipping, doc %d vs %d", key, b.DocID(), a.DocID())
			}
			if a.DocID() != NoMoreDocs && (a.Freq() != b.Freq() || !reflect.DeepEqual(a.Positions(), b.Positions())) {
				t.Fatalf("%v doc %d: freq %d/%d positions %v/%v", key, a.DocID(), b.Freq(), a.Freq(), b.Positions(), a.Positions())
			}
		}
	}
	for _, absent := range []TermKey{{FieldBody, "zzz-absent"}, {FieldTitle, ""}, {7, "t000"}} {
		if got.DF(absent) != 0 || got.Postings(absent).DocID() != NoMoreDocs {
			t.Fatalf("absent key %v reported present", absent)
		}
	}
}

func TestSegmentMatchesMem(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 2, 7, 130, 400} {
		t.Run(fmt.Sprintf("docs=%d", n), func(t *testing.T) {
			m := memOf(t, randomDocs(rng, n, 60))
			seg, _ := writeAndOpen(t, m)
			assertSameReaders(t, m, seg, rng)
			if seg.NumTerms() != len(m.Terms()) {
				t.Fatalf("NumTerms = %d, want %d", seg.NumTerms(), len(m.Terms()))
			}
			if err := seg.Err(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Posting-list lengths around the 128-block boundary, the classic place for
// off-by-one errors in block decoding and in the skip table.
func TestSegmentBlockBoundaries(t *testing.T) {
	sizes := []int{1, 2, 127, 128, 129, 255, 256, 257, 300}
	var docs []Document
	for i := 0; i < 300; i++ {
		var terms []string
		for _, sz := range sizes {
			if i < sz {
				terms = append(terms, fmt.Sprintf("df%03d", sz))
			}
		}
		toks := make([]analysis.Token, len(terms))
		for j, tm := range terms {
			toks[j] = analysis.Token{Term: tm, Pos: uint32(j)}
		}
		docs = append(docs, Document{ExtID: fmt.Sprintf("d%03d", i), Body: toks})
	}
	m := memOf(t, docs)
	seg, _ := writeAndOpen(t, m)
	assertSameReaders(t, m, seg, rand.New(rand.NewSource(2)))
	for _, sz := range sizes {
		info, ok, err := seg.dict.Lookup(TermKey{FieldBody, fmt.Sprintf("df%03d", sz)})
		if err != nil || !ok || int(info.DF) != sz {
			t.Fatalf("df%03d: %+v %v %v", sz, info, ok, err)
		}
	}
}

// The block bounds must equal a brute-force computation from the Mem. Terms
// with more than one block keep them in the skip table; single-block terms keep
// them in the dictionary entry and have no skip table at all.
func TestBlockBoundsMatchBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	m := memOf(t, randomDocs(rng, 500, 40))
	seg, _ := writeAndOpen(t, m)
	var multi, single int
	for _, key := range m.Terms() {
		info, _, _ := seg.dict.Lookup(key)
		it, err := newDiskIter(seg, info)
		if err != nil {
			t.Fatal(err)
		}
		pl := m.postings[key]
		if want := SingleBlock(uint32(len(pl.docs))); it.single != want || (len(it.skip) == 0) != want {
			t.Fatalf("%v df=%d: single=%t skip bytes=%d", key, len(pl.docs), it.single, len(it.skip))
		}
		for b := 0; b < it.nb; b++ {
			lo, hi := b*codec.BlockSize, min((b+1)*codec.BlockSize, len(pl.docs))
			var maxTF uint32
			minLen := ^uint32(0)
			for i := lo; i < hi; i++ {
				maxTF = max(maxTF, pl.tfs[i])
				minLen = min(minLen, m.DocLen(key.Field, pl.docs[i]))
			}
			if it.single {
				if info.MaxTF != maxTF || info.MinLen != minLen {
					t.Fatalf("%v: dictionary bounds (%d,%d), want (%d,%d)", key, info.MaxTF, info.MinLen, maxTF, minLen)
				}
				if it.lastDoc(0) != uint32(pl.docs[hi-1]) {
					t.Fatalf("%v: last doc %d, want %d", key, it.lastDoc(0), pl.docs[hi-1])
				}
				single++
				continue
			}
			if info.MaxTF != 0 || info.MinLen != 0 {
				t.Fatalf("%v: multi-block term has dictionary bounds (%d,%d)", key, info.MaxTF, info.MinLen)
			}
			if it.entry(b, 0) != uint32(pl.docs[hi-1]) || it.entry(b, 1) != maxTF || it.entry(b, 2) != minLen {
				t.Fatalf("%v block %d: header (%d,%d,%d), want (%d,%d,%d)", key, b,
					it.entry(b, 0), it.entry(b, 1), it.entry(b, 2), pl.docs[hi-1], maxTF, minLen)
			}
			multi++
		}
	}
	if single < 50 || multi < 20 {
		t.Fatalf("corpus too small to be meaningful: %d single-block terms, %d multi-block blocks", single, multi)
	}
}

// Writing is deterministic: same index, byte-identical files.
func TestSegmentWriteIsDeterministic(t *testing.T) {
	m := memOf(t, randomDocs(rand.New(rand.NewSource(4)), 200, 50))
	d1, d2 := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	if err := WriteSegment(d1, m); err != nil {
		t.Fatal(err)
	}
	if err := WriteSegment(d2, m); err != nil {
		t.Fatal(err)
	}
	for _, name := range segmentFiles {
		a, _ := os.ReadFile(filepath.Join(d1, name))
		b, _ := os.ReadFile(filepath.Join(d2, name))
		if len(a) == 0 || !bytes.Equal(a, b) {
			t.Errorf("%s differs between two writes (len %d vs %d)", name, len(a), len(b))
		}
	}
}

var segmentFiles = []string{fileDict, filePostings, filePositions, fileDocLens, fileIDs, fileMeta}

func copyDir(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "copy")
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range segmentFiles {
		b, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func TestOpenSegmentDetectsDamage(t *testing.T) {
	m := memOf(t, randomDocs(rand.New(rand.NewSource(5)), 100, 30))
	_, good := writeAndOpen(t, m)

	for _, name := range segmentFiles {
		path := func(dir string) string { return filepath.Join(dir, name) }

		// A flipped byte in the middle of any file fails the checksum.
		dir := copyDir(t, good)
		b, _ := os.ReadFile(path(dir))
		b[len(b)/2] ^= 0x40
		os.WriteFile(path(dir), b, 0o644)
		if s, err := OpenSegment(dir, true); err == nil {
			s.Close()
			t.Errorf("%s: flipped byte not detected", name)
		} else if !errors.Is(err, codec.ErrChecksum) {
			t.Errorf("%s: flipped byte: err = %v, want checksum error", name, err)
		}

		// Truncation.
		dir = copyDir(t, good)
		b, _ = os.ReadFile(path(dir))
		os.WriteFile(path(dir), b[:len(b)-1], 0o644)
		if s, err := OpenSegment(dir, true); err == nil {
			s.Close()
			t.Errorf("%s: truncation not detected", name)
		}

		// Missing file.
		dir = copyDir(t, good)
		os.Remove(path(dir))
		if s, err := OpenSegment(dir, true); err == nil {
			s.Close()
			t.Errorf("%s: missing file not detected", name)
		}
	}

	// A file of the wrong kind in the right place.
	dir := copyDir(t, good)
	b, _ := os.ReadFile(filepath.Join(dir, fileDict))
	os.WriteFile(filepath.Join(dir, filePostings), b, 0o644)
	if s, err := OpenSegment(dir, true); !errors.Is(err, codec.ErrWrongKind) {
		if s != nil {
			s.Close()
		}
		t.Errorf("swapped file: err = %v, want wrong-kind error", err)
	}
}

// With checksum verification off the decoders are the last line of defence:
// damaged postings and positions may produce wrong data or an Err(), but never
// a panic or a hang.
func TestDamagedFilesNeverPanicWithoutCRC(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	m := memOf(t, randomDocs(rng, 150, 30))
	_, good := writeAndOpen(t, m)

	for _, name := range []string{filePostings, filePositions, fileDict} {
		for trial := 0; trial < 60; trial++ {
			dir := copyDir(t, good)
			b, _ := os.ReadFile(filepath.Join(dir, name))
			i := 8 + rng.Intn(len(b)-12) // payload bytes only
			b[i] ^= byte(1 + rng.Intn(255))
			os.WriteFile(filepath.Join(dir, name), b, 0o644)

			s, err := OpenSegment(dir, false)
			if err != nil {
				continue // structural damage caught at open
			}
			s.EachTerm(func(key TermKey, _ TermInfo) bool {
				for it := s.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
					it.Positions()
				}
				it2 := s.Postings(key)
				it2.Advance(DocID(rng.Intn(150)))
				return true
			})
			s.Close()
		}
	}
}

// Many goroutines reading one mapped segment (run with -race).
func TestSegmentConcurrentReaders(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	m := memOf(t, randomDocs(rng, 300, 40))
	seg, _ := writeAndOpen(t, m)

	sum := func(r Reader) (total uint64) {
		for _, key := range m.Terms() {
			for it := r.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
				total += uint64(it.DocID())*31 + uint64(it.Freq())
				for _, p := range it.Positions() {
					total += uint64(p)
				}
			}
		}
		return
	}
	want := sum(m)

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 3; r++ {
				if got := sum(seg); got != want {
					errs <- fmt.Sprintf("checksum %d, want %d", got, want)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestSegmentCloseIsIdempotent(t *testing.T) {
	m := memOf(t, randomDocs(rand.New(rand.NewSource(8)), 20, 10))
	seg, _ := writeAndOpen(t, m)
	if err := seg.Close(); err != nil {
		t.Fatal(err)
	}
	if err := seg.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWriteSegmentRefusesExistingDirectory(t *testing.T) {
	dir := t.TempDir() // exists
	if err := WriteSegment(dir, NewMem()); err == nil {
		t.Fatal("writing into an existing directory must fail, not mix files")
	}
}

// The first bytes of every file are the framing header; meta is readable JSON.
func TestSegmentFilesHaveHeadersAndMeta(t *testing.T) {
	m := memOf(t, randomDocs(rand.New(rand.NewSource(9)), 50, 20))
	seg, dir := writeAndOpen(t, m)
	for _, name := range segmentFiles {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		if string(b[:4]) != "ATLS" || binary.LittleEndian.Uint16(b[4:]) != codec.Version {
			t.Errorf("%s: bad header % x", name, b[:8])
		}
	}
	meta := seg.Meta()
	if meta.NumDocs != 50 || meta.NumTerms != uint64(len(m.Terms())) || meta.FormatVersion != int(codec.Version) {
		t.Errorf("meta = %+v", meta)
	}
	var postings uint64
	for _, key := range m.Terms() {
		postings += uint64(m.DF(key))
	}
	if meta.NumPostings != postings {
		t.Errorf("meta.NumPostings = %d, want %d", meta.NumPostings, postings)
	}
}

// Advance to every posting's doc ID and to its neighbours, from a fresh
// iterator each time. Random jumps rarely land exactly on the last document of
// a block, which is where a skip-table off-by-one hides; this covers every
// such target deterministically.
func TestAdvanceToEveryPostingAndNeighbours(t *testing.T) {
	for name, docs := range map[string][]Document{
		"random": randomDocs(rand.New(rand.NewSource(10)), 400, 40),
	} {
		m := memOf(t, docs)
		seg, _ := writeAndOpen(t, m)
		multi := 0
		for _, key := range m.Terms() {
			pl := m.postings[key]
			if len(pl.docs) > codec.BlockSize {
				multi++
			}
			for _, d := range pl.docs {
				for _, target := range []DocID{d - min(d, 1), d, d + 1} {
					a, b := m.Postings(key), seg.Postings(key)
					a.Advance(target)
					b.Advance(target)
					if a.DocID() != b.DocID() {
						t.Fatalf("%s %v: Advance(%d) = %d, memory says %d", name, key, target, b.DocID(), a.DocID())
					}
					if a.DocID() != NoMoreDocs && (a.Freq() != b.Freq() || !reflect.DeepEqual(a.Positions(), b.Positions())) {
						t.Fatalf("%s %v: Advance(%d) landed on doc %d with different freq/positions", name, key, target, a.DocID())
					}
				}
			}
		}
		if multi == 0 {
			t.Fatalf("%s: no multi-block terms; the test would prove nothing", name)
		}
	}
}

func TestSizeReportIsConsistent(t *testing.T) {
	m := memOf(t, randomDocs(rand.New(rand.NewSource(12)), 300, 50))
	seg, dir := writeAndOpen(t, m)
	r, err := seg.Sizes()
	if err != nil {
		t.Fatal(err)
	}
	var wantSkip int64 // 20 bytes per block, only for terms with more than one block
	for _, key := range m.Terms() {
		if df := len(m.postings[key].docs); !SingleBlock(uint32(df)) {
			wantSkip += int64((df+codec.BlockSize-1)/codec.BlockSize) * 20
		}
	}
	var sum int64
	for name, n := range r.Files {
		st, _ := os.Stat(filepath.Join(dir, name))
		if st.Size() != n {
			t.Errorf("%s: report says %d, file is %d", name, n, st.Size())
		}
		sum += n
	}
	if sum != r.Total {
		t.Errorf("Total %d != sum of files %d", r.Total, sum)
	}
	meta := seg.Meta()
	if r.SkipTableBytes != wantSkip || r.SkipTableBytes+r.BlockDataBytes != r.Files[filePostings]-12 {
		t.Errorf("postings.bin split: skip %d + blocks %d vs file %d", r.SkipTableBytes, r.BlockDataBytes, r.Files[filePostings])
	}
	if r.Raw.Postings != 8*int64(meta.NumPostings) || r.Raw.Positions != 4*int64(meta.NumPositions) {
		t.Errorf("raw baseline wrong: %+v", r.Raw)
	}
	// Compression must actually help on these parts, or the codec is pointless.
	if r.Files[filePostings] >= r.Raw.Postings || r.Files[filePositions] >= r.Raw.Positions {
		t.Errorf("no saving: postings %d vs raw %d, positions %d vs raw %d",
			r.Files[filePostings], r.Raw.Postings, r.Files[filePositions], r.Raw.Positions)
	}
}
