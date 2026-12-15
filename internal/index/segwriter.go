package index

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// A segment is a directory of immutable files (format version 2):
//
//	terms.dict      term dictionary (dict.go)
//	postings.bin    per term: skip table (only if df > 128), then blocks of up to 128 postings
//	positions.bin   per posting: tf position deltas
//	doclens.bin     u32 length per (field, doc)
//	ids.bin         external IDs
//	seg.meta        JSON counters
//
// Skip table entry, one per block, 20 bytes, little-endian u32 fields:
//
//	lastDoc | maxTF | minDocLen | dataOff | posOff
//
// lastDoc is the largest doc ID in the block. maxTF is the largest term
// frequency in it and minDocLen the shortest length (in that term's field)
// among its documents: together they bound any document's score in the block
// without storing a score (IDF and average length change as the index grows).
// dataOff is the block's offset inside the term's block-data region (the bytes
// after the skip table); posOff is the offset of the block's positions inside
// the term's positions region. A term's number of blocks is ceil(df/128).
//
// A term with df <= 128 has a single block, so none of that is needed: it has
// no skip table, its block starts at the term's offset, its positions at the
// term's positions offset, and its maxTF and minDocLen live in the dictionary
// entry (TermInfo). The last doc ID is whatever decoding the block yields.

// File names inside a segment directory.
const (
	fileDict      = "terms.dict"
	filePostings  = "postings.bin"
	filePositions = "positions.bin"
	fileDocLens   = "doclens.bin"
	fileIDs       = "ids.bin"
	fileMeta      = "seg.meta"

	skipEntryLen = 20
)

// SegmentMeta is stored in seg.meta and describes the segment's contents.
type SegmentMeta struct {
	FormatVersion int               `json:"format_version"`
	NumDocs       int               `json:"num_docs"`
	TotalLen      [NumFields]uint64 `json:"total_len"`
	NumTerms      uint64            `json:"num_terms"`
	NumPostings   uint64            `json:"num_postings"`
	NumPositions  uint64            `json:"num_positions"`
	NumBlocks     uint64            `json:"num_blocks"`
	// Analyzer records how the text was analyzed. Queries must use the same
	// options or their terms will not match the indexed ones. Nil when the
	// writer was not told (for example in tests that feed tokens directly).
	Analyzer *analysis.Options `json:"analyzer,omitempty"`
}

// frameFile writes one framed file with buffering and an fsync on close.
type frameFile struct {
	f  *os.File
	bw *bufio.Writer
	fw *codec.Writer
}

func createFrame(path string, kind codec.Kind) (*frameFile, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	bw := bufio.NewWriterSize(f, 1<<16)
	fw, err := codec.NewWriter(bw, kind)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &frameFile{f: f, bw: bw, fw: fw}, nil
}

func (ff *frameFile) Write(p []byte) (int, error) { return ff.fw.Write(p) }
func (ff *frameFile) Offset() uint64              { return ff.fw.Offset() }

// Close writes the footer, flushes, fsyncs and closes the file.
func (ff *frameFile) Close() error {
	err := ff.fw.Close()
	if e := ff.bw.Flush(); err == nil {
		err = e
	}
	if e := ff.f.Sync(); err == nil {
		err = e
	}
	if e := ff.f.Close(); err == nil {
		err = e
	}
	return err
}

// writeFramed writes a complete payload as a framed file.
func writeFramed(path string, kind codec.Kind, payload []byte) error {
	ff, err := createFrame(path, kind)
	if err != nil {
		return err
	}
	if _, err := ff.Write(payload); err != nil {
		ff.Close()
		return err
	}
	if err := ff.Close(); err != nil {
		return err
	}
	crashHook("segfile:" + filepath.Base(path))
	return nil
}

