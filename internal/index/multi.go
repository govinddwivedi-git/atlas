package index

import (
	"errors"
	"sort"
)

// MultiReader presents several segments, each with an optional tombstone set,
// as one Reader. Segment i's documents get global DocIDs base[i] + local, so
// the DocID order is the segment order and postings stay sorted.
//
// Statistics (NumDocs, TotalLen, DF) deliberately include deleted documents
// until the segments are merged, as Lucene does: they cost nothing to keep
// and removing them would need a pass over the postings. Scores therefore
// drift very slightly from a fresh build of the live documents until a merge
// rewrites the segments; after a merge they are identical.
type MultiReader struct {
	segs     []*Segment
	dels     []*Bitset
	base     []uint32 // len(segs)+1; base[len] is the total document count
	totalLen [NumFields]uint64
}

var _ Reader = (*MultiReader)(nil)

// NewMultiReader wraps segs. dels[i] may be nil (nothing deleted); dels may be
// nil altogether. The segments are not closed by the reader.
func NewMultiReader(segs []*Segment, dels []*Bitset) (*MultiReader, error) {
	if dels != nil && len(dels) != len(segs) {
		return nil, errors.New("index: tombstone count does not match segment count")
	}
	m := &MultiReader{segs: segs, dels: make([]*Bitset, len(segs)), base: make([]uint32, len(segs)+1)}
	var total uint64
	for i, s := range segs {
		if dels != nil {
			m.dels[i] = dels[i]
			if dels[i] != nil && dels[i].Len() != s.NumDocs() {
				return nil, errors.New("index: tombstones do not match segment size")
			}
		}
		total += uint64(s.NumDocs())
		if total >= uint64(NoMoreDocs) {
			return nil, errors.New("index: too many documents")
		}
		m.base[i+1] = uint32(total)
		for f := range m.totalLen {
			m.totalLen[f] += s.TotalLen(uint8(f))
		}
	}
	return m, nil
}

func (m *MultiReader) NumDocs() int                { return int(m.base[len(m.segs)]) }
func (m *MultiReader) TotalLen(field uint8) uint64 { return m.totalLen[field] }

// NumLive is the number of documents not deleted.
func (m *MultiReader) NumLive() int {
	n := m.NumDocs()
	for _, d := range m.dels {
		n -= d.Count()
	}
	return n
}

// Deleted reports whether a global DocID is tombstoned.
func (m *MultiReader) Deleted(d DocID) bool {
	i, local := m.locate(d)
	return i >= 0 && m.dels[i].Has(local)
}

// locate maps a global DocID to (segment, local DocID); -1 if out of range.
func (m *MultiReader) locate(d DocID) (int, uint32) {
	if uint32(d) >= m.base[len(m.segs)] {
		return -1, 0
	}
	i := sort.Search(len(m.segs), func(i int) bool { return m.base[i+1] > uint32(d) })
	return i, uint32(d) - m.base[i]
}

func (m *MultiReader) DocLen(field uint8, d DocID) uint32 {
	i, l := m.locate(d)
	if i < 0 {
		return 0
	}
	return m.segs[i].DocLen(field, DocID(l))
}

func (m *MultiReader) ExternalID(d DocID) string {
	i, l := m.locate(d)
	if i < 0 {
		return ""
	}
	return m.segs[i].ExternalID(DocID(l))
}

func (m *MultiReader) DF(key TermKey) int {
	n := 0
	for _, s := range m.segs {
		n += s.DF(key)
	}
	return n
}

