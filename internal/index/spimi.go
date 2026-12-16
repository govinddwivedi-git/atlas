package index

import (
	"container/heap"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

// Builder indexes documents with SPIMI (single-pass in-memory indexing): it
// collects postings in memory until a budget is reached, spills them to a
// sorted run file, and at the end merges all runs into one segment with a
// k-way heap merge. Memory use is bounded by the budget rather than by the
// size of the collection.
//
// What is bounded: the postings being collected. What is not: the per-document
// arrays (external ID and field lengths, about 8 bytes plus the ID per
// document), which stay in memory for the whole build, and during the merge the
// largest single term's postings list.
//
// Documents are never split across runs, so runs cover disjoint, increasing
// doc-ID ranges; merging one term across runs is therefore concatenation in run
// order, and the heap only has to order the terms.
type Builder struct {
	budget   int64
	runsDir  string
	analyzer *analysis.Options

	mem      map[TermKey]*runPostings
	memBytes int64
	runs     []string

	ids     []string
	byExtID map[string]struct{}
	lens    [NumFields][]uint32

	peakBytes, maxDocBytes int64
	finished               bool
}

// BuilderOptions configure a Builder.
type BuilderOptions struct {
	// MemBudget is the estimated number of bytes of postings to hold before
	// spilling a run. Zero or negative means never spill early (one run).
	MemBudget int64
	// TempDir is where run files go; empty means the system temp directory.
	TempDir string
	// Analyzer, if set, is recorded in the segment so readers can build the
	// matching query analyzer.
	Analyzer *analysis.Options
}

// BuildStats describe a finished build.
type BuildStats struct {
	Docs        int
	Runs        int   // run files written (merge fan-in)
	PeakBytes   int64 // largest estimate reached just before a flush
	MaxDocBytes int64 // largest estimate added by a single document
	Meta        SegmentMeta
}

// Estimated memory cost of postings. These are estimates of the dominant
// terms, not exact heap accounting: Go's allocator and slice growth add
// overhead that is deliberately not modelled.
const (
	bytesPerPosting  = 8 // doc ID and tf
	bytesPerPosition = 4
	bytesPerNewTerm  = 128 // map entry, struct and three slice headers
)

// NewBuilder creates a builder. Call Finish or Abort when done.
func NewBuilder(opts BuilderOptions) (*Builder, error) {
	if opts.TempDir != "" {
		if err := os.MkdirAll(opts.TempDir, 0o755); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(opts.TempDir, "atlas-spimi-*")
	if err != nil {
		return nil, err
	}
	return &Builder{
		budget:   opts.MemBudget,
		runsDir:  dir,
		analyzer: opts.Analyzer,
		mem:      map[TermKey]*runPostings{},
		byExtID:  map[string]struct{}{},
	}, nil
}

// Add indexes one document. If the memory estimate then reaches the budget, the
// postings collected so far are written as a run.
func (b *Builder) Add(doc Document) error {
	if b.finished {
		return errors.New("index: builder already finished")
	}
	if _, dup := b.byExtID[doc.ExtID]; dup {
		return fmt.Errorf("duplicate external id %q", doc.ExtID)
	}
	b.byExtID[doc.ExtID] = struct{}{}
	id := uint32(len(b.ids))
	b.ids = append(b.ids, doc.ExtID)

	before := b.memBytes
	for field, toks := range [NumFields][]analysis.Token{FieldTitle: doc.Title, FieldBody: doc.Body} {
		f := uint8(field)
		n := uint32(analysis.Length(toks))
		b.lens[f] = append(b.lens[f], n)
		for term, ps := range groupPositions(toks) {
			key := TermKey{f, term}
			p := b.mem[key]
			if p == nil {
				p = &runPostings{}
				b.mem[key] = p
				b.memBytes += bytesPerNewTerm + int64(len(term))
			}
			p.docs = append(p.docs, id)
			p.tfs = append(p.tfs, uint32(len(ps)))
			p.pos = append(p.pos, ps...)
			b.memBytes += bytesPerPosting + bytesPerPosition*int64(len(ps))
		}
	}
	b.maxDocBytes = max(b.maxDocBytes, b.memBytes-before)
	if b.budget > 0 && b.memBytes >= b.budget {
		return b.flush()
	}
	return nil
}

// flush writes the in-memory postings as a run and clears them.
func (b *Builder) flush() error {
	if len(b.mem) == 0 {
		return nil
	}
	b.peakBytes = max(b.peakBytes, b.memBytes)
	path := filepath.Join(b.runsDir, fmt.Sprintf("run-%06d", len(b.runs)))
	if err := writeRun(path, b.mem); err != nil {
		return err
	}
	b.runs = append(b.runs, path)
	b.mem = map[TermKey]*runPostings{}
	b.memBytes = 0
	return nil
}

// Abort discards the build and removes its temporary files.
func (b *Builder) Abort() {
	b.finished = true
	os.RemoveAll(b.runsDir)
}

// Finish merges the runs into a segment in dir (which must not exist) and
// removes the temporary files. If anything fails, dir is removed too.
func (b *Builder) Finish(dir string) (BuildStats, error) {
	if b.finished {
		return BuildStats{}, errors.New("index: builder already finished")
	}
	defer b.Abort()

	if err := b.flush(); err != nil {
		return BuildStats{}, err
	}
	w, err := newSegmentWriter(dir, b.ids, b.lens)
	if err != nil {
		return BuildStats{}, err
	}
	w.meta.Analyzer = b.analyzer
	if err := b.merge(w); err != nil {
		w.abort()
		os.RemoveAll(dir)
		return BuildStats{}, err
	}
	if err := w.finish(); err != nil {
		os.RemoveAll(dir)
		return BuildStats{}, err
	}
	return BuildStats{
		Docs: len(b.ids), Runs: len(b.runs), PeakBytes: b.peakBytes, MaxDocBytes: b.maxDocBytes, Meta: w.meta,
	}, nil
}

// merge feeds every term, in key order, to the segment writer. Runs are read
// through a min-heap on (key, run number); all runs that contain the same term
// surface together, in run order, and their postings are concatenated.
func (b *Builder) merge(w *segmentWriter) error {
	var readers runHeap
	var opened []*runReader // every opened run, closed on return (readers shrinks as runs end)
	defer func() {
		for _, r := range opened {
			r.close()
		}
	}()
	// Each run needs a read buffer. A fixed 64 KiB each costs 64 MiB for 1000
	// runs, which defeats a small memory budget, so the buffers share it
	// (but never shrink below one disk page's worth, or reads get tiny).
	bufSize := int(min(max(b.budget/int64(max(len(b.runs), 1)), 4<<10), 64<<10))
	for i, path := range b.runs {
		r, err := openRun(path, i, bufSize)
		if err != nil {
			return err
		}
		opened = append(opened, r)
		ok, err := r.advance()
		if err != nil {
			return err
		}
		if ok {
			readers = append(readers, r)
		}
	}
	heap.Init(&readers)

	var acc postingsAcc
	for readers.Len() > 0 {
		key := append([]byte(nil), readers[0].key...)
		acc.reset()
		for readers.Len() > 0 && string(readers[0].key) == string(key) {
			r := readers[0]
			if err := r.readPostings(&acc); err != nil {
				return err
			}
			ok, err := r.advance()
			if err != nil {
				return err
			}
			if ok {
				heap.Fix(&readers, 0)
			} else {
				heap.Pop(&readers)
			}
		}
		if err := w.addTerm(keyFromBytes(key), acc.docs, acc.tfs, acc.pos); err != nil {
			return err
		}
	}
	return nil
}
