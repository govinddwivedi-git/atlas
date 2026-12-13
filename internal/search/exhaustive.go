package search

import (
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

// QueryKeys turns query text into the postings lists to score.
//
// The text goes through the same analyzer as documents. Repeated terms are
// collapsed (a query is a set of terms, so "cell cell" scores like "cell";
// otherwise repetition would multiply a term's contribution). Each term is
// looked up in both fields. The result is sorted by (field, term), the fixed
// order in which contributions are summed.
func QueryKeys(an *analysis.Analyzer, text string) []index.TermKey {
	seen := map[string]struct{}{}
	var keys []index.TermKey
	for _, tok := range an.Analyze(text) {
		if _, dup := seen[tok.Term]; dup {
			continue
		}
		seen[tok.Term] = struct{}{}
		for f := uint8(0); f < index.NumFields; f++ {
			keys = append(keys, index.TermKey{Field: f, Term: tok.Term})
		}
	}
	sortKeys(keys)
	return keys
}

func sortKeys(keys []index.TermKey) {
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })
}

// Counters report how much work a query did.
type Counters struct {
	PostingsScored int // (term, document) pairs whose BM25 contribution was computed
}

// Result is the outcome of a search.
type Result struct {
	Hits     []Hit
	Counters Counters
}

// queryTerm is one postings list being walked, with its scorer.
type queryTerm struct {
	key    index.TermKey
	it     index.PostingsIterator
	scorer TermScorer
}

// Exhaustive scores every document that contains at least one query term and
// returns the best k. It is the reference implementation: WAND and Block-Max
// WAND must return exactly the same hits and scores.
//
// It is document-at-a-time: all lists advance together, and for each document
// the contributions are summed in (field, term) order.
func Exhaustive(r index.Reader, st Stats, p Params, keys []index.TermKey, k int) Result {
	keys = append([]index.TermKey(nil), keys...)
	sortKeys(keys)

	var terms []queryTerm
	for i, key := range keys {
		if i > 0 && key == keys[i-1] {
			continue // duplicate key
		}
		if st.DF[key] == 0 {
			continue // term occurs nowhere: contributes nothing
		}
		terms = append(terms, queryTerm{key: key, it: r.Postings(key), scorer: NewTermScorer(p, st, key)})
	}

	top := NewTopK(k)
	var c Counters
	for {
		doc := index.NoMoreDocs
		for i := range terms {
			if d := terms[i].it.DocID(); d < doc {
				doc = d
			}
		}
		if doc == index.NoMoreDocs {
			break
		}
		var score float64
		for i := range terms {
			t := &terms[i]
			if t.it.DocID() != doc {
				continue
			}
			score += t.scorer.Score(t.it.Freq(), r.DocLen(t.key.Field, doc))
			c.PostingsScored++
			t.it.Next()
		}
		top.Push(Hit{Doc: doc, ExtID: r.ExternalID(doc), Score: score})
	}
	return Result{Hits: top.Sorted(), Counters: c}
}
