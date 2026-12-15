package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
)

// Every index file has the same envelope:
//
//	magic "ATLS" (4) | format version u16 | file kind u16 | payload ... | crc32c u32
//
// all little-endian. The CRC (Castagnoli) covers every byte before it.
// Payload offsets used elsewhere in the format are relative to the payload
// start and stored as u32, so a payload may not exceed 4 GiB.

// Kind identifies what a framed file contains.
type Kind uint16

// File kinds.
const (
	KindDict Kind = iota + 1
	KindPostings
	KindPositions
	KindDocLens
	KindIDs
	KindMeta
	KindManifest
	KindDeletes
)

// Version is the file format version written by this code.
const Version uint16 = 2

const (
	headerLen = 8
	footerLen = 4
)

var magic = [4]byte{'A', 'T', 'L', 'S'}

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Framing errors.
var (
	ErrShortFile          = errors.New("codec: file too short")
	ErrBadMagic           = errors.New("codec: bad magic (not an Atlas file)")
	ErrUnsupportedVersion = errors.New("codec: unsupported format version")
	ErrWrongKind          = errors.New("codec: wrong file kind")
	ErrChecksum           = errors.New("codec: checksum mismatch")
	ErrTooLarge           = errors.New("codec: payload exceeds 4 GiB")
	ErrClosed             = errors.New("codec: write after close")
)

// maxPayload is a variable only so a test can lower it.
var maxPayload uint64 = math.MaxUint32

// Writer writes a framed file: header on creation, payload through Write,
// checksum footer on Close. It does not close the underlying writer.
type Writer struct {
	w       io.Writer
	crc     hash.Hash32
	payload uint64
	closed  bool
}

// NewWriter writes the header for a file of the given kind.
func NewWriter(w io.Writer, kind Kind) (*Writer, error) {
	fw := &Writer{w: w, crc: crc32.New(crcTable)}
	var h [headerLen]byte
	copy(h[:4], magic[:])
	binary.LittleEndian.PutUint16(h[4:], Version)
	binary.LittleEndian.PutUint16(h[6:], uint16(kind))
	if err := fw.raw(h[:]); err != nil {
		return nil, err
	}
	return fw, nil
}

func (fw *Writer) raw(p []byte) error {
	if _, err := fw.w.Write(p); err != nil {
		return err
	}
	fw.crc.Write(p)
	return nil
}

// Write appends payload bytes.
func (fw *Writer) Write(p []byte) (int, error) {
	if fw.closed {
		return 0, ErrClosed
	}
	if fw.payload+uint64(len(p)) > maxPayload {
		return 0, ErrTooLarge
	}
	if err := fw.raw(p); err != nil {
		return 0, err
	}
	fw.payload += uint64(len(p))
	return len(p), nil
}

// Offset is the number of payload bytes written so far, which is the offset
// where the next Write will land (relative to the payload start).
func (fw *Writer) Offset() uint64 { return fw.payload }

// Close writes the checksum footer.
func (fw *Writer) Close() error {
	if fw.closed {
		return ErrClosed
	}
	fw.closed = true
	var f [footerLen]byte
	binary.LittleEndian.PutUint32(f[:], fw.crc.Sum32())
	_, err := fw.w.Write(f[:])
	return err
}

// Frame wraps a complete payload in the envelope.
func Frame(kind Kind, payload []byte) ([]byte, error) {
	var buf sliceWriter
	fw, err := NewWriter(&buf, kind)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(payload); err != nil {
		return nil, err
	}
	if err := fw.Close(); err != nil {
		return nil, err
	}
	return buf, nil
}

type sliceWriter []byte

func (s *sliceWriter) Write(p []byte) (int, error) { *s = append(*s, p...); return len(p), nil }

// Open checks the envelope of a complete file image and returns the payload
// (a sub-slice of data, not a copy). It always checks magic, version and kind.
// If verify is true it also checks the CRC over the whole file; callers that
// have just written the file or accept the cost of a full pass should pass true.
func Open(data []byte, want Kind, verify bool) ([]byte, error) {
	if len(data) < headerLen+footerLen {
		return nil, fmt.Errorf("%w: %d bytes", ErrShortFile, len(data))
	}
	if [4]byte(data[:4]) != magic {
		return nil, ErrBadMagic
	}
	if v := binary.LittleEndian.Uint16(data[4:]); v != Version {
		return nil, fmt.Errorf("%w: file has version %d, this code reads %d", ErrUnsupportedVersion, v, Version)
	}
	if k := Kind(binary.LittleEndian.Uint16(data[6:])); k != want {
		return nil, fmt.Errorf("%w: file has kind %d, want %d", ErrWrongKind, k, want)
	}
	body := data[:len(data)-footerLen]
	if verify {
		got := crc32.Update(0, crcTable, body)
		if want := binary.LittleEndian.Uint32(data[len(data)-footerLen:]); got != want {
			return nil, fmt.Errorf("%w: computed %08x, stored %08x", ErrChecksum, got, want)
		}
	}
	return body[headerLen:], nil
}
