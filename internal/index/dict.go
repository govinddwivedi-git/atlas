package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// The term dictionary maps a TermKey to where its postings live.
//
// Keys are the field byte followed by the term bytes; sorting those byte
// strings gives exactly the (field, term) order of TermKey.Less. Keys are
// front-coded in blocks of dictBlockTerms: each entry stores how many leading
// bytes it shares with the previous key and only the remaining suffix. The
// first entry of every block has shared = 0, so a block can be decoded without
// reading earlier ones, and its first key is a plain byte slice.
//
// Payload layout (the codec envelope wraps it):
//
//	block 0 | block 1 | ... | block offsets (u32 each) | trailer
//	entry   = shared uvarint | suffixLen uvarint | suffix | df | totalTF | postingsOff | positionsOff (uvarints)
//	          then, only if df <= codec.BlockSize (the term has a single block): maxTF | minDocLen (uvarints)
//	trailer = numTerms u32 | numBlocks u32 | blockOffsetsStart u32
//
// Lookup binary-searches the blocks by their first key, then scans at most
// dictBlockTerms entries.

const (
	dictBlockTerms = 16
	dictTrailerLen = 12
)

// TermInfo locates a term's postings.
type TermInfo struct {
	DF           uint32 // documents containing the term
	TotalTF      uint64 // total occurrences
	PostingsOff  uint64 // offset of the term's skip table in postings.bin (payload-relative)
	PositionsOff uint64 // offset of the term's positions in positions.bin

	// MaxTF and MinLen bound the term's only block: the largest term frequency
	// and the shortest document length (in the term's field) among its
	// documents. They are stored here, and the term has no skip table, exactly
	// when DF <= codec.BlockSize. For longer lists the same values are
	// per block in the skip table and these fields are zero.
	MaxTF  uint32
	MinLen uint32
}

// SingleBlock reports whether a list of df postings fits in one block.
func SingleBlock(df uint32) bool { return df <= codec.BlockSize }

// ErrCorruptDict is returned for a dictionary whose bytes are inconsistent.
var ErrCorruptDict = errors.New("index: corrupt term dictionary")

func appendKey(dst []byte, k TermKey) []byte {
	dst = append(dst, k.Field)
	return append(dst, k.Term...)
}

func keyFromBytes(b []byte) TermKey {
	if len(b) == 0 {
		return TermKey{}
	}
	return TermKey{Field: b[0], Term: string(b[1:])}
}

// ---- writer ----------------------------------------------------------------

// dictBuilder encodes sorted keys into a dictionary payload.
type dictBuilder struct {
	buf       []byte
	prev      []byte
	n         int
	blockOffs []uint32
}

// add appends a key; keys must arrive in strictly increasing order.
func (b *dictBuilder) add(key TermKey, info TermInfo) error {
	k := appendKey(nil, key)
	if b.n > 0 && bytes.Compare(k, b.prev) <= 0 {
		return fmt.Errorf("index: dictionary keys must be strictly increasing: %v after %q", key, b.prev)
	}
	shared := 0
	if b.n%dictBlockTerms == 0 {
		if uint64(len(b.buf)) > math.MaxUint32 {
			return codec.ErrTooLarge
		}
		b.blockOffs = append(b.blockOffs, uint32(len(b.buf)))
	} else {
		for shared < len(b.prev) && shared < len(k) && b.prev[shared] == k[shared] {
			shared++
		}
	}
	b.buf = codec.AppendUvarint(b.buf, uint64(shared))
	b.buf = codec.AppendUvarint(b.buf, uint64(len(k)-shared))
	b.buf = append(b.buf, k[shared:]...)
	b.buf = codec.AppendUvarint(b.buf, uint64(info.DF))
	b.buf = codec.AppendUvarint(b.buf, info.TotalTF)
	b.buf = codec.AppendUvarint(b.buf, info.PostingsOff)
	b.buf = codec.AppendUvarint(b.buf, info.PositionsOff)
	if SingleBlock(info.DF) {
		b.buf = codec.AppendUvarint(b.buf, uint64(info.MaxTF))
		b.buf = codec.AppendUvarint(b.buf, uint64(info.MinLen))
	} else if info.MaxTF != 0 || info.MinLen != 0 {
		return fmt.Errorf("index: term %v: block bounds belong in the skip table when df=%d", key, info.DF)
	}
	b.prev = k
	b.n++
	return nil
}

// finish returns the complete payload.
func (b *dictBuilder) finish() ([]byte, error) {
	if uint64(len(b.buf)) > math.MaxUint32-uint64(4*len(b.blockOffs))-dictTrailerLen {
		return nil, codec.ErrTooLarge
	}
	out := append([]byte(nil), b.buf...)
	offsStart := uint32(len(out))
	for _, o := range b.blockOffs {
		out = binary.LittleEndian.AppendUint32(out, o)
	}
	out = binary.LittleEndian.AppendUint32(out, uint32(b.n))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(b.blockOffs)))
	out = binary.LittleEndian.AppendUint32(out, offsStart)
	return out, nil
}

