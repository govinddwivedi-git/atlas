package codec

import (
	"fmt"
	"math"
)

// BlockSize is the number of postings per block (the last block of a list may
// hold fewer).
const BlockSize = 128

// AppendBlock appends one postings block: the doc-ID gaps of all postings,
// then their term frequencies, each as variable-byte integers.
//
// prevDoc is the doc ID before the block's first posting: -1 for the first
// block of a list, otherwise the last doc ID of the previous block. A gap is
// therefore always >= 1, which lets the decoder reject corrupt data. docs must
// be strictly increasing, tfs must be >= 1, and both must have the same
// length (at most BlockSize).
func AppendBlock(dst []byte, prevDoc int64, docs, tfs []uint32) ([]byte, error) {
	if len(docs) != len(tfs) {
		return dst, fmt.Errorf("%w: %d docs but %d tfs", ErrInvalid, len(docs), len(tfs))
	}
	if len(docs) > BlockSize {
		return dst, fmt.Errorf("%w: block of %d postings (max %d)", ErrInvalid, len(docs), BlockSize)
	}
	prev := prevDoc
	for i, d := range docs {
		if int64(d) <= prev {
			return dst, fmt.Errorf("%w: doc %d at index %d does not exceed %d", ErrInvalid, d, i, prev)
		}
		if tfs[i] == 0 {
			return dst, fmt.Errorf("%w: zero term frequency at index %d", ErrInvalid, i)
		}
		prev = int64(d)
	}
	prev = prevDoc
	for _, d := range docs {
		dst = AppendUvarint(dst, uint64(int64(d)-prev))
		prev = int64(d)
	}
	for _, tf := range tfs {
		dst = AppendUvarint(dst, uint64(tf))
	}
	return dst, nil
}

// DecodeBlock decodes a block of len(docs) postings from the start of b into
// docs and tfs (which must have equal length, at most BlockSize) and returns
// the number of bytes consumed. prevDoc is as in AppendBlock.
func DecodeBlock(b []byte, prevDoc int64, docs, tfs []uint32) (int, error) {
	n := len(docs)
	if n != len(tfs) || n > BlockSize {
		return 0, fmt.Errorf("%w: bad output sizes %d and %d", ErrInvalid, n, len(tfs))
	}
	pos := 0
	prev := prevDoc
	for i := 0; i < n; i++ {
		gap, used, err := Uvarint(b[pos:])
		if err != nil {
			return 0, err
		}
		pos += used
		if gap == 0 {
			return 0, fmt.Errorf("%w: zero doc gap", ErrInvalid)
		}
		if gap > math.MaxUint32 || prev+int64(gap) > math.MaxUint32 {
			return 0, ErrOverflow
		}
		prev += int64(gap)
		docs[i] = uint32(prev)
	}
	for i := 0; i < n; i++ {
		tf, used, err := Uvarint(b[pos:])
		if err != nil {
			return 0, err
		}
		pos += used
		if tf == 0 {
			return 0, fmt.Errorf("%w: zero term frequency", ErrInvalid)
		}
		if tf > math.MaxUint32 {
			return 0, ErrOverflow
		}
		tfs[i] = uint32(tf)
	}
	return pos, nil
}

// AppendPositions appends the positions of one posting: the first value as is,
// each following value as the difference from its predecessor. Positions must
// be non-decreasing.
func AppendPositions(dst []byte, positions []uint32) ([]byte, error) {
	var prev uint32
	for i, p := range positions {
		if i > 0 && p < prev {
			return dst, fmt.Errorf("%w: positions decrease at index %d", ErrInvalid, i)
		}
		dst = AppendUvarint(dst, uint64(p-prev))
		prev = p
	}
	return dst, nil
}

// DecodePositions decodes len(dst) positions from the start of b into dst and
// returns the number of bytes consumed.
func DecodePositions(b []byte, dst []uint32) (int, error) {
	pos := 0
	var prev uint64
	for i := range dst {
		delta, used, err := Uvarint(b[pos:])
		if err != nil {
			return 0, err
		}
		pos += used
		prev += delta
		if delta > math.MaxUint32 || prev > math.MaxUint32 {
			return 0, ErrOverflow
		}
		dst[i] = uint32(prev)
	}
	return pos, nil
}
