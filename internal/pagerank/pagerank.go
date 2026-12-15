// Package pagerank computes PageRank by power iteration.
//
// The score of a page is the probability that a random surfer is on it: with
// probability d (the damping factor) the surfer follows a random outgoing link
// of the current page, and with probability 1-d jumps to a uniformly random
// page. A page with no outgoing links (dangling) sends the surfer to a
// uniformly random page. Scores sum to 1.
//
// Duplicate links between the same two pages count once and links from a page
// to itself are ignored, so a page cannot raise its own rank.
package pagerank

import (
	"errors"
	"math"
	"sort"
)

// Options control the iteration.
type Options struct {
	Damping float64 // 0 < d < 1; 0 means 0.85
	Tol     float64 // stop when the L1 change is below this; 0 means 1e-12
	MaxIter int     // 0 means 200
}

// Compute returns the PageRank of nodes 0..n-1 for the directed edges
// (from, to). It also returns the number of iterations used.
func Compute(n int, edges [][2]int, o Options) ([]float64, int, error) {
	if n < 0 {
		return nil, 0, errors.New("pagerank: negative node count")
	}
	if n == 0 {
		return nil, 0, nil
	}
	d, tol, maxIter := o.Damping, o.Tol, o.MaxIter
	if d == 0 {
		d = 0.85
	}
	if d <= 0 || d >= 1 {
		return nil, 0, errors.New("pagerank: damping must be in (0,1)")
	}
	if tol == 0 {
		tol = 1e-12
	}
	if maxIter == 0 {
		maxIter = 200
	}
	// Out-links, deduplicated, no self loops.
	type e = [2]int
	clean := make([]e, 0, len(edges))
	for _, ed := range edges {
		if ed[0] < 0 || ed[0] >= n || ed[1] < 0 || ed[1] >= n {
			return nil, 0, errors.New("pagerank: edge endpoint out of range")
		}
		if ed[0] != ed[1] {
			clean = append(clean, ed)
		}
	}
	sort.Slice(clean, func(i, j int) bool {
		if clean[i][0] != clean[j][0] {
			return clean[i][0] < clean[j][0]
		}
		return clean[i][1] < clean[j][1]
	})
	uniq := clean[:0]
	for i, ed := range clean {
		if i == 0 || ed != clean[i-1] {
			uniq = append(uniq, ed)
		}
	}
	outDeg := make([]int, n)
	for _, ed := range uniq {
		outDeg[ed[0]]++
	}

	rank := make([]float64, n)
	next := make([]float64, n)
	for i := range rank {
		rank[i] = 1 / float64(n)
	}
	for it := 1; it <= maxIter; it++ {
		var dangling float64
		for i := 0; i < n; i++ {
			if outDeg[i] == 0 {
				dangling += rank[i]
			}
		}
		base := (1-d)/float64(n) + d*dangling/float64(n)
		for i := range next {
			next[i] = base
		}
		for _, ed := range uniq {
			next[ed[1]] += d * rank[ed[0]] / float64(outDeg[ed[0]])
		}
		var diff float64
		for i := range next {
			diff += math.Abs(next[i] - rank[i])
		}
		rank, next = next, rank
		if diff < tol {
			return rank, it, nil
		}
	}
	return rank, maxIter, nil
}
