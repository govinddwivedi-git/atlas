// Package dedup detects near-duplicate documents with SimHash.
//
// Fingerprint turns a text into 64 bits such that similar texts get
// fingerprints that differ in few bits (small Hamming distance). It hashes
// every word 3-gram ("shingle") and lets each bit of the result be the majority
// vote of the shingles' bits.
//
// Index finds, among earlier fingerprints, one within Hamming distance k <= 3.
// Pigeonhole: split the 64 bits into 4 blocks of 16; two fingerprints that
// differ in at most 3 bits agree exactly on at least one block, so looking up
// the 4 blocks finds every candidate, and only candidates are compared.
package dedup

import (
	"hash/fnv"
	"math/bits"
	"strings"
	"unicode"
)

// Fingerprint computes the SimHash of text. Texts with no words get 0.
func Fingerprint(text string) uint64 {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(words) == 0 {
		return 0
	}
	const n = 3
	var votes [64]int
	add := func(shingle string) {
		h := fnv.New64a()
		h.Write([]byte(shingle))
		v := h.Sum64()
		for b := 0; b < 64; b++ {
			if v>>b&1 == 1 {
				votes[b]++
			} else {
				votes[b]--
			}
		}
	}
	if len(words) < n {
		add(strings.Join(words, " "))
	} else {
		for i := 0; i+n <= len(words); i++ {
			add(strings.Join(words[i:i+n], " "))
		}
	}
	var fp uint64
	for b := 0; b < 64; b++ {
		if votes[b] > 0 {
			fp |= 1 << b
		}
	}
	return fp
}

// Distance is the Hamming distance between two fingerprints.
func Distance(a, b uint64) int { return bits.OnesCount64(a ^ b) }

// MaxK is the largest distance Index supports.
const MaxK = 3

// Index remembers fingerprints and finds near-duplicates among them.
type Index struct {
	k      int
	fps    []uint64
	blocks [4]map[uint16][]int32
}

// NewIndex returns an index that reports fingerprints within distance k
// (0 <= k <= MaxK) as duplicates.
func NewIndex(k int) *Index {
	if k < 0 || k > MaxK {
		panic("dedup: k out of range")
	}
	ix := &Index{k: k}
	for i := range ix.blocks {
		ix.blocks[i] = map[uint16][]int32{}
	}
	return ix
}

// Find returns the ID of the earliest stored fingerprint within distance k of
// fp, if any.
func (ix *Index) Find(fp uint64) (id int, ok bool) {
	best := -1
	for b := 0; b < 4; b++ {
		for _, cand := range ix.blocks[b][uint16(fp>>(16*b))] {
			if (best < 0 || int(cand) < best) && Distance(ix.fps[cand], fp) <= ix.k {
				best = int(cand)
			}
		}
	}
	return best, best >= 0
}

// Add stores fp and returns its ID (the number of fingerprints before it).
func (ix *Index) Add(fp uint64) int {
	id := len(ix.fps)
	ix.fps = append(ix.fps, fp)
	for b := 0; b < 4; b++ {
		key := uint16(fp >> (16 * b))
		ix.blocks[b][key] = append(ix.blocks[b][key], int32(id))
	}
	return id
}

// Len is the number of stored fingerprints.
func (ix *Index) Len() int { return len(ix.fps) }
