package search

import (
	"container/heap"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/index"
)

// Hit is one ranked result.
type Hit struct {
	Doc   index.DocID
	ExtID string
	Score float64
}

// Better reports whether a ranks above b: higher score first, and for equal
// scores the smaller external ID first. This total order is what makes
// results deterministic, so different algorithms (and different shard
// layouts) return exactly the same list.
func Better(a, b Hit) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.ExtID < b.ExtID
}

// TopK keeps the k best hits seen so far in a min-heap whose root is the
// worst of them, so a new hit needs only one comparison with the root.
type TopK struct {
	k int
	h hitHeap
}

// NewTopK returns a collector for the best k hits. k <= 0 collects nothing.
func NewTopK(k int) *TopK { return &TopK{k: k} }

// Push offers a hit and reports whether it was kept.
func (t *TopK) Push(h Hit) bool {
	if t.k <= 0 {
		return false
	}
	if len(t.h) < t.k {
		heap.Push(&t.h, h)
		return true
	}
	if Better(h, t.h[0]) {
		t.h[0] = h
		heap.Fix(&t.h, 0)
		return true
	}
	return false
}

// Threshold returns the score a hit must reach to matter: the k-th best score
// so far, and whether k hits have been collected. (Used by WAND later: while
// the heap is not full every document still counts.)
func (t *TopK) Threshold() (score float64, full bool) {
	if t.k <= 0 || len(t.h) < t.k {
		return 0, false
	}
	return t.h[0].Score, true
}

// Sorted returns the collected hits, best first.
func (t *TopK) Sorted() []Hit {
	out := append([]Hit(nil), t.h...)
	sort.Slice(out, func(i, j int) bool { return Better(out[i], out[j]) })
	return out
}

// hitHeap is a heap.Interface with the worst hit at the root.
type hitHeap []Hit

func (h hitHeap) Len() int           { return len(h) }
func (h hitHeap) Less(i, j int) bool { return Better(h[j], h[i]) }
func (h hitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *hitHeap) Push(x any)        { *h = append(*h, x.(Hit)) }
func (h *hitHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