// segmentWriter builds a segment. Terms must be added in strictly increasing
// (field, term) order; both the in-memory writer and the SPIMI merge do so.
type segmentWriter struct {
	dir       string
	ids       []string
	lens      [NumFields][]uint32
	postings  *frameFile
	positions *frameFile
	dict      dictBuilder
	meta      SegmentMeta

	// scratch buffers reused across terms
	blockData, posData, skip []byte
}

// newSegmentWriter creates dir (which must not exist) and opens the postings
// and positions files. ids and lens describe all documents of the segment.
func newSegmentWriter(dir string, ids []string, lens [NumFields][]uint32) (*segmentWriter, error) {
	for f := range lens {
		if len(lens[f]) != len(ids) {
			return nil, fmt.Errorf("index: %d ids but %d lengths for field %d", len(ids), len(lens[f]), f)
		}
	}
	if uint64(len(ids)) >= math.MaxUint32 {
		return nil, errors.New("index: too many documents for one segment")
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	w := &segmentWriter{dir: dir, ids: ids, lens: lens}
	var err error
	if w.postings, err = createFrame(filepath.Join(dir, filePostings), codec.KindPostings); err != nil {
		return nil, err
	}
	if w.positions, err = createFrame(filepath.Join(dir, filePositions), codec.KindPositions); err != nil {
		w.postings.Close()
		return nil, err
	}
	w.meta.FormatVersion = int(codec.Version)
	w.meta.NumDocs = len(ids)
	for f := range lens {
		for _, n := range lens[f] {
			w.meta.TotalLen[f] += uint64(n)
		}
	}
	return w, nil
}

// addTerm encodes one term. docs must be strictly increasing and below the
// segment's document count, tfs[i] >= 1, and positions holds, concatenated in
// posting order, tfs[i] non-decreasing positions for each posting.
func (w *segmentWriter) addTerm(key TermKey, docs, tfs, positions []uint32) error {
	if len(docs) == 0 || len(docs) != len(tfs) {
		return fmt.Errorf("index: term %v: %d docs, %d tfs", key, len(docs), len(tfs))
	}
	if key.Field >= NumFields {
		return fmt.Errorf("index: term %v: bad field", key)
	}
	lens := w.lens[key.Field]
	w.blockData, w.posData, w.skip = w.blockData[:0], w.posData[:0], w.skip[:0]

	single := SingleBlock(uint32(len(docs)))
	var totalTF uint64
	var info TermInfo
	prev := int64(-1)
	pi := 0 // index into positions
	for start := 0; start < len(docs); start += codec.BlockSize {
		end := min(start+codec.BlockSize, len(docs))
		bd, bt := docs[start:end], tfs[start:end]
		if int(bd[len(bd)-1]) >= len(lens) {
			return fmt.Errorf("index: term %v: doc %d out of range", key, bd[len(bd)-1])
		}
		var maxTF uint32
		minLen := uint32(math.MaxUint32)
		for i, d := range bd {
			maxTF = max(maxTF, bt[i])
			minLen = min(minLen, lens[d])
			totalTF += uint64(bt[i])
		}
		if single {
			info.MaxTF, info.MinLen = maxTF, minLen
		} else {
			w.skip = binary.LittleEndian.AppendUint32(w.skip, bd[len(bd)-1])
			w.skip = binary.LittleEndian.AppendUint32(w.skip, maxTF)
			w.skip = binary.LittleEndian.AppendUint32(w.skip, minLen)
			w.skip = binary.LittleEndian.AppendUint32(w.skip, uint32(len(w.blockData)))
			w.skip = binary.LittleEndian.AppendUint32(w.skip, uint32(len(w.posData)))
		}

		var err error
		if w.blockData, err = codec.AppendBlock(w.blockData, prev, bd, bt); err != nil {
			return fmt.Errorf("index: term %v: %w", key, err)
		}
		for _, tf := range bt {
			if pi+int(tf) > len(positions) {
				return fmt.Errorf("index: term %v: positions run out", key)
			}
			if w.posData, err = codec.AppendPositions(w.posData, positions[pi:pi+int(tf)]); err != nil {
				return fmt.Errorf("index: term %v: %w", key, err)
			}
			pi += int(tf)
		}
		prev = int64(bd[len(bd)-1])
		w.meta.NumBlocks++
	}
	if pi != len(positions) {
		return fmt.Errorf("index: term %v: %d positions left over", key, len(positions)-pi)
	}
	if uint64(len(w.blockData)) > math.MaxUint32 || uint64(len(w.posData)) > math.MaxUint32 {
		return codec.ErrTooLarge
	}

	info.DF, info.TotalTF = uint32(len(docs)), totalTF
	info.PostingsOff, info.PositionsOff = w.postings.Offset(), w.positions.Offset()
	if err := w.dict.add(key, info); err != nil {
		return err
	}
	if _, err := w.postings.Write(w.skip); err != nil {
		return err
	}
	if _, err := w.postings.Write(w.blockData); err != nil {
		return err
	}
	if _, err := w.positions.Write(w.posData); err != nil {
		return err
	}
	w.meta.NumTerms++
	w.meta.NumPostings += uint64(len(docs))
	w.meta.NumPositions += uint64(len(positions))
	return nil
}

// finish closes the postings and positions files and writes the remaining
// ones. After it returns the segment directory is complete.
func (w *segmentWriter) finish() error {
	if err := w.postings.Close(); err != nil {
		w.positions.Close()
		return err
	}
	crashHook("segfile:" + filePostings)
	if err := w.positions.Close(); err != nil {
		return err
	}
	crashHook("segfile:" + filePositions)
	dict, err := w.dict.finish()
	if err != nil {
		return err
	}
	if err := writeFramed(filepath.Join(w.dir, fileDict), codec.KindDict, dict); err != nil {
		return err
	}

	n := len(w.ids)
	lens := make([]byte, 0, NumFields*n*4)
	for f := 0; f < NumFields; f++ {
		for _, l := range w.lens[f] {
			lens = binary.LittleEndian.AppendUint32(lens, l)
		}
	}
	if err := writeFramed(filepath.Join(w.dir, fileDocLens), codec.KindDocLens, lens); err != nil {
		return err
	}

	var idBytes []byte
	ids := make([]byte, 0, 4*(n+1))
	for _, id := range w.ids {
		ids = binary.LittleEndian.AppendUint32(ids, uint32(len(idBytes)))
		idBytes = append(idBytes, id...)
	}
	if uint64(len(idBytes)) > math.MaxUint32 {
		return codec.ErrTooLarge
	}
	ids = binary.LittleEndian.AppendUint32(ids, uint32(len(idBytes)))
	if err := writeFramed(filepath.Join(w.dir, fileIDs), codec.KindIDs, append(ids, idBytes...)); err != nil {
		return err
	}

	meta, err := json.MarshalIndent(w.meta, "", "  ")
	if err != nil {
		return err
	}
	return writeFramed(filepath.Join(w.dir, fileMeta), codec.KindMeta, meta)
}

// abort closes any open files after a failure. The caller removes the directory.
func (w *segmentWriter) abort() {
	w.postings.Close()
	w.positions.Close()
}

// WriteSegment writes the in-memory index m as a segment in dir. It is the
// simple single-shot writer; the SPIMI builder produces identical files
// without holding the whole index in memory.
func WriteSegment(dir string, m *Mem) error {
	w, err := newSegmentWriter(dir, m.extIDs, m.lens)
	if err != nil {
		return err
	}
	for _, key := range m.Terms() {
		pl := m.postings[key]
		docs := make([]uint32, len(pl.docs))
		for i, d := range pl.docs {
			docs[i] = uint32(d)
		}
		if err := w.addTerm(key, docs, pl.tfs, pl.pos); err != nil {
			w.abort()
			return err
		}
	}
	if err := w.finish(); err != nil {
		return err
	}
	return nil
}
