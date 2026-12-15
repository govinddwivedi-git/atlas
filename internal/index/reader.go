// Package index holds the inverted index: the in-memory reference
// implementation here, and (from Phase 2) the on-disk segments.
package index

import "math"

// DocID identifies a document inside one index or segment. IDs are dense and
// assigned in arrival order, so every postings list is sorted by DocID.
type DocID uint32

// NoMoreDocs is returned by an exhausted PostingsIterator.
const NoMoreDocs DocID = math.MaxUint32

// Fields. Every document has a title and a body, each with its own postings
// and length, so BM25 can weight them separately.
const (
	FieldTitle uint8 = 0
	FieldBody  uint8 = 1
	NumFields        = 2
)

// TermKey names one postings list: a term within a field.
type TermKey struct {
	Field uint8
	Term  string
}

// Less orders keys by (field, term). This is the fixed order in which query
// terms are scored and summed, which keeps floating-point results identical
// across search algorithms.
func (k TermKey) Less(o TermKey) bool {
	if k.Field != o.Field {
		return k.Field < o.Field
	}
	return k.Term < o.Term
}

// PostingsIterator walks one postings list in increasing DocID order.
//
// A new iterator is already positioned on the first posting (DocID() is valid
// immediately); for an empty list DocID() is NoMoreDocs.
type PostingsIterator interface {
	// DocID is the current document, or NoMoreDocs when exhausted.
	DocID() DocID
	// Freq is the term frequency in the current document.
	Freq() uint32
	// Next moves to the next posting and returns its DocID.
	Next() DocID
	// Advance moves to the first posting with DocID >= target and returns it.
	// It never moves backwards: if the current DocID is already >= target it
	// stays where it is.
	Advance(target DocID) DocID
	// Positions returns the token positions of the term in the current
	// document, in non-decreasing order; len(Positions()) == Freq(). The slice
	// may alias internal storage: it is valid only until the next call that
	// moves the iterator, and must not be modified.
	Positions() []uint32
}

// Reader is the read side of an index. Searching is written against this
// interface so the in-memory index and on-disk segments can be compared.
type Reader interface {
	NumDocs() int
	// TotalLen is the summed length of a field over all documents.
	TotalLen(field uint8) uint64
	// DocLen is the length of a field in a document (see analysis.Length).
	DocLen(field uint8, d DocID) uint32
	// DF is the number of documents containing the term in that field.
	DF(key TermKey) int
	// Postings returns an iterator for the term; never nil (empty if absent).
	Postings(key TermKey) PostingsIterator
	// ExternalID is the document's external identifier (URL, BEIR id, ...).
	ExternalID(d DocID) string
}

// emptyIter is the iterator of a term that has no postings.
type emptyIter struct{}

func (emptyIter) DocID() DocID        { return NoMoreDocs }
func (emptyIter) Freq() uint32        { return 0 }
func (emptyIter) Next() DocID         { return NoMoreDocs }
func (emptyIter) Advance(DocID) DocID { return NoMoreDocs }
func (emptyIter) Positions() []uint32 { return nil }

// BlockMaxIterator is a PostingsIterator that can bound the score of a
// document without decoding anything. WAND uses the whole-list bounds;
// Block-Max WAND uses the bounds of one block at a time.
//
// The bounds are the largest term frequency and the shortest document length
// (in the term's field) among the postings concerned. BM25 grows with the
// frequency and shrinks with the length, so the pair bounds the score of every
// posting in the block, whatever the collection statistics are at query time.
type BlockMaxIterator interface {
	PostingsIterator
	// ListBounds are the bounds over the whole list.
	ListBounds() (maxTF, minLen uint32)
	// ShallowAdvance describes the block that holds the first posting with
	// DocID >= target: the last DocID in that block and its bounds. It returns
	// lastDoc == NoMoreDocs if there is no such posting. It does not move the
	// iterator and decodes nothing. A target below the current DocID is treated
	// as the current DocID: the iterator never looks behind itself.
	ShallowAdvance(target DocID) (lastDoc DocID, maxTF, minLen uint32)
}

// BlocksDecoded is optionally implemented by iterators that decode blocks, so
// searches can report how much of a list they actually read.
type BlocksDecoded interface{ BlocksDecoded() int }
