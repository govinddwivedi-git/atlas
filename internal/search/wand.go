package search

import (
	"github.com/govinddwivedi-git/atlas/internal/index"
)

// Algorithm selects how a query is executed. All three return exactly the same
// hits with bit-identical scores; they differ only in how much work they do.
type Algorithm int

const (
	AlgoExhaustive Algorithm = iota
	AlgoWAND
	AlgoBlockMaxWAND
)

func (a Algorithm) String() string {
	switch a {
	case AlgoExhaustive:
		return "exhaustive"
	case AlgoWAND:
		return "wand"
	case AlgoBlockMaxWAND:
		return "block-max-wand"
	}
	return "unknown"
}

// Run executes q with the chosen algorithm.
func Run(algo Algorithm, r index.Reader, st Stats, p Params, q Query, k int) Result {
	switch algo {
	case AlgoWAND:
		return wand(r, st, p, q, k, false)
	case AlgoBlockMaxWAND:
		return wand(r, st, p, q, k, true)
	}
	return ExhaustiveQuery(r, st, p, q, k)
}

// wandTerm is one postings list with its scorer and whole-list score bound.
type wandTerm struct {
	key    index.TermKey
	it     index.BlockMaxIterator
	scorer TermScorer
	ub     float64
}

// wand is WAND (Broder et al.) and, with blockMax, Block-Max WAND (Ding and
// Suel), over document-at-a-time iterators.
//
// The idea: once k hits are held, the k-th best score is a threshold theta that
// a new document must reach. Sort the lists by their current document. The
// first list whose prefix sum of upper bounds reaches theta defines a pivot
// document: no document before it can possibly score theta, because only the
// lists before the pivot can contain it, and even their best case is below
// theta. So those lists jump straight to the pivot. If the lists up to the
// pivot already sit on it, the document is scored for real.
//
// Block-Max WAND replaces the whole-list bound with the bound of the single
// block each list is in at the pivot, which is far tighter, and when even that
// is below theta it skips ahead to the end of the nearest block.
//
// Exactness. A document is skipped only when an upper bound on its score is
// strictly below theta. Equal scores are ranked by external ID, so a document
// that merely ties the k-th best can still enter the result, which is why
// "reaches theta" (>=) is the test to keep a candidate. Scores themselves are
// computed exactly as in ExhaustiveQuery: the same TermScorer.Score, summed in
// (field, term) order over the lists positioned on the document.
func wand(r index.Reader, st Stats, p Params, q Query, k int, blockMax bool) Result {
	if k <= 0 {
		return Result{}
	}
	keys := append([]index.TermKey(nil), q.Keys...)
	sortKeys(keys)
	filter := q.filter()

	var terms []wandTerm
	for i, key := range keys {
		if i > 0 && key == keys[i-1] {
			continue
		}
		if st.DF[key] == 0 {
			continue
		}
		it, ok := r.Postings(key).(index.BlockMaxIterator)
		if !ok {
			// A reader without block bounds cannot be pruned; stay correct.
			return ExhaustiveQuery(r, st, p, q, k)
		}
		sc := NewTermScorer(p, st, key)
		maxTF, minLen := it.ListBounds()
		terms = append(terms, wandTerm{key: key, it: it, scorer: sc, ub: sc.UpperBound(maxTF, minLen)})
	}

	var c Counters
	top := NewTopK(k)
	n := len(terms)
	order := make([]int, n) // indexes into terms, sorted by current doc
	for i := range order {
		order[i] = i
	}
	doc := func(i int) index.DocID { return terms[order[i]].it.DocID() }

	for {
		// Insertion sort: n is small and the order changes little per step.
		for i := 1; i < n; i++ {
			for j := i; j > 0 && doc(j-1) > doc(j); j-- {
				order[j-1], order[j] = order[j], order[j-1]
			}
		}
		live := n
		for live > 0 && doc(live-1) == index.NoMoreDocs {
			live--
		}
		if live == 0 {
			break
		}

		theta, full := top.Threshold()

		// Pivot: first list whose prefix sum of bounds reaches theta.
		pivotIdx := -1
		var acc float64
		for i := 0; i < live; i++ {
			acc += terms[order[i]].ub
			if !full || acc >= theta {
				pivotIdx = i
				break
			}
		}
		if pivotIdx < 0 {
			break // even all lists together cannot reach theta
		}
		pivot := doc(pivotIdx)
		for pivotIdx+1 < live && doc(pivotIdx+1) == pivot {
			pivotIdx++
		}

		if blockMax && full {
			var bsum float64
			minLast := index.NoMoreDocs
			for i := 0; i <= pivotIdx; i++ {
				t := &terms[order[i]]
				last, tf, ln := t.it.ShallowAdvance(pivot)
				if last == index.NoMoreDocs {
					continue
				}
				bsum += t.scorer.UpperBound(tf, ln)
				minLast = min(minLast, last)
			}
			if bsum < theta {
				// No document in [pivot, next) can reach theta: the lists up to the
				// pivot are all inside the blocks just measured until minLast, and
				// the lists after it do not start before their current document.
				c.BlockMaxSkips++
				next := minLast + 1
				if minLast == index.NoMoreDocs {
					next = pivot + 1
				}
				if pivotIdx+1 < live {
					next = min(next, doc(pivotIdx+1))
				}
				next = max(next, pivot+1)
				advanceBest(terms, order[:pivotIdx+1], next)
				continue
			}
		}

		if doc(0) != pivot {
			// Lists before the pivot's document cannot start a qualifying
			// document earlier than the pivot: move one of them there.
			advanceBest(terms, order[:pivotIdx+1], pivot)
			continue
		}

		// Every list that contains the pivot sits on it: evaluate it.
		if filter != nil && !filter.Match(pivot) {
			c.FilterRejected++
		} else {
			var score float64
			for i := range terms { // (field, term) order, as in the exhaustive search
				t := &terms[i]
				if t.it.DocID() == pivot {
					score += t.scorer.Score(t.it.Freq(), r.DocLen(t.key.Field, pivot))
					c.PostingsScored++
				}
			}
			c.DocsScored++
			top.Push(Hit{Doc: pivot, ExtID: r.ExternalID(pivot), Score: score})
		}
		for i := range terms {
			if terms[i].it.DocID() == pivot {
				terms[i].it.Next()
			}
		}
	}

	for i := range terms {
		if bd, ok := terms[i].it.(index.BlocksDecoded); ok {
			c.BlocksDecoded += bd.BlocksDecoded()
		}
	}
	return Result{Hits: top.Sorted(), Counters: c}
}

// advanceBest moves the list with the largest bound (among those listed in idx
// whose current document is before target) to target. Moving the list that
// contributes most skips the most postings. At least one such list exists.
func advanceBest(terms []wandTerm, idx []int, target index.DocID) {
	best := -1
	for _, i := range idx {
		if terms[i].it.DocID() >= target {
			continue
		}
		if best < 0 || terms[i].ub > terms[best].ub {
			best = i
		}
	}
	terms[best].it.Advance(target)
}
