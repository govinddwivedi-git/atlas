package index

import (
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// SizeReport compares the on-disk segment with a plain fixed-width layout of
// the same data.
//
// "Raw" means what a straightforward encoding would take without compression:
// postings as a u32 doc ID and a u32 tf (8 bytes per posting), positions as
// u32 (4 bytes each), and the dictionary as key bytes plus a fixed record of
// df (u32), total tf (u64) and two u64 offsets (28 bytes). Document lengths
// and external IDs are stored the same way in both, so they are equal.
type SizeReport struct {
	Files map[string]int64 `json:"files"` // actual bytes on disk, framing included
	Total int64            `json:"total"`

	SkipTableBytes int64 `json:"skip_table_bytes"` // inside postings.bin: 20 bytes per block of every term with df > 128
	BlockDataBytes int64 `json:"block_data_bytes"` // inside postings.bin: the encoded blocks

	Raw struct {
		Postings  int64 `json:"postings"`
		Positions int64 `json:"positions"`
		Dict      int64 `json:"dict"`
		DocLens   int64 `json:"doclens"`
		IDs       int64 `json:"ids"`
		Total     int64 `json:"total"`
	} `json:"raw"`
}

// framingBytes is the envelope around every file's payload (header + CRC).
const framingBytes = 12

// Sizes measures the segment.
func (s *Segment) Sizes() (SizeReport, error) {
	var r SizeReport
	r.Files = map[string]int64{}
	for _, name := range []string{fileDict, filePostings, filePositions, fileDocLens, fileIDs, fileMeta} {
		st, err := os.Stat(filepath.Join(s.dir, name))
		if err != nil {
			return r, err
		}
		r.Files[name] = st.Size()
		r.Total += st.Size()
	}
	var keyBytes int64
	if err := s.EachTerm(func(k TermKey, ti TermInfo) bool {
		keyBytes += int64(1 + len(k.Term))
		if !SingleBlock(ti.DF) {
			r.SkipTableBytes += int64((int(ti.DF)+codec.BlockSize-1)/codec.BlockSize) * skipEntryLen
		}
		return true
	}); err != nil {
		return r, err
	}
	r.BlockDataBytes = r.Files[filePostings] - framingBytes - r.SkipTableBytes
	r.Raw.Postings = 8 * int64(s.meta.NumPostings)
	r.Raw.Positions = 4 * int64(s.meta.NumPositions)
	r.Raw.Dict = keyBytes + 28*int64(s.meta.NumTerms)
	r.Raw.DocLens = r.Files[fileDocLens]
	r.Raw.IDs = r.Files[fileIDs]
	r.Raw.Total = r.Raw.Postings + r.Raw.Positions + r.Raw.Dict + r.Raw.DocLens + r.Raw.IDs
	return r, nil
}
