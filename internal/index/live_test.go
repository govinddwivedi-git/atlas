package index

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// docsNamed returns n random documents whose external IDs are prefix-NNNNN.
func docsNamed(rng *rand.Rand, prefix string, n, vocab int) []Document {
	docs := randomDocs(rng, n, vocab)
	for i := range docs {
		docs[i].ExtID = prefix + docs[i].ExtID
	}
	return docs
}

func buildDocs(t testing.TB, docs []Document) func(string) error {
	return func(dir string) error {
		b, err := NewBuilder(BuilderOptions{MemBudget: 2000, TempDir: t.TempDir()})
		if err != nil {
			return err
		}
		for _, d := range docs {
			if err := b.Add(d); err != nil {
				b.Abort()
				return err
			}
		}
		_, err = b.Finish(dir)
		return err
	}
}

// checkAgainstModel verifies that a snapshot's live documents are exactly the
// model's: same IDs, same lengths, same postings (term -> doc -> tf).
func checkAgainstModel(t *testing.T, s *Snapshot, model map[string]Document) {
	t.Helper()
	r := s.Reader()
	if r.NumLive() != len(model) {
		t.Fatalf("live docs = %d, model has %d", r.NumLive(), len(model))
	}
	var docs []Document
	for _, d := range model {
		docs = append(docs, d)
	}
	ref := memOf(t, docs)
	byID := map[string]DocID{}
	for d := 0; d < ref.NumDocs(); d++ {
		byID[ref.ExternalID(DocID(d))] = DocID(d)
	}
	for d := 0; d < r.NumDocs(); d++ {
		if r.Deleted(DocID(d)) {
			continue
		}
		id := r.ExternalID(DocID(d))
		rd, ok := byID[id]
		if !ok {
			t.Fatalf("snapshot has live doc %q the model does not", id)
		}
		for f := uint8(0); f < NumFields; f++ {
			if r.DocLen(f, DocID(d)) != ref.DocLen(f, rd) {
				t.Fatalf("doc %q field %d length differs", id, f)
			}
		}
		if g, ok := s.Find(id); !ok || g != DocID(d) {
			t.Fatalf("Find(%q) = %d,%v want %d", id, g, ok, d)
		}
	}
	for _, key := range ref.Terms() {
		want := map[string]uint32{}
		for it := ref.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
			want[ref.ExternalID(it.DocID())] = it.Freq()
		}
		got := map[string]uint32{}
		for it := r.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
			got[r.ExternalID(it.DocID())] = it.Freq()
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("postings of %v differ: got %d docs, want %d", key, len(got), len(want))
		}
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
}

