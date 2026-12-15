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
	DocsScored     int // documents whose score was computed (after the filter)
	BlocksDecoded  int // postings blocks decoded, for iterators that report it
	BlockMaxSkips  int // Block-Max WAND only: pivots rejected by block bounds without scoring
	FilterRejected int // candidate documents the filter turned down
}

// DocFilter restricts the documents that may be returned (a phrase match, for
// example). Match is called with strictly increasing doc IDs. The filter only
// removes documents; it never changes the score of the ones that remain.
type DocFilter interface {
	Match(doc index.DocID) bool
}

// Query is what the search algorithms execute: the postings lists to score and
// an optional filter. A document is a candidate if it appears in any of the
// lists (OR semantics) and passes the filter.
//
// A filter holds postings iterators, which only move forward, so one filter
// serves exactly one execution. The query therefore carries a factory, and
// every execution asks it for a fresh filter. A Query value can be run any
// number of times, with any algorithm.
type Query struct {
	Keys      []index.TermKey
	NewFilter func() DocFilter // nil means no filter
}

func (q Query) filter() DocFilter {
	if q.NewFilter == nil {
		return nil
	}
	return q.NewFilter()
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
	return ExhaustiveQuery(r, st, p, Query{Keys: keys}, k)
}

// ExhaustiveQuery is Exhaustive with an optional filter.
func ExhaustiveQuery(r index.Reader, st Stats, p Params, q Query, k int) Result {
	keys := append([]index.TermKey(nil), q.Keys...)
	sortKeys(keys)
	filter := q.filter()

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
		if filter != nil && !filter.Match(doc) {
			c.FilterRejected++
			for i := range terms {
				if terms[i].it.DocID() == doc {
					terms[i].it.Next()
				}
			}
			continue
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
		c.DocsScored++
		top.Push(Hit{Doc: doc, ExtID: r.ExternalID(doc), Score: score})
	}
	for i := range terms {
		if bd, ok := terms[i].it.(index.BlocksDecoded); ok {
			c.BlocksDecoded += bd.BlocksDecoded()
		}
	}
	return Result{Hits: top.Sorted(), Counters: c}
}
