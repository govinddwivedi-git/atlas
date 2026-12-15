package index

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/edsrzf/mmap-go"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// Segment reads one on-disk segment through memory mappings. It implements
// Reader and is safe for concurrent searches.
//
// Lifetime: Close unmaps the files. Any iterator obtained from the segment
// must not be used after Close: touching unmapped memory is a fatal fault in
// Go, not a recoverable error. Phase 5 enforces this with reference counts;
// until then the caller owns the contract.
type Segment struct {
	dir  string
	meta SegmentMeta

	maps      []mmap.MMap
	dict      *Dict
	postings  []byte
	positions []byte
	doclens   []byte
	idOffs    []byte // (numDocs+1) little-endian u32
	idData    []byte

	errMu sync.Mutex
	err   error
}

var _ Reader = (*Segment)(nil)

// ErrCorruptSegment is returned for a segment whose files are inconsistent.
var ErrCorruptSegment = errors.New("index: corrupt segment")

// OpenSegment maps the segment in dir. If verify is true every file's CRC is
// checked (one sequential pass over the segment).
func OpenSegment(dir string, verify bool) (*Segment, error) {
	s := &Segment{dir: dir}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()

	payload := func(name string, kind codec.Kind) ([]byte, error) {
		m, err := mapFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		s.maps = append(s.maps, m)
		p, err := codec.Open(m, kind, verify)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return p, nil
	}

	metaBytes, err := payload(fileMeta, codec.KindMeta)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(metaBytes, &s.meta); err != nil {
		return nil, fmt.Errorf("%w: seg.meta: %v", ErrCorruptSegment, err)
	}
	if s.meta.FormatVersion != int(codec.Version) {
		return nil, fmt.Errorf("%w: seg.meta format version %d", codec.ErrUnsupportedVersion, s.meta.FormatVersion)
	}
	if s.meta.NumDocs < 0 {
		return nil, fmt.Errorf("%w: negative document count", ErrCorruptSegment)
	}

	dictBytes, err := payload(fileDict, codec.KindDict)
	if err != nil {
		return nil, err
	}
	if s.dict, err = OpenDict(dictBytes); err != nil {
		return nil, err
	}
	if uint64(s.dict.NumTerms()) != s.meta.NumTerms {
		return nil, fmt.Errorf("%w: dictionary has %d terms, meta says %d", ErrCorruptSegment, s.dict.NumTerms(), s.meta.NumTerms)
	}
	if s.postings, err = payload(filePostings, codec.KindPostings); err != nil {
		return nil, err
	}
	if s.positions, err = payload(filePositions, codec.KindPositions); err != nil {
		return nil, err
	}
	if s.doclens, err = payload(fileDocLens, codec.KindDocLens); err != nil {
		return nil, err
	}
	idsBytes, err := payload(fileIDs, codec.KindIDs)
	if err != nil {
		return nil, err
	}
	if err := s.checkDocFiles(idsBytes); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

// checkDocFiles validates doclens.bin and ids.bin against the document count.
func (s *Segment) checkDocFiles(ids []byte) error {
	n := s.meta.NumDocs
	if len(s.doclens) != NumFields*n*4 {
		return fmt.Errorf("%w: doclens.bin holds %d bytes for %d docs", ErrCorruptSegment, len(s.doclens), n)
	}
	for f := 0; f < NumFields; f++ {
		var sum uint64
		for d := 0; d < n; d++ {
			sum += uint64(binary.LittleEndian.Uint32(s.doclens[(f*n+d)*4:]))
		}
		if sum != s.meta.TotalLen[f] {
			return fmt.Errorf("%w: field %d lengths sum to %d, meta says %d", ErrCorruptSegment, f, sum, s.meta.TotalLen[f])
		}
	}
	if len(ids) < 4*(n+1) {
		return fmt.Errorf("%w: ids.bin too short", ErrCorruptSegment)
	}
	s.idOffs, s.idData = ids[:4*(n+1)], ids[4*(n+1):]
	prev := uint32(0)
	for d := 0; d <= n; d++ {
		o := binary.LittleEndian.Uint32(s.idOffs[4*d:])
		if o < prev || (d == 0 && o != 0) {
			return fmt.Errorf("%w: ids.bin offsets not increasing", ErrCorruptSegment)
		}
		prev = o
	}
	if int(prev) != len(s.idData) {
		return fmt.Errorf("%w: ids.bin offsets end at %d, data is %d bytes", ErrCorruptSegment, prev, len(s.idData))
	}
	return nil
}

func mapFile(path string) (mmap.MMap, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close() // the mapping stays valid after the handle is closed
	return mmap.Map(f, mmap.RDONLY, 0)
}

// Close unmaps all files. It is safe to call more than once.
func (s *Segment) Close() error {
	var first error
	for i := range s.maps {
		if err := s.maps[i].Unmap(); err != nil && first == nil {
			first = err
		}
	}
	s.maps = nil
	return first
}

// Meta returns the segment's counters.
func (s *Segment) Meta() SegmentMeta { return s.meta }

// Err returns the first corruption error met while reading postings or the
// dictionary after the segment was opened, or nil. Reader methods cannot
// return errors, so a failure makes the affected term look absent and is
// recorded here. With CRC verification at open this should never happen.
func (s *Segment) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *Segment) setErr(err error) {
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

// NumDocs implements Reader.
func (s *Segment) NumDocs() int { return s.meta.NumDocs }

// NumTerms is the number of distinct (field, term) keys.
func (s *Segment) NumTerms() int { return s.dict.NumTerms() }

// TotalLen implements Reader.
func (s *Segment) TotalLen(field uint8) uint64 { return s.meta.TotalLen[field] }

// DocLen implements Reader.
func (s *Segment) DocLen(field uint8, d DocID) uint32 {
	return binary.LittleEndian.Uint32(s.doclens[(int(field)*s.meta.NumDocs+int(d))*4:])
}

// ExternalID implements Reader. The string is a copy, not a view of the mapping.
func (s *Segment) ExternalID(d DocID) string {
	lo := binary.LittleEndian.Uint32(s.idOffs[4*int(d):])
	hi := binary.LittleEndian.Uint32(s.idOffs[4*int(d)+4:])
	return string(s.idData[lo:hi])
}

func (s *Segment) lookup(key TermKey) (TermInfo, bool) {
	info, found, err := s.dict.Lookup(key)
	if err != nil {
		s.setErr(err)
		return TermInfo{}, false
	}
	return info, found
}

// DF implements Reader.
func (s *Segment) DF(key TermKey) int {
	info, _ := s.lookup(key)
	return int(info.DF)
}

// Postings implements Reader.
func (s *Segment) Postings(key TermKey) PostingsIterator {
	info, found := s.lookup(key)
	if !found {
		return emptyIter{}
	}
	it, err := newDiskIter(s, info)
	if err != nil {
		s.setErr(err)
		return emptyIter{}
	}
	return it
}

// Terms returns a pull iterator over the segment's dictionary.
func (s *Segment) Terms() *DictIter { return s.dict.Iter() }

// TermInfo looks a key up in the dictionary.
func (s *Segment) TermInfo(key TermKey) (TermInfo, bool) { return s.lookup(key) }

// EachTerm calls fn for every key in order until fn returns false.
func (s *Segment) EachTerm(fn func(TermKey, TermInfo) bool) error { return s.dict.Each(fn) }

// ---- postings iterator -------------------------------------------------------

// diskIter walks one term's postings, decoding one block of up to 128
// postings at a time. Advance binary-searches the skip table so blocks that
// cannot contain the target are never decoded.
type diskIter struct {
	seg     *Segment
	skip    []byte // numBlocks * skipEntryLen; empty for a single-block term
	single  bool   // one block: no skip table, offsets are 0
	data    []byte // block-data region (bytes after the skip table)
	posData []byte // this term's positions region
	df, nb  int

	maxTF, minLen         uint32 // bounds of the only block; set when single
	listMaxTF, listMinLen uint32
	listBounded           bool
	decoded               int // blocks decoded so far

	blk  int // current block
	n, i int // postings in the block, index of the current one
	docs [codec.BlockSize]uint32
	tfs  [codec.BlockSize]uint32
	done bool

	// Position cursor: posBytePos is where posting posIdx of block posBlk
	// starts inside posData. Positions are decoded lazily and moving forward.
	posBlk, posIdx, posBytePos int
	posBuf                     []uint32
}

func newDiskIter(s *Segment, info TermInfo) (*diskIter, error) {
	if info.DF == 0 {
		return nil, fmt.Errorf("%w: term with zero document frequency", ErrCorruptSegment)
	}
	nb := (int(info.DF) + codec.BlockSize - 1) / codec.BlockSize
	skipEnd := info.PostingsOff
	if nb > 1 { // single-block terms have no skip table
		skipEnd += uint64(nb * skipEntryLen)
	}
	if skipEnd > uint64(len(s.postings)) || info.PositionsOff > uint64(len(s.positions)) {
		return nil, fmt.Errorf("%w: term offsets outside the files", ErrCorruptSegment)
	}
	it := &diskIter{
		seg:     s,
		single:  nb == 1,
		maxTF:   info.MaxTF,
		minLen:  info.MinLen,
		skip:    s.postings[info.PostingsOff:skipEnd], // empty when single
		data:    s.postings[skipEnd:],
		posData: s.positions[info.PositionsOff:],
		df:      int(info.DF),
		nb:      nb,
		posBlk:  -1,
	}
	if !it.loadBlock(0) {
		return nil, it.seg.Err()
	}
	return it, nil
}

func (it *diskIter) entry(b, field int) uint32 {
	return binary.LittleEndian.Uint32(it.skip[b*skipEntryLen+4*field:])
}

// lastDoc is the largest doc ID of block b. Only multi-block terms store it;
// the single block of a short list is always the loaded one.
func (it *diskIter) lastDoc(b int) uint32 {
	if it.single {
		return it.docs[it.n-1]
	}
	return it.entry(b, 0)
}

func (it *diskIter) dataOff(b int) int {
	if it.single {
		return 0
	}
	return int(it.entry(b, 3))
}

func (it *diskIter) posOff(b int) int {
	if it.single {
		return 0
	}
	return int(it.entry(b, 4))
}

// loadBlock decodes block b and positions the iterator on its first posting.
func (it *diskIter) loadBlock(b int) bool {
	n := codec.BlockSize
	if b == it.nb-1 {
		n = it.df - b*codec.BlockSize
	}
	prev := int64(-1)
	if b > 0 {
		prev = int64(it.lastDoc(b - 1))
	}
	off := it.dataOff(b)
	var err error
	switch {
	case off > len(it.data):
		err = fmt.Errorf("%w: block offset outside postings", ErrCorruptSegment)
	default:
		_, err = codec.DecodeBlock(it.data[off:], prev, it.docs[:n], it.tfs[:n])
	}
	if err == nil {
		if it.single {
			// No skip table to compare with; at least the doc IDs must exist.
			if int(it.docs[n-1]) >= it.seg.meta.NumDocs {
				err = fmt.Errorf("%w: doc %d beyond the segment's %d documents", ErrCorruptSegment, it.docs[n-1], it.seg.meta.NumDocs)
			}
		} else if it.docs[n-1] != it.entry(b, 0) {
			err = fmt.Errorf("%w: block %d ends at doc %d, skip table says %d", ErrCorruptSegment, b, it.docs[n-1], it.entry(b, 0))
		}
	}
	if err != nil {
		it.seg.setErr(err)
		it.done = true
		return false
	}
	it.blk, it.n, it.i = b, n, 0
	it.decoded++
	return true
}

var _ BlockMaxIterator = (*diskIter)(nil)

// BlocksDecoded implements BlocksDecoded.
func (it *diskIter) BlocksDecoded() int { return it.decoded }

// ListBounds implements BlockMaxIterator. For a single-block term the values
// come from the dictionary; otherwise they are the extremes of the skip table
// (read once, no block is decoded).
func (it *diskIter) ListBounds() (uint32, uint32) {
	if it.single {
		return it.maxTF, it.minLen
	}
	if !it.listBounded {
		it.listMinLen = ^uint32(0)
		for b := 0; b < it.nb; b++ {
			it.listMaxTF = max(it.listMaxTF, it.entry(b, 1))
			it.listMinLen = min(it.listMinLen, it.entry(b, 2))
		}
		it.listBounded = true
	}
	return it.listMaxTF, it.listMinLen
}

// ShallowAdvance implements BlockMaxIterator.
func (it *diskIter) ShallowAdvance(target DocID) (DocID, uint32, uint32) {
	if it.done {
		return NoMoreDocs, 0, 0
	}
	if it.single {
		if uint32(target) > it.docs[it.n-1] {
			return NoMoreDocs, 0, 0
		}
		return DocID(it.docs[it.n-1]), it.maxTF, it.minLen
	}
	// The iterator never moves backwards, so the first posting >= target is in
	// the current block or a later one.
	lo := it.blk
	j := lo + sort.Search(it.nb-lo, func(k int) bool { return it.entry(lo+k, 0) >= uint32(target) })
	if j >= it.nb {
		return NoMoreDocs, 0, 0
	}
	return DocID(it.entry(j, 0)), it.entry(j, 1), it.entry(j, 2)
}

func (it *diskIter) DocID() DocID {
	if it.done {
		return NoMoreDocs
	}
	return DocID(it.docs[it.i])
}

func (it *diskIter) Freq() uint32 { return it.tfs[it.i] }

func (it *diskIter) Next() DocID {
	if it.done {
		return NoMoreDocs
	}
	it.i++
	if it.i < it.n {
		return DocID(it.docs[it.i])
	}
	if it.blk+1 >= it.nb {
		it.done = true
		return NoMoreDocs
	}
	if !it.loadBlock(it.blk + 1) {
		return NoMoreDocs
	}
	return DocID(it.docs[0])
}

func (it *diskIter) Advance(target DocID) DocID {
	if it.done || it.docs[it.i] >= uint32(target) {
		return it.DocID()
	}
	if uint32(target) > it.lastDoc(it.blk) {
		// Skip whole blocks: first later block whose last doc reaches target.
		lo := it.blk + 1
		j := lo + sort.Search(it.nb-lo, func(k int) bool { return it.lastDoc(lo+k) >= uint32(target) })
		if j >= it.nb {
			it.done = true
			return NoMoreDocs
		}
		if !it.loadBlock(j) {
			return NoMoreDocs
		}
	}
	it.i += sort.Search(it.n-it.i, func(k int) bool { return it.docs[it.i+k] >= uint32(target) })
	return DocID(it.docs[it.i])
}

// Positions implements PostingsIterator. It walks the block's position data
// forward from the last known posting, so reading positions of consecutive
// documents decodes each posting's positions once.
func (it *diskIter) Positions() []uint32 {
	if it.done {
		return nil
	}
	if it.posBlk != it.blk || it.posIdx > it.i {
		off := it.posOff(it.blk)
		if off > len(it.posData) {
			it.seg.setErr(fmt.Errorf("%w: positions offset outside file", ErrCorruptSegment))
			return nil
		}
		it.posBlk, it.posIdx, it.posBytePos = it.blk, 0, off
	}
	for it.posIdx <= it.i {
		tf := int(it.tfs[it.posIdx])
		if cap(it.posBuf) < tf {
			it.posBuf = make([]uint32, tf)
		}
		buf := it.posBuf[:tf]
		used, err := codec.DecodePositions(it.posData[it.posBytePos:], buf)
		if err != nil {
			it.seg.setErr(fmt.Errorf("%w: positions: %v", ErrCorruptSegment, err))
			return nil
		}
		if it.posIdx == it.i {
			return buf // cursor stays on this posting so a repeat call is cheap and correct
		}
		it.posBytePos += used
		it.posIdx++
	}
	return nil
}
