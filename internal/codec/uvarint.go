// Package codec holds the byte-level encodings used by the index files:
// variable-byte integers, postings blocks, position lists and the checksummed
// file framing. It knows nothing about search.
package codec

import "errors"

// Decoding errors. They describe the bytes, never panic, and never read past
// the slice they are given.
var (
	ErrTruncated    = errors.New("codec: truncated input")
	ErrOverflow     = errors.New("codec: value overflows")
	ErrNonCanonical = errors.New("codec: non-canonical encoding")
	ErrInvalid      = errors.New("codec: invalid value")
)

// MaxUvarintLen is the longest encoding of a uint64.
const MaxUvarintLen = 10

// AppendUvarint appends v as a variable-byte integer: 7 bits per byte, least
// significant group first, high bit set on every byte except the last.
func AppendUvarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// Uvarint decodes one variable-byte integer from the start of b and returns
// the value and the number of bytes consumed.
//
// Decoding is strict: an encoding that is longer than necessary (a trailing
// zero group, such as 0x80 0x00 for 0) is rejected, so every value has exactly
// one valid encoding and decode-then-encode reproduces the input.
func Uvarint(b []byte) (v uint64, n int, err error) {
	var shift uint
	for i, c := range b {
		if i == MaxUvarintLen {
			return 0, 0, ErrOverflow
		}
		if c < 0x80 {
			if i == MaxUvarintLen-1 && c > 1 { // 10th byte may only add bit 63
				return 0, 0, ErrOverflow
			}
			if c == 0 && i > 0 {
				return 0, 0, ErrNonCanonical
			}
			return v | uint64(c)<<shift, i + 1, nil
		}
		v |= uint64(c&0x7f) << shift
		shift += 7
	}
	if len(b) >= MaxUvarintLen {
		return 0, 0, ErrOverflow
	}
	return 0, 0, ErrTruncated
}