// ---- reader ----------------------------------------------------------------

// Dict reads a dictionary payload. It does not copy the payload, so the bytes
// (typically a memory mapping) must outlive it.
type Dict struct {
	data      []byte // block region only
	offs      []byte // numBlocks little-endian u32
	numTerms  int
	numBlocks int
}

// OpenDict validates the structure of a dictionary payload and returns a
// reader. It checks the trailer and that block offsets are increasing and in
// range; entries themselves are validated as they are decoded.
func OpenDict(payload []byte) (*Dict, error) {
	if len(payload) < dictTrailerLen {
		return nil, fmt.Errorf("%w: %d bytes", ErrCorruptDict, len(payload))
	}
	tr := payload[len(payload)-dictTrailerLen:]
	numTerms := int(binary.LittleEndian.Uint32(tr[0:]))
	numBlocks := int(binary.LittleEndian.Uint32(tr[4:]))
	offsStart := int(binary.LittleEndian.Uint32(tr[8:]))

	if numBlocks != (numTerms+dictBlockTerms-1)/dictBlockTerms {
		return nil, fmt.Errorf("%w: %d blocks for %d terms", ErrCorruptDict, numBlocks, numTerms)
	}
	if offsStart < 0 || offsStart+4*numBlocks+dictTrailerLen != len(payload) {
		return nil, fmt.Errorf("%w: block offset table does not fit", ErrCorruptDict)
	}
	d := &Dict{
		data:      payload[:offsStart],
		offs:      payload[offsStart : offsStart+4*numBlocks],
		numTerms:  numTerms,
		numBlocks: numBlocks,
	}
	prev := -1
	for i := 0; i < numBlocks; i++ {
		o := d.blockOff(i)
		if o <= prev || o >= len(d.data) || (i == 0 && o != 0) {
			return nil, fmt.Errorf("%w: bad block offset %d at block %d", ErrCorruptDict, o, i)
		}
		prev = o
	}
	return d, nil
}

// NumTerms is the number of keys in the dictionary.
func (d *Dict) NumTerms() int { return d.numTerms }

func (d *Dict) blockOff(i int) int { return int(binary.LittleEndian.Uint32(d.offs[4*i:])) }

// blockEnd is the offset one past block i.
func (d *Dict) blockEnd(i int) int {
	if i+1 < d.numBlocks {
		return d.blockOff(i + 1)
	}
	return len(d.data)
}

// blockCount is the number of entries in block i.
func (d *Dict) blockCount(i int) int {
	if i+1 < d.numBlocks {
		return dictBlockTerms
	}
	return d.numTerms - dictBlockTerms*(d.numBlocks-1)
}

// entryDecoder walks the entries of one block.
type entryDecoder struct {
	data []byte
	pos  int
	key  []byte // current full key (reused)
}

// next decodes the next entry into e.key and returns its info.
func (e *entryDecoder) next() (TermInfo, error) {
	var info TermInfo
	vals := [2]uint64{}
	for i := range vals {
		v, n, err := codec.Uvarint(e.data[e.pos:])
		if err != nil {
			return info, fmt.Errorf("%w: %v", ErrCorruptDict, err)
		}
		vals[i] = v
		e.pos += n
	}
	shared, suffixLen := vals[0], vals[1]
	if shared > uint64(len(e.key)) || suffixLen > uint64(len(e.data)-e.pos) || suffixLen == 0 {
		// A zero-length suffix is impossible: keys are strictly increasing, so
		// every key differs from its predecessor in at least one trailing byte.
		return info, fmt.Errorf("%w: bad key lengths", ErrCorruptDict)
	}
	e.key = append(e.key[:shared], e.data[e.pos:e.pos+int(suffixLen)]...)
	e.pos += int(suffixLen)

	var rest [4]uint64
	for i := range rest {
		v, n, err := codec.Uvarint(e.data[e.pos:])
		if err != nil {
			return info, fmt.Errorf("%w: %v", ErrCorruptDict, err)
		}
		rest[i] = v
		e.pos += n
	}
	if rest[0] > math.MaxUint32 {
		return info, fmt.Errorf("%w: df %d too large", ErrCorruptDict, rest[0])
	}
	info = TermInfo{DF: uint32(rest[0]), TotalTF: rest[1], PostingsOff: rest[2], PositionsOff: rest[3]}
	if SingleBlock(info.DF) {
		for i := 0; i < 2; i++ {
			v, n, err := codec.Uvarint(e.data[e.pos:])
			if err != nil {
				return TermInfo{}, fmt.Errorf("%w: %v", ErrCorruptDict, err)
			}
			if v > math.MaxUint32 {
				return TermInfo{}, fmt.Errorf("%w: block bound %d too large", ErrCorruptDict, v)
			}
			e.pos += n
			if i == 0 {
				info.MaxTF = uint32(v)
			} else {
				info.MinLen = uint32(v)
			}
		}
	}
	return info, nil
}