// Err returns the first I/O or corruption error any segment has hit.
func (m *MultiReader) Err() error {
	for _, s := range m.segs {
		if err := s.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (m *MultiReader) Postings(key TermKey) PostingsIterator {
	var parts []multiPart
	for i, s := range m.segs {
		if s.DF(key) == 0 {
			continue
		}
		it, ok := s.Postings(key).(BlockMaxIterator)
		if !ok {
			continue // empty or failed list
		}
		parts = append(parts, multiPart{it: it, base: m.base[i], end: m.base[i+1], del: m.dels[i]})
	}
	if len(parts) == 0 {
		return emptyIter{}
	}
	mi := &multiIter{parts: parts}
	mi.settle()
	return mi
}

type multiPart struct {
	it        BlockMaxIterator
	base, end uint32 // global DocID range [base, end)
	del       *Bitset
}

// multiIter chains the per-segment iterators, skipping tombstoned documents.
type multiIter struct {
	parts []multiPart
	cur   int
	doc   DocID
}

var (
	_ BlockMaxIterator = (*multiIter)(nil)
	_ BlocksDecoded    = (*multiIter)(nil)
)

// enter positions part i on its first live posting; false if it has none.
func (m *multiIter) enter(i int) bool {
	p := &m.parts[i]
	for d := p.it.DocID(); d != NoMoreDocs; d = p.it.Next() {
		if !p.del.Has(uint32(d)) {
			m.doc = d + DocID(p.base)
			return true
		}
	}
	return false
}

// settle moves to the first live posting at or after the current part.
func (m *multiIter) settle() {
	for ; m.cur < len(m.parts); m.cur++ {
		if m.enter(m.cur) {
			return
		}
	}
	m.doc = NoMoreDocs
}

func (m *multiIter) DocID() DocID { return m.doc }

func (m *multiIter) Freq() uint32 {
	if m.doc == NoMoreDocs {
		return 0
	}
	return m.parts[m.cur].it.Freq()
}

func (m *multiIter) Positions() []uint32 {
	if m.doc == NoMoreDocs {
		return nil
	}
	return m.parts[m.cur].it.Positions()
}

func (m *multiIter) Next() DocID {
	if m.doc == NoMoreDocs {
		return NoMoreDocs
	}
	m.parts[m.cur].it.Next()
	m.settle()
	return m.doc
}

func (m *multiIter) Advance(target DocID) DocID {
	if m.doc == NoMoreDocs || m.doc >= target {
		return m.doc
	}
	for ; m.cur < len(m.parts); m.cur++ {
		p := &m.parts[m.cur]
		if uint32(target) >= p.end {
			continue
		}
		if uint32(target) > p.base {
			p.it.Advance(DocID(uint32(target) - p.base))
		}
		if m.enter(m.cur) {
			return m.doc
		}
	}
	m.doc = NoMoreDocs
	return m.doc
}

// ListBounds are the loosest bounds over all segments; tombstoned postings
// are included, which only makes the bound looser, never wrong.
func (m *multiIter) ListBounds() (uint32, uint32) {
	var maxTF uint32
	minLen := ^uint32(0)
	for i := range m.parts {
		tf, ln := m.parts[i].it.ListBounds()
		if tf > maxTF {
			maxTF = tf
		}
		if ln < minLen {
			minLen = ln
		}
	}
	return maxTF, minLen
}

func (m *multiIter) ShallowAdvance(target DocID) (DocID, uint32, uint32) {
	if m.doc == NoMoreDocs {
		return NoMoreDocs, 0, 0
	}
	if target < m.doc {
		target = m.doc
	}
	for i := m.cur; i < len(m.parts); i++ {
		p := &m.parts[i]
		if uint32(target) >= p.end {
			continue
		}
		local := DocID(0)
		if uint32(target) > p.base {
			local = DocID(uint32(target) - p.base)
		}
		if last, tf, ln := p.it.ShallowAdvance(local); last != NoMoreDocs {
			return last + DocID(p.base), tf, ln
		}
	}
	return NoMoreDocs, 0, 0
}

func (m *multiIter) BlocksDecoded() int {
	n := 0
	for i := range m.parts {
		if b, ok := m.parts[i].it.(BlocksDecoded); ok {
			n += b.BlocksDecoded()
		}
	}
	return n
}

// Parts returns the segments and tombstone sets (nil where nothing is
// deleted), e.g. to feed MergeSegments. The slices are copies.
func (m *MultiReader) Parts() ([]*Segment, []*Bitset) {
	return append([]*Segment(nil), m.segs...), append([]*Bitset(nil), m.dels...)
}