// Random sequences of adds, deletes, updates and merges must leave the index
// holding exactly the documents a plain map says it should, also after reopen.
func TestIndexRandomOperationsMatchModel(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		rng := rand.New(rand.NewSource(seed))
		dir := filepath.Join(t.TempDir(), "ix")
		ix, err := OpenIndex(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		model := map[string]Document{}
		next := 0
		policy := MergePolicy{Factor: 3, FloorDocs: 20, MaxDeleteRatio: 0.4}
		for step := 0; step < 25; step++ {
			var ops CommitOps
			var add []Document
			switch rng.Intn(4) {
			case 0, 1: // add new documents
				for i := 0; i < 1+rng.Intn(30); i++ {
					next++
					d := docsNamed(rng, "", 1, 12)[0]
					d.ExtID = fmt.Sprintf("d%05d", next)
					add = append(add, d)
				}
			case 2: // delete some
				for id := range model {
					if rng.Intn(3) == 0 {
						ops.Delete = append(ops.Delete, id)
					}
				}
				ops.Delete = append(ops.Delete, "never-existed")
			case 3: // update some: delete + new version in one commit
				for id := range model {
					if rng.Intn(4) == 0 {
						d := docsNamed(rng, "", 1, 12)[0]
						d.ExtID = id
						add = append(add, d)
						ops.Delete = append(ops.Delete, id)
					}
				}
			}
			if len(add) > 0 {
				ops.Build = buildDocs(t, add)
			}
			res, err := ix.Commit(ops)
			if err != nil {
				t.Fatalf("seed %d step %d: %v", seed, step, err)
			}
			for _, id := range ops.Delete {
				delete(model, id)
			}
			for _, d := range add {
				model[d.ExtID] = d
			}
			if len(ops.Delete) > 0 && res.Missing == 0 && ops.Delete[len(ops.Delete)-1] == "never-existed" {
				t.Fatal("unknown ID not counted as missing")
			}
			if rng.Intn(3) == 0 {
				if _, err := ix.MaybeMerge(policy); err != nil {
					t.Fatal(err)
				}
			}
			s := ix.Snapshot()
			checkAgainstModel(t, s, model)
			s.Release()
		}
		if _, err := ix.MaybeMerge(policy); err != nil {
			t.Fatal(err)
		}
		ix.Close()
		// Reopen: same content, and the directory holds nothing unreferenced.
		ix, err = OpenIndex(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		s := ix.Snapshot()
		checkAgainstModel(t, s, model)
		m, _ := ReadManifest(dir)
		want := len(m.Segments) + len(m.Deletes)
		if len(m.Segments) > 0 {
			want++ // MANIFEST
		}
		if got := listDir(t, dir); len(got) != want {
			t.Fatalf("seed %d: directory holds %v, manifest %+v", seed, got, m)
		}
		s.Release()
		ix.Close()
	}
}

func TestCommitRejectsDuplicateIDs(t *testing.T) {
	rng := rand.New(rand.NewSource(71))
	ix, err := OpenIndex(filepath.Join(t.TempDir(), "ix"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	a := docsNamed(rng, "a", 10, 8)
	if _, err := ix.Commit(CommitOps{Build: buildDocs(t, a)}); err != nil {
		t.Fatal(err)
	}
	before, _ := ReadManifest(ix.Dir())
	_, err = ix.Commit(CommitOps{Build: buildDocs(t, a[:1])})
	if !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("err = %v, want ErrDuplicateID", err)
	}
	after, _ := ReadManifest(ix.Dir())
	if after.Generation != before.Generation || len(listDir(t, ix.Dir())) != 2 {
		t.Fatalf("a rejected commit changed the index: %+v %v", after, listDir(t, ix.Dir()))
	}
	// Deleting the old version in the same commit makes it an update.
	if _, err := ix.Commit(CommitOps{Build: buildDocs(t, a[:1]), Delete: []string{a[0].ExtID}}); err != nil {
		t.Fatal(err)
	}
	// A commit that changes nothing does not advance the generation.
	if _, err := ix.Commit(CommitOps{Delete: []string{"nope"}}); err != nil {
		t.Fatal(err)
	}
	m, _ := ReadManifest(ix.Dir())
	if m.Generation != before.Generation+1 {
		t.Fatalf("generation %d", m.Generation)
	}
}

// A snapshot keeps seeing the old state, and the files of a merged-away
// segment survive until it is released.
func TestSnapshotIsolationAndDeferredDelete(t *testing.T) {
	rng := rand.New(rand.NewSource(72))
	ix, err := OpenIndex(filepath.Join(t.TempDir(), "ix"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	model := map[string]Document{}
	for i := 0; i < 4; i++ {
		docs := docsNamed(rng, fmt.Sprintf("s%d-", i), 20, 8)
		for _, d := range docs {
			model[d.ExtID] = d
		}
		if _, err := ix.Commit(CommitOps{Build: buildDocs(t, docs)}); err != nil {
			t.Fatal(err)
		}
	}
	old := ix.Snapshot()
	oldModel := map[string]Document{}
	for k, v := range model {
		oldModel[k] = v
	}
	oldSegs := listDir(t, ix.Dir())

	var del []string
	for id := range model {
		if rng.Intn(2) == 0 {
			del = append(del, id)
			delete(model, id)
		}
	}
	if _, err := ix.Commit(CommitOps{Delete: del}); err != nil {
		t.Fatal(err)
	}
	if n, err := ix.MaybeMerge(MergePolicy{Factor: 4, FloorDocs: 1000}); err != nil || n == 0 {
		t.Fatalf("merge: %d %v", n, err)
	}
	now := ix.Snapshot()
	if now.NumSegments() != 1 {
		t.Fatalf("segments after merge: %d", now.NumSegments())
	}
	checkAgainstModel(t, now, model)
	checkAgainstModel(t, old, oldModel) // untouched by the commit and the merge
	for _, name := range oldSegs {
		if len(name) > 4 && name[:4] == "seg-" {
			if _, err := os.Stat(filepath.Join(ix.Dir(), name)); err != nil {
				t.Fatalf("%s removed while a snapshot still uses it", name)
			}
		}
	}
	old.Release()
	old.Release() // idempotent
	m, _ := ReadManifest(ix.Dir())
	for _, name := range oldSegs {
		if len(name) > 4 && name[:4] == "seg-" && name != m.Segments[0] {
			if _, err := os.Stat(filepath.Join(ix.Dir(), name)); err == nil {
				t.Fatalf("%s not removed after the last snapshot released it", name)
			}
		}
	}
	now.Release()
}

func TestChooseMerge(t *testing.T) {
	p := MergePolicy{Factor: 4, FloorDocs: 100, MaxDeleteRatio: 0.3}
	seg := func(docs, del int) SegInfo { return SegInfo{Docs: docs, Deleted: del} }
	cases := []struct {
		name       string
		in         []SegInfo
		start, end int
		ok         bool
	}{
		{"empty", nil, 0, 0, false},
		{"too few", []SegInfo{seg(10, 0), seg(10, 0), seg(10, 0)}, 0, 0, false},
		{"four small", []SegInfo{seg(10, 0), seg(20, 0), seg(5, 0), seg(99, 0)}, 0, 4, true},
		{"big one first", []SegInfo{seg(100000, 0), seg(10, 0), seg(10, 0), seg(10, 0), seg(10, 0)}, 1, 5, true},
		{"mixed tiers", []SegInfo{seg(10, 0), seg(5000, 0), seg(10, 0), seg(10, 0)}, 0, 0, false},
		{"delete heavy", []SegInfo{seg(1000, 0), seg(1000, 400), seg(1000, 0)}, 1, 2, true},
		{"deletes below threshold", []SegInfo{seg(1000, 300), seg(1000, 0)}, 0, 0, false},
		{"live counts decide the tier", []SegInfo{seg(5000, 4900), seg(10, 0), seg(10, 0), seg(10, 0)}, 0, 1, true},
	}
	for _, c := range cases {
		s, e, ok := ChooseMerge(c.in, p)
		if ok != c.ok || (ok && (s != c.start || e != c.end)) {
			t.Errorf("%s: got [%d,%d) %v, want [%d,%d) %v", c.name, s, e, ok, c.start, c.end, c.ok)
		}
	}
}

// Simulate a long stream of equal flushes: the policy must keep the segment
// count logarithmic and rewrite each document only O(log N) times.
func TestMergePolicyBoundsSegmentsAndWriteAmplification(t *testing.T) {
	p := MergePolicy{Factor: 4, FloorDocs: 100}
	var segs []SegInfo
	written, flushed, maxSegs := 0, 0, 0
	for i := 0; i < 2000; i++ {
		segs = append(segs, SegInfo{Docs: 100})
		written += 100
		flushed += 100
		for {
			s, e, ok := ChooseMerge(segs, p)
			if !ok {
				break
			}
			sum := 0
			for _, x := range segs[s:e] {
				sum += x.Live()
			}
			written += sum
			segs = append(append(append([]SegInfo(nil), segs[:s]...), SegInfo{Docs: sum}), segs[e:]...)
		}
		maxSegs = max(maxSegs, len(segs))
	}
	amp := float64(written) / float64(flushed)
	t.Logf("2000 flushes: max segments %d, final %d, write amplification %.2f", maxSegs, len(segs), amp)
	if maxSegs > 3*8 || amp > 8 {
		t.Fatalf("policy is not logarithmic: %d segments, amplification %.1f", maxSegs, amp)
	}
}

// Searchers run while a writer commits and merges; every snapshot must be
// internally consistent (its own live count and a readable postings list).
func TestConcurrentReadersDuringCommitsAndMerges(t *testing.T) {
	rng := rand.New(rand.NewSource(73))
	ix, err := OpenIndex(filepath.Join(t.TempDir(), "ix"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	key := TermKey{FieldBody, "t000"}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s := ix.Snapshot()
				rd := s.Reader()
				seen := 0
				for it := rd.Postings(key); it.DocID() != NoMoreDocs; it.Next() {
					if rd.Deleted(it.DocID()) || rd.ExternalID(it.DocID()) == "" {
						errs <- errors.New("deleted or unknown doc returned")
					}
					_ = it.Positions()
					seen++
				}
				if seen > rd.NumLive() {
					errs <- errors.New("more postings than live docs")
				}
				if err := rd.Err(); err != nil {
					errs <- err
				}
				s.Release()
			}
		}()
	}
	var ids []string
	for i := 0; i < 40; i++ {
		docs := docsNamed(rng, fmt.Sprintf("c%d-", i), 15, 5)
		var del []string
		if len(ids) > 20 {
			del = ids[:10]
			ids = ids[10:]
		}
		if _, err := ix.Commit(CommitOps{Build: buildDocs(t, docs), Delete: del}); err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			ids = append(ids, d.ExtID)
		}
		if i%3 == 0 {
			if _, err := ix.MaybeMerge(MergePolicy{Factor: 3, FloorDocs: 30}); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
}
