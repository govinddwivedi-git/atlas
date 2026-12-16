package index

import (
	"bytes"
	"fmt"
	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// build runs a Builder over docs with the given budget and returns the segment
// directory and stats.
func build(t testing.TB, docs []Document, budget int64) (string, BuildStats) {
	t.Helper()
	b, err := NewBuilder(BuilderOptions{MemBudget: budget, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if err := b.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "seg")
	st, err := b.Finish(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, st
}

func assertSameFiles(t *testing.T, label, wantDir, gotDir string) {
	t.Helper()
	for _, name := range segmentFiles {
		want, err1 := os.ReadFile(filepath.Join(wantDir, name))
		got, err2 := os.ReadFile(filepath.Join(gotDir, name))
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: %s: %v %v", label, name, err1, err2)
		}
		if !bytes.Equal(want, got) {
			t.Fatalf("%s: %s differs (len %d vs %d)", label, name, len(got), len(want))
		}
	}
}

// The central property: whatever the memory budget, and therefore however many
// runs the merge has to combine, the segment is byte-for-byte the one the
// single-shot writer produces from the finished in-memory index.
func TestSPIMIOutputIsIndependentOfBudget(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, nDocs := range []int{0, 1, 3, 60, 450} {
		docs := randomDocs(rng, nDocs, 50)
		oracle := filepath.Join(t.TempDir(), "oracle")
		if err := WriteSegment(oracle, memOf(t, docs)); err != nil {
			t.Fatal(err)
		}
		for _, budget := range []int64{1, 300, 4000, 40000, 1 << 30, 0} {
			dir, st := build(t, docs, budget)
			assertSameFiles(t, fmt.Sprintf("docs=%d budget=%d (runs=%d)", nDocs, budget, st.Runs), oracle, dir)
			switch {
			case budget == 1 && nDocs > 1 && st.Runs < nDocs/2:
				t.Errorf("docs=%d budget=1 produced only %d runs; the merge path is not being exercised", nDocs, st.Runs)
			case (budget == 0 || budget == 1<<30) && st.Runs > 1:
				t.Errorf("docs=%d budget=%d should need one run, got %d", nDocs, budget, st.Runs)
			}
		}
	}
}

// With a tiny budget the merge really combines many runs, and a term spread
// over all of them comes out in the right order with the right postings.
func TestSPIMIManyRunsAndSearchableResult(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	docs := randomDocs(rng, 300, 40)
	m := memOf(t, docs)
	dir, st := build(t, docs, 500)
	if st.Runs < 20 {
		t.Fatalf("only %d runs; want many for this test to mean anything", st.Runs)
	}
	seg, err := OpenSegment(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	assertSameReaders(t, m, seg, rng)
	t.Logf("%d docs -> %d runs, peak estimate %d bytes, largest doc %d bytes", st.Docs, st.Runs, st.PeakBytes, st.MaxDocBytes)
}

// A flush happens as soon as the estimate reaches the budget, so the estimate
// just before a flush exceeds the budget by at most one document's worth.
func TestSPIMIBudgetIsRespected(t *testing.T) {
	docs := randomDocs(rand.New(rand.NewSource(3)), 400, 60)
	for _, budget := range []int64{2000, 10000, 50000} {
		_, st := build(t, docs, budget)
		if st.PeakBytes < budget {
			t.Errorf("budget %d: peak %d is below the budget, so nothing forced a flush", budget, st.PeakBytes)
		}
		if st.PeakBytes >= budget+st.MaxDocBytes {
			t.Errorf("budget %d: peak %d exceeds budget plus the largest document (%d)", budget, st.PeakBytes, st.MaxDocBytes)
		}
	}
}

func TestSPIMIEmptyBuild(t *testing.T) {
	dir, st := build(t, nil, 100)
	if st.Docs != 0 || st.Runs != 0 {
		t.Fatalf("stats = %+v", st)
	}
	seg, err := OpenSegment(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	if seg.NumDocs() != 0 || seg.NumTerms() != 0 {
		t.Fatalf("empty segment has %d docs, %d terms", seg.NumDocs(), seg.NumTerms())
	}
}

func TestSPIMIDuplicateIDRejectedAndBuilderStillUsable(t *testing.T) {
	b, _ := NewBuilder(BuilderOptions{MemBudget: 100, TempDir: t.TempDir()})
	docs := randomDocs(rand.New(rand.NewSource(4)), 5, 10)
	for _, d := range docs {
		if err := b.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Add(docs[2]); err == nil {
		t.Fatal("duplicate external id accepted")
	}
	st, err := b.Finish(filepath.Join(t.TempDir(), "seg"))
	if err != nil || st.Docs != 5 {
		t.Fatalf("Finish: %+v, %v (the rejected duplicate must not count)", st, err)
	}
}

func TestSPIMICleansUpTemporaryFiles(t *testing.T) {
	temp := t.TempDir()
	docs := randomDocs(rand.New(rand.NewSource(5)), 50, 20)

	b, _ := NewBuilder(BuilderOptions{MemBudget: 200, TempDir: temp})
	for _, d := range docs {
		b.Add(d)
	}
	if _, err := b.Finish(filepath.Join(t.TempDir(), "seg")); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(temp); len(left) != 0 {
		t.Errorf("Finish left %d temporary entries", len(left))
	}

	b, _ = NewBuilder(BuilderOptions{MemBudget: 200, TempDir: temp})
	for _, d := range docs {
		b.Add(d)
	}
	b.Abort()
	if left, _ := os.ReadDir(temp); len(left) != 0 {
		t.Errorf("Abort left %d temporary entries", len(left))
	}
}

// A damaged run must fail the build and leave no half-written segment behind.
func TestSPIMIDetectsCorruptRun(t *testing.T) {
	docs := randomDocs(rand.New(rand.NewSource(6)), 80, 20)
	b, _ := NewBuilder(BuilderOptions{MemBudget: 300, TempDir: t.TempDir()})
	for _, d := range docs {
		b.Add(d)
	}
	b.flush()
	if len(b.runs) < 3 {
		t.Fatalf("only %d runs", len(b.runs))
	}
	data, _ := os.ReadFile(b.runs[1])
	data[len(data)/2] ^= 0x10
	os.WriteFile(b.runs[1], data, 0o644)

	dir := filepath.Join(t.TempDir(), "seg")
	if _, err := b.Finish(dir); err == nil {
		t.Fatal("corrupt run was not detected")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("a failed build left a segment directory behind")
	}
}

// Run files must be safe to read even if they are garbage (never panic or loop).
func FuzzRunReader(f *testing.F) {
	rng := rand.New(rand.NewSource(7))
	mem := map[TermKey]*runPostings{}
	for i, d := range randomDocs(rng, 10, 8) {
		for term, ps := range groupPositions(d.Body) {
			k := TermKey{FieldBody, term}
			p := mem[k]
			if p == nil {
				p = &runPostings{}
				mem[k] = p
			}
			p.docs, p.tfs, p.pos = append(p.docs, uint32(i)), append(p.tfs, uint32(len(ps))), append(p.pos, ps...)
		}
	}
	path := filepath.Join(f.TempDir(), "seed-run")
	if err := writeRun(path, mem); err != nil {
		f.Fatal(err)
	}
	seed, _ := os.ReadFile(path)
	f.Add(seed)
	f.Add([]byte("ATRN\x00\x00\x00\x00\x00"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		p := filepath.Join(t.TempDir(), "run")
		os.WriteFile(p, b, 0o644)
		r, err := openRun(p, 0, 1<<16)
		if err != nil {
			return
		}
		defer r.close()
		var acc postingsAcc
		for i := 0; i < 1000; i++ {
			ok, err := r.advance()
			if err != nil || !ok {
				return
			}
			if r.readPostings(&acc) != nil {
				return
			}
		}
	})
}

// The analyzer options given to the builder are stored in seg.meta and come
// back from the opened segment; every other file is unaffected.
func TestSPIMIRecordsAnalyzerOptions(t *testing.T) {
	docs := randomDocs(rand.New(rand.NewSource(8)), 40, 20)
	opts := analysis.Options{Identifiers: true, CamelCase: false}
	b, err := NewBuilder(BuilderOptions{MemBudget: 500, TempDir: t.TempDir(), Analyzer: &opts})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		b.Add(d)
	}
	dir := filepath.Join(t.TempDir(), "seg")
	if _, err := b.Finish(dir); err != nil {
		t.Fatal(err)
	}
	seg, err := OpenSegment(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	if got := seg.Meta().Analyzer; got == nil || *got != opts {
		t.Fatalf("Meta().Analyzer = %+v, want %+v", got, opts)
	}

	oracle := filepath.Join(t.TempDir(), "oracle")
	if err := WriteSegment(oracle, memOf(t, docs)); err != nil {
		t.Fatal(err)
	}
	for _, name := range segmentFiles {
		if name == fileMeta {
			continue
		}
		want, _ := os.ReadFile(filepath.Join(oracle, name))
		got, _ := os.ReadFile(filepath.Join(dir, name))
		if !bytes.Equal(want, got) {
			t.Errorf("%s differs once an analyzer is recorded", name)
		}
	}
}