// firstKey returns the first key of block i as a slice of the payload (the
// first entry has shared = 0, so its suffix is the whole key).
func (d *Dict) firstKey(i int) ([]byte, error) {
	b := d.data[d.blockOff(i):d.blockEnd(i)]
	shared, n1, err := codec.Uvarint(b)
	if err != nil || shared != 0 {
		return nil, fmt.Errorf("%w: block %d does not start with a full key", ErrCorruptDict, i)
	}
	l, n2, err := codec.Uvarint(b[n1:])
	if err != nil || l == 0 || l > uint64(len(b)-n1-n2) {
		return nil, fmt.Errorf("%w: block %d has a bad first key", ErrCorruptDict, i)
	}
	return b[n1+n2 : n1+n2+int(l)], nil
}

// Lookup finds a key. found is false if it is absent; err is non-nil only if
// the dictionary bytes are corrupt.
func (d *Dict) Lookup(key TermKey) (info TermInfo, found bool, err error) {
	if d.numBlocks == 0 {
		return info, false, nil
	}
	var kbuf [64]byte
	k := appendKey(kbuf[:0], key)

	// First block whose first key is greater than k; the key, if present, is
	// in the block before it.
	var searchErr error
	idx := sort.Search(d.numBlocks, func(i int) bool {
		fk, err := d.firstKey(i)
		if err != nil {
			searchErr = err
			return true
		}
		return bytes.Compare(fk, k) > 0
	})
	if searchErr != nil {
		return info, false, searchErr
	}
	if idx == 0 {
		return info, false, nil // smaller than every key
	}
	b := idx - 1
	dec := entryDecoder{data: d.data[:d.blockEnd(b)], pos: d.blockOff(b)}
	for j := 0; j < d.blockCount(b); j++ {
		info, err := dec.next()
		if err != nil {
			return TermInfo{}, false, err
		}
		switch c := bytes.Compare(dec.key, k); {
		case c == 0:
			return info, true, nil
		case c > 0:
			return TermInfo{}, false, nil // passed it: keys are sorted
		}
	}
	return TermInfo{}, false, nil
}

// Each calls fn for every key in order until fn returns false. The TermKey
// holds a copy of the term, so it is safe to keep.
func (d *Dict) Each(fn func(TermKey, TermInfo) bool) error {
	for b := 0; b < d.numBlocks; b++ {
		dec := entryDecoder{data: d.data[:d.blockEnd(b)], pos: d.blockOff(b)}
		for j := 0; j < d.blockCount(b); j++ {
			info, err := dec.next()
			if err != nil {
				return err
			}
			if !fn(keyFromBytes(dec.key), info) {
				return nil
			}
		}
		if dec.pos != d.blockEnd(b) {
			return fmt.Errorf("%w: block %d has %d unread bytes", ErrCorruptDict, b, d.blockEnd(b)-dec.pos)
		}
	}
	return nil
}

// DictIter walks the dictionary in key order one entry at a time, for callers
// (the segment merge) that must advance several dictionaries in step.
type DictIter struct {
	d   *Dict
	b   int // current block
	j   int // entries consumed in the current block
	dec entryDecoder
	err error
}

// Iter returns an iterator positioned before the first key.
func (d *Dict) Iter() *DictIter {
	it := &DictIter{d: d, b: -1}
	return it
}

// Next returns the next key and its info; ok is false at the end or on error
// (see Err).
func (it *DictIter) Next() (key TermKey, info TermInfo, ok bool) {
	if it.err != nil {
		return TermKey{}, TermInfo{}, false
	}
	if it.b < 0 || it.j == it.d.blockCount(it.b) {
		if it.b >= 0 && it.dec.pos != it.d.blockEnd(it.b) {
			it.err = fmt.Errorf("%w: block %d has unread bytes", ErrCorruptDict, it.b)
			return TermKey{}, TermInfo{}, false
		}
		it.b++
		if it.b >= it.d.numBlocks {
			return TermKey{}, TermInfo{}, false
		}
		it.dec = entryDecoder{data: it.d.data[:it.d.blockEnd(it.b)], pos: it.d.blockOff(it.b)}
		it.j = 0
	}
	info, err := it.dec.next()
	if err != nil {
		it.err = err
		return TermKey{}, TermInfo{}, false
	}
	it.j++
	return keyFromBytes(it.dec.key), info, true
}

// Err is the first corruption error met.
func (it *DictIter) Err() error { return it.err }
