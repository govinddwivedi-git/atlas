package suggest

import (
	"container/heap"
	"sort"
	"strings"
)

// Entry is something that can be suggested while typing, with a weight that
// ranks it (a frequency, a popularity score).
type Entry struct {
	Text   string
	Weight float64
}

// Completer answers prefix queries over a fixed set of entries. Entries are
// kept sorted by their lowercase text, so all completions of a prefix form one
// contiguous range found by binary search; the best n of that range are picked
// with a bounded heap.
type Completer struct {
	keys    []string // lowercase, sorted
	entries []Entry  // parallel to keys
}

// NewCompleter builds a completer. If the same text (case-insensitively)
// occurs more than once the heaviest entry wins.
func NewCompleter(entries []Entry) *Completer {
	best := map[string]Entry{}
	for _, e := range entries {
		k := strings.ToLower(strings.TrimSpace(e.Text))
		if k == "" {
			continue
		}
		if old, ok := best[k]; !ok || e.Weight > old.Weight {
			best[k] = e
		}
	}
	c := &Completer{}
	for k := range best {
		c.keys = append(c.keys, k)
	}
	sort.Strings(c.keys)
	for _, k := range c.keys {
		c.entries = append(c.entries, best[k])
	}
	return c
}

// Len is the number of distinct entries.
func (c *Completer) Len() int { return len(c.keys) }

// Complete returns up to n entries whose text starts with prefix
// (case-insensitively), heaviest first, ties alphabetical. An empty prefix
// matches everything.
func (c *Completer) Complete(prefix string, n int) []Entry {
	if n <= 0 {
		return nil
	}
	p := strings.ToLower(strings.TrimLeft(prefix, " "))
	lo := sort.SearchStrings(c.keys, p)
	h := &entryHeap{}
	for i := lo; i < len(c.keys) && strings.HasPrefix(c.keys[i], p); i++ {
		e := c.entries[i]
		if h.Len() < n {
			heap.Push(h, e)
		} else if better(e, (*h)[0]) {
			(*h)[0] = e
			heap.Fix(h, 0)
		}
	}
	out := make([]Entry, h.Len())
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = heap.Pop(h).(Entry)
	}
	return out
}

// better reports whether a ranks above b.
func better(a, b Entry) bool {
	if a.Weight != b.Weight {
		return a.Weight > b.Weight
	}
	return strings.ToLower(a.Text) < strings.ToLower(b.Text)
}

// entryHeap keeps the worst of the kept entries at the root.
type entryHeap []Entry

func (h entryHeap) Len() int           { return len(h) }
func (h entryHeap) Less(i, j int) bool { return better(h[j], h[i]) }
func (h entryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *entryHeap) Push(x any)        { *h = append(*h, x.(Entry)) }
func (h *entryHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
