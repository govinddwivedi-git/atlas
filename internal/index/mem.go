package index

import (
	"fmt"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

// Document is analyzed text ready to be indexed.
type Document struct {
	ExtID string
	Title []analysis.Token
	Body  []analysis.Token
}

// Mem is an in-memory inverted index. It is built by Add and is read-only
// afterwards; it is not safe to call Add concurrently with reads.
type Mem struct {
	extIDs   []string
	byExtID  map[string]DocID
	lens     [NumFields][]uint32
	totalLen [NumFields]uint64
	postings map[TermKey]*postingsList
}

// postingsList stores one term's postings in three parallel pieces: the doc
// IDs, the term frequencies, and one flat slice of positions in which posting
// i owns pos[posStart[i] : posStart[i]+tfs[i]].
type postingsList struct {
	docs     []DocID
	tfs      []uint32
	posStart []uint32
	pos      []uint32
}

// NewMem returns an empty index.
func NewMem() *Mem {
	return &Mem{
		byExtID:  map[string]DocID{},
		postings: map[TermKey]*postingsList{},
	}
}

var _ Reader = (*Mem)(nil)

// Add indexes one document and returns its DocID. External IDs must be
// unique: they are the tie-break for equal scores, so duplicates would make
// ranking ambiguous.
func (m *Mem) Add(doc Document) (DocID, error) {
	if _, dup := m.byExtID[doc.ExtID]; dup {
		return 0, fmt.Errorf("duplicate external id %q", doc.ExtID)
	}
	id := DocID(len(m.extIDs))
	m.extIDs = append(m.extIDs, doc.ExtID)
	m.byExtID[doc.ExtID] = id

	for field, toks := range [NumFields][]analysis.Token{FieldTitle: doc.Title, FieldBody: doc.Body} {
		f := uint8(field)
		n := uint32(analysis.Length(toks))
		m.lens[f] = append(m.lens[f], n)
		m.totalLen[f] += uint64(n)

		for term, ps := range groupPositions(toks) {
			key := TermKey{f, term}
			pl := m.postings[key]
			if pl == nil {
				pl = &postingsList{}
				m.postings[key] = pl
			}
			pl.docs = append(pl.docs, id) // ids only grow, so the list stays sorted
			pl.tfs = append(pl.tfs, uint32(len(ps)))
			pl.posStart = append(pl.posStart, uint32(len(pl.pos)))
			pl.pos = append(pl.pos, ps...)
		}
	}
	return id, nil
}

// groupPositions collects each term's positions from tokens that arrive
// ordered by position, so every term's list is non-decreasing too. Its length
// is the term's frequency in the document.
func groupPositions(toks []analysis.Token) map[string][]uint32 {
	positions := make(map[string][]uint32)
	for _, t := range toks {
		positions[t.Term] = append(positions[t.Term], t.Pos)
	}
	return positions
}

// NumDocs implements Reader.
func (m *Mem) NumDocs() int { return len(m.extIDs) }

// TotalLen implements Reader.
func (m *Mem) TotalLen(field uint8) uint64 { return m.totalLen[field] }

// DocLen implements Reader.
func (m *Mem) DocLen(field uint8, d DocID) uint32 { return m.lens[field][d] }

// ExternalID implements Reader.
func (m *Mem) ExternalID(d DocID) string { return m.extIDs[d] }

// DF implements Reader.
func (m *Mem) DF(key TermKey) int {
	if pl := m.postings[key]; pl != nil {
		return len(pl.docs)
	}
	return 0
}

// Postings implements Reader.
func (m *Mem) Postings(key TermKey) PostingsIterator {
	pl := m.postings[key]
	if pl == nil {
		pl = &postingsList{}
	}
	return &memIter{pl: pl, lens: m.lens[key.Field]}
}

// Terms returns every key in (field, term) order. Used by tests and, later,
// by the segment writer.
func (m *Mem) Terms() []TermKey {
	keys := make([]TermKey, 0, len(m.postings))
	for k := range m.postings {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })
	return keys
}

type memIter struct {
	pl   *postingsList
	lens []uint32 // the term's field: DocLen per document
	i    int

	blocks []memBlock // built on first use by the block-max methods
}

// memBlock holds the bounds of one 128-posting block, the same geometry the
// on-disk format uses, so both implementations bound identical sets.
type memBlock struct {
	lastDoc       DocID
	maxTF, minLen uint32
}

var _ BlockMaxIterator = (*memIter)(nil)

func (it *memIter) buildBlocks() {
	if it.blocks != nil || len(it.pl.docs) == 0 {
		return
	}
	const bs = 128
	for lo := 0; lo < len(it.pl.docs); lo += bs {
		hi := min(lo+bs, len(it.pl.docs))
		b := memBlock{lastDoc: it.pl.docs[hi-1], minLen: ^uint32(0)}
		for i := lo; i < hi; i++ {
			b.maxTF = max(b.maxTF, it.pl.tfs[i])
			b.minLen = min(b.minLen, it.lens[it.pl.docs[i]])
		}
		it.blocks = append(it.blocks, b)
	}
}

// ListBounds implements BlockMaxIterator.
func (it *memIter) ListBounds() (uint32, uint32) {
	it.buildBlocks()
	var maxTF uint32
	minLen := ^uint32(0)
	for _, b := range it.blocks {
		maxTF, minLen = max(maxTF, b.maxTF), min(minLen, b.minLen)
	}
	return maxTF, minLen
}

// ShallowAdvance implements BlockMaxIterator.
func (it *memIter) ShallowAdvance(target DocID) (DocID, uint32, uint32) {
	it.buildBlocks()
	// Like the on-disk iterator, never look behind the current posting.
	target = max(target, it.DocID())
	j := sort.Search(len(it.blocks), func(k int) bool { return it.blocks[k].lastDoc >= target })
	if j >= len(it.blocks) {
		return NoMoreDocs, 0, 0
	}
	return it.blocks[j].lastDoc, it.blocks[j].maxTF, it.blocks[j].minLen
}

func (it *memIter) DocID() DocID {
	if it.i >= len(it.pl.docs) {
		return NoMoreDocs
	}
	return it.pl.docs[it.i]
}

func (it *memIter) Freq() uint32 { return it.pl.tfs[it.i] }

func (it *memIter) Positions() []uint32 {
	start := it.pl.posStart[it.i]
	return it.pl.pos[start : start+it.pl.tfs[it.i]]
}

func (it *memIter) Next() DocID {
	if it.i < len(it.pl.docs) {
		it.i++
	}
	return it.DocID()
}

func (it *memIter) Advance(target DocID) DocID {
	if it.i >= len(it.pl.docs) || it.pl.docs[it.i] >= target {
		return it.DocID()
	}
	// First index in docs[i+1:] holding a doc >= target (binary search).
	rest := it.pl.docs[it.i+1:]
	it.i += 1 + sort.Search(len(rest), func(j int) bool { return rest[j] >= target })
	return it.DocID()
}
