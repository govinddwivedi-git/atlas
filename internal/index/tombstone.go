package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// Bitset records which documents of a segment are deleted. Segments are
// immutable, so a delete is a tombstone: the document stays in the files and is
// hidden from searches until a merge rewrites the segment without it.
//
// File (framed, KindDeletes): numDocs u32 | ceil(numDocs/64) little-endian u64 words.
type Bitset struct {
	n     int
	words []uint64
	count int
}

// NewBitset returns an empty set for n documents.
func NewBitset(n int) *Bitset { return &Bitset{n: n, words: make([]uint64, (n+63)/64)} }

// Len is the number of documents the set covers.
func (b *Bitset) Len() int {
	if b == nil {
		return 0
	}
	return b.n
}

// Count is the number of deleted documents.
func (b *Bitset) Count() int {
	if b == nil {
		return 0
	}
	return b.count
}

// Has reports whether document d is deleted. A nil set has none.
func (b *Bitset) Has(d uint32) bool {
	if b == nil || int(d) >= b.n {
		return false
	}
	return b.words[d>>6]>>(d&63)&1 == 1
}

// Set marks d deleted and reports whether it was newly deleted.
func (b *Bitset) Set(d uint32) bool {
	if int(d) >= b.n || b.Has(d) {
		return false
	}
	b.words[d>>6] |= 1 << (d & 63)
	b.count++
	return true
}

// Clone copies the set.
func (b *Bitset) Clone() *Bitset {
	c := &Bitset{n: b.n, words: append([]uint64(nil), b.words...), count: b.count}
	return c
}

func (b *Bitset) encode() []byte {
	out := binary.LittleEndian.AppendUint32(nil, uint32(b.n))
	for _, w := range b.words {
		out = binary.LittleEndian.AppendUint64(out, w)
	}
	return out
}

// ErrCorruptDeletes is returned for an unusable tombstone file.
var ErrCorruptDeletes = errors.New("index: corrupt tombstone file")

func decodeBitset(p []byte, wantDocs int) (*Bitset, error) {
	if len(p) < 4 {
		return nil, fmt.Errorf("%w: %d bytes", ErrCorruptDeletes, len(p))
	}
	n := int(binary.LittleEndian.Uint32(p))
	if n != wantDocs || len(p) != 4+8*((n+63)/64) {
		return nil, fmt.Errorf("%w: covers %d documents in %d bytes, segment has %d", ErrCorruptDeletes, n, len(p), wantDocs)
	}
	b := NewBitset(n)
	for i := range b.words {
		b.words[i] = binary.LittleEndian.Uint64(p[4+8*i:])
		b.count += bits.OnesCount64(b.words[i])
	}
	// Bits beyond numDocs must be zero.
	if n%64 != 0 && b.words[len(b.words)-1]>>(n%64) != 0 {
		return nil, fmt.Errorf("%w: bits set beyond the last document", ErrCorruptDeletes)
	}
	return b, nil
}

// writeBitset writes b as a framed file at path (fsynced). The caller makes it
// visible by naming it in a manifest.
func writeBitset(path string, b *Bitset) error {
	return writeFramed(path, codec.KindDeletes, b.encode())
}

func readBitset(path string, wantDocs int) (*Bitset, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, err := codec.Open(data, codec.KindDeletes, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return decodeBitset(p, wantDocs)
}
