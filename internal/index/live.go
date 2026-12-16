package index

import (
	"errors"
	"fmt"
	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// Index is a mutable, concurrently readable index directory: immutable
// segments plus tombstones, changed only by atomic commits.
//
// Readers take a Snapshot, which pins the exact segments and tombstones that
// were live at that moment. A commit or merge never touches what a snapshot
// sees: it writes new files, switches the manifest in one atomic rename, and
// retires the old segments, whose files are closed and deleted only when the
// last snapshot that uses them is released (Windows cannot delete a mapped
// file, so this is also a requirement there, not just tidiness).
//
// Writers (Commit, MaybeMerge) are serialised by one lock. A merge holds that
// lock for its whole duration, so updates wait for it; searches do not.
type Index struct {
	dir    string
	verify bool

	wmu sync.Mutex // serialises writers

	rmu sync.Mutex // guards cur and every handle's refs
	cur *state
}

// ErrDuplicateID is returned by Commit when a new document has the external
// ID of a live document that the same commit does not delete.
var ErrDuplicateID = errors.New("index: duplicate external ID")

type state struct {
	m       Manifest
	handles []*segHandle
	dels    []*Bitset // parallel to handles; nil = nothing deleted
	multi   *MultiReader
}

// segHandle is one open segment, shared by every state and snapshot using it.
type segHandle struct {
	name string
	dir  string
	seg  *Segment
	refs int  // guarded by Index.rmu
	dead bool // dropped from the manifest: delete the directory after the last release

	extOnce sync.Once
	ext     map[string]uint32
}

// lookup finds a document of this segment by external ID.
func (h *segHandle) lookup(id string) (uint32, bool) {
	h.extOnce.Do(func() {
		h.ext = make(map[string]uint32, h.seg.NumDocs())
		for d := 0; d < h.seg.NumDocs(); d++ {
			h.ext[h.seg.ExternalID(DocID(d))] = uint32(d)
		}
	})
	d, ok := h.ext[id]
	return d, ok
}

// OpenIndex opens (creating if needed) the index in dir, first removing the
// leftovers of any interrupted commit. verify checks every file's checksum.
func OpenIndex(dir string, verify bool) (*Index, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	m, err := RecoverIndex(dir)
	if err != nil {
		return nil, err
	}
	ix := &Index{dir: dir, verify: verify}
	st, err := ix.loadState(m, nil)
	if err != nil {
		return nil, err
	}
	ix.rmu.Lock()
	ix.cur = st
	ix.refState(st)
	ix.rmu.Unlock()
	return ix, nil
}

// loadState opens the segments of m, reusing handles from reuse by name.
func (ix *Index) loadState(m Manifest, reuse map[string]*segHandle) (*state, error) {
	st := &state{m: m}
	var opened []*segHandle
	fail := func(err error) (*state, error) {
		for _, h := range opened {
			h.seg.Close()
		}
		return nil, err
	}
	for _, name := range m.Segments {
		h := reuse[name]
		if h == nil {
			dir := filepath.Join(ix.dir, name)
			seg, err := OpenSegment(dir, ix.verify)
			if err != nil {
				return fail(fmt.Errorf("open %s: %w", name, err))
			}
			h = &segHandle{name: name, dir: dir, seg: seg}
			opened = append(opened, h)
		}
		var del *Bitset
		if f, ok := m.Deletes[name]; ok {
			b, err := readBitset(filepath.Join(ix.dir, f), h.seg.NumDocs())
			if err != nil {
				return fail(fmt.Errorf("deletes of %s: %w", name, err))
			}
			del = b
		}
		st.handles = append(st.handles, h)
		st.dels = append(st.dels, del)
	}
	segs := make([]*Segment, len(st.handles))
	for i, h := range st.handles {
		segs[i] = h.seg
	}
	multi, err := NewMultiReader(segs, st.dels)
	if err != nil {
		return fail(err)
	}
	st.multi = multi
	return st, nil
}

// refState and unrefHandles must be called with rmu held.
func (ix *Index) refState(st *state) {
	for _, h := range st.handles {
		h.refs++
	}
}

func (ix *Index) unrefHandles(hs []*segHandle) {
	for _, h := range hs {
		h.refs--
		if h.refs == 0 {
			h.seg.Close()
			if h.dead {
				os.RemoveAll(h.dir)
			}
		}
	}
}

// Close releases the index's own hold on its segments. Segments still pinned
// by unreleased snapshots stay open until those are released.
func (ix *Index) Close() error {
	ix.rmu.Lock()
	defer ix.rmu.Unlock()
	if ix.cur != nil {
		ix.unrefHandles(ix.cur.handles)
		ix.cur = nil
	}
	return nil
}

// Dir is the index directory.
func (ix *Index) Dir() string { return ix.dir }

// Snapshot pins the current segments and tombstones. Release it when done.
type Snapshot struct {
	ix       *Index
	st       *state
	released atomic.Bool
}

func (ix *Index) Snapshot() *Snapshot {
	ix.rmu.Lock()
	defer ix.rmu.Unlock()
	if ix.cur == nil {
		panic("index: Snapshot on a closed Index")
	}
	ix.refState(ix.cur)
	return &Snapshot{ix: ix, st: ix.cur}
}

// Release unpins the snapshot; it is safe to call more than once.
func (s *Snapshot) Release() {
	if s.released.Swap(true) {
		return
	}
	s.ix.rmu.Lock()
	s.ix.unrefHandles(s.st.handles)
	s.ix.rmu.Unlock()
}

// Reader is the snapshot as a searchable index. It is valid until Release.
func (s *Snapshot) Reader() *MultiReader { return s.st.multi }

// Generation is the manifest generation this snapshot was taken at.
func (s *Snapshot) Generation() uint64 { return s.st.m.Generation }

// NumSegments is the number of segments in the snapshot.
func (s *Snapshot) NumSegments() int { return len(s.st.handles) }

// Find returns the global DocID of the live document with this external ID.
func (s *Snapshot) Find(id string) (DocID, bool) {
	for i, h := range s.st.handles {
		if d, ok := h.lookup(id); ok && !s.st.dels[i].Has(d) {
			return DocID(s.st.multi.base[i] + d), true
		}
	}
	return 0, false
}

// CommitOps describes one atomic change.
type CommitOps struct {
	// Build, if set, creates a new segment in the directory it is given (which
	// must not exist yet), for example with Builder.Finish.
	Build func(segDir string) error
	// Delete lists external IDs to delete. Unknown IDs are counted, not errors.
	Delete []string
}

// CommitResult reports what a commit did.
type CommitResult struct {
	Generation uint64
	Segment    string // name of the new segment, "" if none
	Added      int
	Deleted    int
	Missing    int // Delete IDs that matched no live document
}

// Commit applies ops atomically: the new segment and the tombstones become
// visible together, in one manifest write, or not at all. Updating a document
// is Delete of its ID plus Build of a segment containing the new version.
func (ix *Index) Commit(ops CommitOps) (CommitResult, error) {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	ix.rmu.Lock()
	old := ix.cur
	ix.rmu.Unlock()
	if old == nil {
		return CommitResult{}, errors.New("index: closed")
	}
	next := old.m.Generation + 1
	res := CommitResult{Generation: next}

	// Tombstones: copy-on-write, so snapshots keep seeing the old sets.
	dels := append([]*Bitset(nil), old.dels...)
	cloned := make([]bool, len(dels))
	for _, id := range ops.Delete {
		found := false
		for i, h := range old.handles {
			d, ok := h.lookup(id)
			if !ok || dels[i].Has(d) {
				continue
			}
			if !cloned[i] {
				if dels[i] == nil {
					dels[i] = NewBitset(h.seg.NumDocs())
				} else {
					dels[i] = dels[i].Clone()
				}
				cloned[i] = true
			}
			dels[i].Set(d)
			found = true
			res.Deleted++
			break
		}
		if !found {
			res.Missing++
		}
	}

	// The new segment.
	var newName, tmp string
	if ops.Build != nil {
		newName = fmt.Sprintf("seg-%06d", next)
		tmp = filepath.Join(ix.dir, newName+".tmp")
		crashHook("before-segment")
		if err := ops.Build(tmp); err != nil {
			os.RemoveAll(tmp)
			return CommitResult{}, err
		}
		crashHook("segment-complete")
		seg, err := OpenSegment(tmp, false)
		if err != nil {
			os.RemoveAll(tmp)
			return CommitResult{}, fmt.Errorf("new segment: %w", err)
		}
		n := seg.NumDocs()
		var dup string
		for d := 0; d < n && dup == ""; d++ {
			id := seg.ExternalID(DocID(d))
			for i, h := range old.handles {
				if l, ok := h.lookup(id); ok && !dels[i].Has(l) {
					dup = id
					break
				}
			}
		}
		seg.Close()
		if dup != "" {
			os.RemoveAll(tmp)
			return CommitResult{}, fmt.Errorf("%w: %q", ErrDuplicateID, dup)
		}
		if n == 0 {
			os.RemoveAll(tmp)
			newName, tmp = "", ""
		}
		res.Added = n
	}

	// Plan the manifest.
	m := Manifest{Format: manifestFormat, Generation: next, Segments: append([]string(nil), old.m.Segments...), Deletes: map[string]string{}}
	var written []string // new tombstone files, removed if the commit fails
	fail := func(err error) (CommitResult, error) {
		for _, f := range written {
			os.Remove(filepath.Join(ix.dir, f))
		}
		if tmp != "" {
			os.RemoveAll(tmp)
		}
		if newName != "" {
			os.RemoveAll(filepath.Join(ix.dir, newName))
		}
		return CommitResult{}, err
	}
	for i, h := range old.handles {
		switch {
		case dels[i].Count() == 0:
		case cloned[i]:
			f := fmt.Sprintf("del-%06d-%s.bin", next, h.name)
			if err := writeBitset(filepath.Join(ix.dir, f), dels[i]); err != nil {
				return fail(err)
			}
			written = append(written, f)
			m.Deletes[h.name] = f
		default:
			m.Deletes[h.name] = old.m.Deletes[h.name]
		}
	}
	if len(m.Deletes) == 0 {
		m.Deletes = nil
	}
	if newName != "" {
		syncDir(tmp)
		if err := os.Rename(tmp, filepath.Join(ix.dir, newName)); err != nil {
			return fail(err)
		}
		syncDir(ix.dir)
		tmp = ""
		m.Segments = append(m.Segments, newName)
		crashHook("segment-renamed")
	}
	if res.Added == 0 && res.Deleted == 0 {
		// Nothing to do; do not bump the generation.
		res.Generation = old.m.Generation
		if _, err := fail(nil); err != nil {
			return CommitResult{}, err
		}
		return res, nil
	}
	if err := WriteManifest(ix.dir, m); err != nil {
		return fail(err)
	}
	tmp = ""
	res.Segment = newName

	// Switch readers over.
	reuse := map[string]*segHandle{}
	for _, h := range old.handles {
		reuse[h.name] = h
	}
	st, err := ix.loadState(m, reuse)
	if err != nil {
		// The manifest is already durable; the in-memory switch failing means
		// the files are unreadable. Surface it; reopening will report the same.
		return CommitResult{}, fmt.Errorf("commit %d written but not loadable: %w", next, err)
	}
	ix.swap(old, st)
	// Old tombstone files that were replaced are no longer referenced.
	for i, h := range old.handles {
		if cloned[i] {
			if f, ok := old.m.Deletes[h.name]; ok {
				os.Remove(filepath.Join(ix.dir, f))
			}
		}
	}
	return res, nil
}

// swap makes st current and retires handles old no longer uses.
func (ix *Index) swap(old, st *state) {
	ix.rmu.Lock()
	defer ix.rmu.Unlock()
	keep := map[*segHandle]bool{}
	for _, h := range st.handles {
		keep[h] = true
	}
	for _, h := range old.handles {
		if !keep[h] {
			h.dead = true
		}
	}
	ix.refState(st)
	ix.cur = st
	ix.unrefHandles(old.handles)
}

// Analyzer returns the analyzer options recorded in the snapshot's segments
// (all segments agree: merging refuses otherwise). Nil if there are no
// segments or the writer did not record them.
func (s *Snapshot) Analyzer() *analysis.Options {
	for _, h := range s.st.handles {
		if a := h.seg.Meta().Analyzer; a != nil {
			return a
		}
	}
	return nil
}
