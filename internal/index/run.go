package index

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// A run is a temporary file that holds the postings of the documents indexed
// since the previous flush, sorted by term. It exists only for the duration of
// one build, so it has no version and no compatibility promise.
//
//	"ATRN" | record ... | 0x00 (end) | crc32c u32
//	record = keyLen uvarint (>= 1) | key (field byte + term) | df uvarint | df postings
//	posting = docGap uvarint | tf uvarint | tf position deltas
//
// docGap is relative to the previous posting of the same record, starting from
// -1, so it is always >= 1. Doc IDs are the global IDs of the whole build.
// The CRC covers every byte before it, so a damaged run fails the build
// instead of silently producing a wrong segment.

var runMagic = [4]byte{'A', 'T', 'R', 'N'}

// ErrCorruptRun is returned for a damaged or inconsistent run file.
var ErrCorruptRun = errors.New("index: corrupt run file")

// runPostings is one term's postings inside a run being built in memory.
type runPostings struct {
	docs []uint32
	tfs  []uint32
	pos  []uint32 // concatenated positions, tfs[i] per posting
}

// writeRun writes the in-memory postings, sorted by key, to path.
func writeRun(path string, mem map[TermKey]*runPostings) error {
	keys := make([]TermKey, 0, len(mem))
	for k := range mem {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<16)
	crc := crc32.New(crcTable)
	w := io.MultiWriter(bw, crc)

	werr := func() error {
		if _, err := w.Write(runMagic[:]); err != nil {
			return err
		}
		var buf []byte
		for _, k := range keys {
			p := mem[k]
			buf = buf[:0]
			buf = codec.AppendUvarint(buf, uint64(1+len(k.Term)))
			buf = append(buf, k.Field)
			buf = append(buf, k.Term...)
			buf = codec.AppendUvarint(buf, uint64(len(p.docs)))
			prev := int64(-1)
			pi := 0
			for i, d := range p.docs {
				buf = codec.AppendUvarint(buf, uint64(int64(d)-prev))
				prev = int64(d)
				buf = codec.AppendUvarint(buf, uint64(p.tfs[i]))
				var err error
				if buf, err = codec.AppendPositions(buf, p.pos[pi:pi+int(p.tfs[i])]); err != nil {
					return err
				}
				pi += int(p.tfs[i])
			}
			if _, err := w.Write(buf); err != nil {
				return err
			}
		}
		if _, err := w.Write([]byte{0}); err != nil { // end marker
			return err
		}
		_, err := bw.Write(binary.LittleEndian.AppendUint32(nil, crc.Sum32())) // not hashed
		return err
	}()
	if e := bw.Flush(); werr == nil {
		werr = e
	}
	if e := f.Close(); werr == nil {
		werr = e
	}
	return werr
}

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// postingsAcc accumulates one term's postings across runs during the merge.
type postingsAcc struct {
	docs, tfs, pos []uint32
}

func (a *postingsAcc) reset() { a.docs, a.tfs, a.pos = a.docs[:0], a.tfs[:0], a.pos[:0] }

// runReader streams the records of one run, in key order.
type runReader struct {
	idx  int // run number: the merge tie-break, so equal keys come out in run order
	f    *os.File
	size int64
	br   *bufio.Reader
	lr   *io.LimitedReader
	crc  hash.Hash32

	key []byte // current key (field byte + term); valid after a successful advance
	df  int    // postings of the current record not yet read
}

func openRun(path string, idx, bufSize int) (*runReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() < int64(len(runMagic))+1+4 {
		f.Close()
		return nil, fmt.Errorf("%w: %s is %d bytes", ErrCorruptRun, path, st.Size())
	}
	r := &runReader{idx: idx, f: f, size: st.Size(), crc: crc32.New(crcTable)}
	r.lr = &io.LimitedReader{R: f, N: st.Size() - 4} // everything but the stored CRC
	r.br = bufio.NewReaderSize(io.TeeReader(r.lr, r.crc), bufSize)
	var m [4]byte
	if _, err := io.ReadFull(r.br, m[:]); err != nil || m != runMagic {
		f.Close()
		return nil, fmt.Errorf("%w: %s: bad magic", ErrCorruptRun, path)
	}
	return r, nil
}

