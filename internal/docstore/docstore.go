// Package docstore keeps the crawled documents (URL, title, text) so that
// search results can show titles and snippets. It is an append-only file of
// checksummed records; document N is the N-th record, which is also its DocID
// in the index built from the same sequence.
//
// Record: length u32 | payload | crc32c(payload) u32, little endian.
// Payload: uvarint-prefixed URL, title, text, then fetched unix seconds (varint).
//
// Crash behaviour: Append writes one record with a single write call. A crash
// can leave a torn record at the end of the file; Open recognises that (the
// last record is short or fails its checksum) and truncates it. A checksum
// failure anywhere before the last record is corruption and is an error: it is
// never silently dropped, since everything after it would be lost with it.
package docstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
)

// Doc is one stored document.
type Doc struct {
	URL     string
	Title   string
	Text    string
	Fetched int64 // unix seconds
}

// MaxRecord bounds one record, so a corrupt length cannot trigger a huge allocation.
const MaxRecord = 64 << 20

var (
	// ErrCorrupt means a record before the end of the file failed validation.
	ErrCorrupt = errors.New("docstore: corrupt record")
	// ErrNotFound is returned for an ID that does not exist.
	ErrNotFound = errors.New("docstore: no such document")
	// ErrTooLarge is returned when a document would exceed MaxRecord.
	ErrTooLarge = errors.New("docstore: document too large")

	crcTable = crc32.MakeTable(crc32.Castagnoli)
)

// Store is safe for concurrent use.
type Store struct {
	mu      sync.RWMutex
	f       *os.File
	offs    []int64 // start of record i
	end     int64   // end of the last record
	Dropped int64   // bytes of torn tail removed by Open
}

// Open opens or creates the store at path, validating every record.
func Open(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	s := &Store{f: f}
	if err := s.scan(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) scan() error {
	st, err := s.f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	var off int64
	var hdr [4]byte
	for off < size {
		torn := func() error { // the record at off cannot be completed
			s.Dropped = size - off
			if err := s.f.Truncate(off); err != nil {
				return err
			}
			return s.f.Sync()
		}
		if size-off < 8 {
			return s.finishScan(off, torn())
		}
		if _, err := s.f.ReadAt(hdr[:], off); err != nil {
			return err
		}
		n := int64(binary.LittleEndian.Uint32(hdr[:]))
		if n > MaxRecord {
			return fmt.Errorf("%w at offset %d: length %d", ErrCorrupt, off, n)
		}
		next := off + 8 + n
		if next > size {
			return s.finishScan(off, torn())
		}
		buf := make([]byte, n+4)
		if _, err := s.f.ReadAt(buf, off+4); err != nil {
			return err
		}
		payload, sum := buf[:n], binary.LittleEndian.Uint32(buf[n:])
		if crc32.Checksum(payload, crcTable) != sum {
			if next == size { // the very last record: a torn write
				return s.finishScan(off, torn())
			}
			return fmt.Errorf("%w at offset %d: checksum mismatch", ErrCorrupt, off)
		}
		if _, err := decode(payload); err != nil {
			return fmt.Errorf("%w at offset %d: %v", ErrCorrupt, off, err)
		}
		s.offs = append(s.offs, off)
		off = next
	}
	s.end = off
	return nil
}

func (s *Store) finishScan(off int64, err error) error {
	s.end = off
	return err
}

// Len is the number of stored documents.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.offs)
}

// Append stores a document and returns its ID.
func (s *Store) Append(d Doc) (uint32, error) {
	payload := encode(d)
	if len(payload) > MaxRecord {
		return 0, ErrTooLarge
	}
	rec := make([]byte, 0, len(payload)+8)
	rec = binary.LittleEndian.AppendUint32(rec, uint32(len(payload)))
	rec = append(rec, payload...)
	rec = binary.LittleEndian.AppendUint32(rec, crc32.Checksum(payload, crcTable))

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.f.WriteAt(rec, s.end); err != nil {
		return 0, err
	}
	id := uint32(len(s.offs))
	s.offs = append(s.offs, s.end)
	s.end += int64(len(rec))
	return id, nil
}

// Get returns document id.
func (s *Store) Get(id uint32) (Doc, error) {
	s.mu.RLock()
	if int(id) >= len(s.offs) {
		s.mu.RUnlock()
		return Doc{}, ErrNotFound
	}
	off := s.offs[id]
	s.mu.RUnlock()

	var hdr [4]byte
	if _, err := s.f.ReadAt(hdr[:], off); err != nil {
		return Doc{}, err
	}
	n := int64(binary.LittleEndian.Uint32(hdr[:]))
	buf := make([]byte, n+4)
	if _, err := s.f.ReadAt(buf, off+4); err != nil {
		return Doc{}, err
	}
	if crc32.Checksum(buf[:n], crcTable) != binary.LittleEndian.Uint32(buf[n:]) {
		return Doc{}, fmt.Errorf("%w: document %d changed on disk", ErrCorrupt, id)
	}
	return decode(buf[:n])
}

// Sync flushes the file to stable storage.
func (s *Store) Sync() error { return s.f.Sync() }

// Close syncs and closes the file.
func (s *Store) Close() error {
	err := s.f.Sync()
	if e := s.f.Close(); err == nil {
		err = e
	}
	return err
}

func encode(d Doc) []byte {
	b := make([]byte, 0, len(d.URL)+len(d.Title)+len(d.Text)+16)
	for _, s := range []string{d.URL, d.Title, d.Text} {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	return binary.AppendVarint(b, d.Fetched)
}

func decode(p []byte) (Doc, error) {
	var out [3]string
	for i := range out {
		n, k := binary.Uvarint(p)
		if k <= 0 || n > uint64(len(p)-k) {
			return Doc{}, io.ErrUnexpectedEOF
		}
		out[i] = string(p[k : k+int(n)])
		p = p[k+int(n):]
	}
	t, k := binary.Varint(p)
	if k <= 0 || k != len(p) {
		return Doc{}, errors.New("bad trailer")
	}
	return Doc{URL: out[0], Title: out[1], Text: out[2], Fetched: t}, nil
}
