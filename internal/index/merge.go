package index

import (
	"errors"
	"fmt"
	"os"
	"reflect"
)

// MergeSegments writes dir (which must not exist) as one segment holding the
// live documents of srcs, in order: all of srcs[0] that dels[0] does not
// delete, then srcs[1], and so on. Documents are renumbered consecutively,
// deleted documents vanish, and so does every term that only they contained.
//
// The result is exactly the segment a fresh build of those live documents in
// that order would produce, byte for byte. Statistics, document lengths,
// postings, positions and block bounds are all recomputed by the same writer
// that builds a segment from scratch; the merge only supplies the postings. That
// equality is tested, and it is why a merge cannot change any search result
// (apart from the removal of the deleted documents and the statistics that
// follow from it).
//
// dels may be nil, or contain nil entries, for segments without tombstones.
func MergeSegments(dir string, srcs []*Segment, dels []*Bitset) error {
	if len(srcs) == 0 {
		return errors.New("index: merge needs at least one segment")
	}
	if dels == nil {
		dels = make([]*Bitset, len(srcs))
	}
	if len(dels) != len(srcs) {
		return fmt.Errorf("index: %d segments but %d tombstone sets", len(srcs), len(dels))
	}
	an := srcs[0].Meta().Analyzer
	for _, s := range srcs[1:] {
		if !reflect.DeepEqual(an, s.Meta().Analyzer) {
			return errors.New("index: cannot merge segments built with different analyzer options")
		}
	}

	// Renumber the live documents.
	remap := make([][]int64, len(srcs)) // old doc -> new doc, or -1
	var ids []string
	var lens [NumFields][]uint32
	for i, s := range srcs {
		n := s.NumDocs()
		if dels[i] != nil && dels[i].Len() != n {
			return fmt.Errorf("index: tombstones cover %d documents, segment %d has %d", dels[i].Len(), i, n)
		}
		remap[i] = make([]int64, n)
		for d := 0; d < n; d++ {
			if dels[i].Has(uint32(d)) {
				remap[i][d] = -1
				continue
			}
			remap[i][d] = int64(len(ids))
			ids = append(ids, s.ExternalID(DocID(d)))
			for f := uint8(0); f < NumFields; f++ {
				lens[f] = append(lens[f], s.DocLen(f, DocID(d)))
			}
		}
	}
	if len(ids) == 0 {
		return errors.New("index: nothing left to merge: every document is deleted")
	}

	w, err := newSegmentWriter(dir, ids, lens)
	if err != nil {
		return err
	}
	w.meta.Analyzer = an
	if err := mergeTerms(w, srcs, remap); err != nil {
		w.abort()
		os.RemoveAll(dir)
		return err
	}
	if err := w.finish(); err != nil {
		os.RemoveAll(dir)
		return err
	}
	return nil
}

// head is the next unconsumed dictionary entry of one source.
type head struct {
	it  *DictIter
	key TermKey
	ok  bool
}

func (h *head) advance() error {
	h.key, _, h.ok = h.it.Next()
	return h.it.Err()
}

func mergeTerms(w *segmentWriter, srcs []*Segment, remap [][]int64) error {
	heads := make([]head, len(srcs))
	for i, s := range srcs {
		heads[i].it = s.Terms()
		if err := heads[i].advance(); err != nil {
			return err
		}
	}
	var docs, tfs, pos []uint32
	for {
		// Smallest key among the heads.
		min := -1
		for i := range heads {
			if heads[i].ok && (min < 0 || heads[i].key.Less(heads[min].key)) {
				min = i
			}
		}
		if min < 0 {
			return nil
		}
		key := heads[min].key
		docs, tfs, pos = docs[:0], tfs[:0], pos[:0]
		for i := range heads { // in source order: new doc IDs then increase
			if !heads[i].ok || heads[i].key != key {
				continue
			}
			it := srcs[i].Postings(key)
			for d := it.DocID(); d != NoMoreDocs; d = it.Next() {
				nd := remap[i][d]
				if nd < 0 {
					continue
				}
				docs = append(docs, uint32(nd))
				tfs = append(tfs, it.Freq())
				pos = append(pos, it.Positions()...)
			}
			if err := srcs[i].Err(); err != nil {
				return err
			}
			if err := heads[i].advance(); err != nil {
				return err
			}
		}
		if len(docs) == 0 {
			continue // the term occurred only in deleted documents
		}
		if err := w.addTerm(key, docs, tfs, pos); err != nil {
			return err
		}
	}
}