func (r *runReader) close() { r.f.Close() }

func (r *runReader) uvarint() (uint64, error) {
	v, err := binary.ReadUvarint(r.br)
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, fmt.Errorf("%w: %v", ErrCorruptRun, err)
	}
	return v, nil
}

// advance reads the next record header. It returns false at the end of the
// run, after checking that nothing follows the end marker and that the CRC
// matches.
func (r *runReader) advance() (bool, error) {
	if r.df != 0 {
		return false, fmt.Errorf("%w: %d postings of the previous record unread", ErrCorruptRun, r.df)
	}
	keyLen, err := r.uvarint()
	if err != nil {
		return false, err
	}
	if keyLen == 0 {
		if r.br.Buffered() != 0 || r.lr.N != 0 {
			return false, fmt.Errorf("%w: data after the end marker", ErrCorruptRun)
		}
		var stored [4]byte
		if _, err := r.f.ReadAt(stored[:], r.size-4); err != nil {
			return false, fmt.Errorf("%w: %v", ErrCorruptRun, err)
		}
		if got, want := r.crc.Sum32(), binary.LittleEndian.Uint32(stored[:]); got != want {
			return false, fmt.Errorf("%w: checksum mismatch (computed %08x, stored %08x)", ErrCorruptRun, got, want)
		}
		return false, nil
	}
	if keyLen > 1<<20 {
		return false, fmt.Errorf("%w: key of %d bytes", ErrCorruptRun, keyLen)
	}
	if cap(r.key) < int(keyLen) {
		r.key = make([]byte, keyLen)
	}
	r.key = r.key[:keyLen]
	if _, err := io.ReadFull(r.br, r.key); err != nil {
		return false, fmt.Errorf("%w: %v", ErrCorruptRun, err)
	}
	df, err := r.uvarint()
	if err != nil {
		return false, err
	}
	if df == 0 || df > math.MaxUint32 {
		return false, fmt.Errorf("%w: document frequency %d", ErrCorruptRun, df)
	}
	r.df = int(df)
	return true, nil
}

// readPostings appends the current record's postings to acc. Doc IDs in a run
// are global and each record's gaps start from -1, so the decoded IDs can be
// appended directly; runs hold increasing doc ranges, which the check below
// enforces across the runs of one term.
func (r *runReader) readPostings(acc *postingsAcc) error {
	prev := int64(-1)
	for ; r.df > 0; r.df-- {
		gap, err := r.uvarint()
		if err != nil {
			return err
		}
		tf, err := r.uvarint()
		if err != nil {
			return err
		}
		doc := prev + int64(gap)
		if gap == 0 || gap > math.MaxUint32 || tf == 0 || tf > math.MaxUint32 || doc >= math.MaxUint32 {
			return fmt.Errorf("%w: bad posting (gap %d, tf %d)", ErrCorruptRun, gap, tf)
		}
		if n := len(acc.docs); n > 0 && doc <= int64(acc.docs[n-1]) {
			return fmt.Errorf("%w: doc IDs not increasing across runs", ErrCorruptRun)
		}
		prev = doc
		acc.docs = append(acc.docs, uint32(doc))
		acc.tfs = append(acc.tfs, uint32(tf))
		var p uint64
		for i := uint64(0); i < tf; i++ {
			d, err := r.uvarint()
			if err != nil {
				return err
			}
			p += d
			if d > math.MaxUint32 || p > math.MaxUint32 {
				return fmt.Errorf("%w: position overflow", ErrCorruptRun)
			}
			acc.pos = append(acc.pos, uint32(p))
		}
	}
	return nil
}

// runHeap orders runReaders by (key, run index) for the k-way merge.
type runHeap []*runReader

func (h runHeap) Len() int { return len(h) }
func (h runHeap) Less(i, j int) bool {
	if c := bytes.Compare(h[i].key, h[j].key); c != 0 {
		return c < 0
	}
	return h[i].idx < h[j].idx
}
func (h runHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *runHeap) Push(x any)   { *h = append(*h, x.(*runReader)) }
func (h *runHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
