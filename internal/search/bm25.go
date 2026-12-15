// Package search ranks documents for a query: BM25 scoring, top-k selection
// and the query algorithms (exhaustive here; WAND and Block-Max WAND later).
package search

import (
	"math"

	"github.com/govinddwivedi-git/atlas/internal/index"
)

// Params are the BM25 parameters and the field weights.
type Params struct {
	K1         float64 // term-frequency saturation
	B          float64 // length normalization strength, 0..1
	TitleBoost float64 // weight of the title field; the body weight is 1
}

// DefaultParams are the textbook values with the agreed starting title boost.
var DefaultParams = Params{K1: 1.2, B: 0.75, TitleBoost: 2.0}

// FieldWeight is the multiplier applied to a field's BM25 score.
func (p Params) FieldWeight(field uint8) float64 {
	if field == index.FieldTitle {
		return p.TitleBoost
	}
	return 1
}

// Stats are the collection statistics BM25 needs. They are passed in rather
// than read from the index at scoring time, because in a sharded deployment
// they must be global (summed over all shards), not local.
type Stats struct {
	NumDocs  uint64
	TotalLen [index.NumFields]uint64
	DF       map[index.TermKey]uint64 // only for the query's terms
}

// CollectStats gathers statistics from a single index for the given terms.
func CollectStats(r index.Reader, keys []index.TermKey) Stats {
	s := Stats{NumDocs: uint64(r.NumDocs()), DF: make(map[index.TermKey]uint64, len(keys))}
	for f := uint8(0); f < index.NumFields; f++ {
		s.TotalLen[f] = r.TotalLen(f)
	}
	for _, k := range keys {
		s.DF[k] = uint64(r.DF(k))
	}
	return s
}

// AvgLen is the mean field length over all documents.
func (s Stats) AvgLen(field uint8) float64 {
	if s.NumDocs == 0 {
		return 0
	}
	return float64(s.TotalLen[field]) / float64(s.NumDocs)
}

// IDF is the Lucene-style inverse document frequency,
//
//	ln(1 + (N - df + 0.5) / (df + 0.5))
//
// which stays positive even for a term present in every document (the
// classic log((N-df+0.5)/(df+0.5)) goes negative there).
func IDF(numDocs, df uint64) float64 {
	return math.Log(1 + (float64(numDocs)-float64(df)+0.5)/(float64(df)+0.5))
}

// TermScorer scores one query term (one postings list). It is the single
// place where a term's contribution is computed; every search algorithm calls
// it, which is what makes their results bit-identical.
type TermScorer struct {
	Weight float64 // field weight * idf
	K1, B  float64
	AvgLen float64
}

// NewTermScorer builds the scorer for a term from the statistics.
func NewTermScorer(p Params, st Stats, key index.TermKey) TermScorer {
	return TermScorer{
		Weight: p.FieldWeight(key.Field) * IDF(st.NumDocs, st.DF[key]),
		K1:     p.K1,
		B:      p.B,
		AvgLen: st.AvgLen(key.Field),
	}
}

// Score is the BM25 contribution of a term with frequency tf in a document
// whose field has length docLen:
//
//	weight * (k1+1)*tf / (tf + k1*(1 - b + b*docLen/avgLen))
func (s TermScorer) Score(tf, docLen uint32) float64 {
	f := float64(tf)
	norm := 1 - s.B + s.B*float64(docLen)/s.AvgLen
	return s.Weight * ((s.K1 + 1) * f / (f + s.K1*norm))
}

// boundSlack makes an upper bound safe against floating-point rounding. In
// exact arithmetic the contribution grows with tf and shrinks with the
// document length, but computed in float64 two nearly equal inputs can round
// the "wrong" way by an ulp or so. A relative 1e-9 is about a million times
// that, and small enough not to loosen pruning measurably.
const boundSlack = 1e-9

// UpperBound is a value no Score(tf, docLen) can exceed when tf <= maxTF and
// docLen >= minLen. WAND and Block-Max WAND compare sums of these with the
// current threshold, so they must never be too small.
func (s TermScorer) UpperBound(maxTF, minLen uint32) float64 {
	return s.Score(maxTF, minLen) * (1 + boundSlack)
}
