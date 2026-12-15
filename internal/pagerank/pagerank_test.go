package pagerank

import (
	"math"
	"math/rand"
	"testing"
)

func sum(x []float64) (s float64) {
	for _, v := range x {
		s += v
	}
	return
}

// Hand-solved: 0 -> 1, 0 -> 2, 1 -> 2, 2 -> 0 with d = 0.85.
//
//	r0 = 0.05 + 0.85 r2
//	r1 = 0.05 + 0.425 r0
//	r2 = 0.05 + 0.425 r0 + 0.85 r1
//
// Substituting: r1 = 0.05 + 0.425 r0 and r2 = 0.0925 + 0.78625 r0, so
// r0 = 0.128625 / 0.3316875 = 0.38779, r1 = 0.21481, r2 = 0.39740 (to 5 places).
func TestHandComputedThreeNodes(t *testing.T) {
	r, _, err := Compute(3, [][2]int{{0, 1}, {0, 2}, {1, 2}, {2, 0}}, Options{Damping: 0.85, Tol: 1e-14})
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0.38779, 0.21481, 0.39740}
	for i := range want {
		if math.Abs(r[i]-want[i]) > 1e-5 {
			t.Errorf("rank[%d] = %.6f, want %.5f", i, r[i], want[i])
		}
	}
	if math.Abs(sum(r)-1) > 1e-12 {
		t.Errorf("sum %v", sum(r))
	}
}

// Solve (I - d*M) r = (1-d)/n by Gaussian elimination, with dangling nodes
// spread uniformly, and compare with the iteration on random graphs.
func denseSolve(n int, edges [][2]int, d float64) []float64 {
	adj := make([][]bool, n)
	for i := range adj {
		adj[i] = make([]bool, n)
	}
	for _, e := range edges {
		if e[0] != e[1] {
			adj[e[0]][e[1]] = true
		}
	}
	m := make([][]float64, n) // column-stochastic transition matrix
	for i := range m {
		m[i] = make([]float64, n)
	}
	for j := 0; j < n; j++ {
		deg := 0
		for i := 0; i < n; i++ {
			if adj[j][i] {
				deg++
			}
		}
		for i := 0; i < n; i++ {
			if deg == 0 {
				m[i][j] = 1 / float64(n)
			} else if adj[j][i] {
				m[i][j] = 1 / float64(deg)
			}
		}
	}
	a := make([][]float64, n)
	for i := range a {
		a[i] = make([]float64, n+1)
		for j := 0; j < n; j++ {
			a[i][j] = -d * m[i][j]
		}
		a[i][i]++
		a[i][n] = (1 - d) / float64(n)
	}
	for c := 0; c < n; c++ {
		p := c
		for r := c + 1; r < n; r++ {
			if math.Abs(a[r][c]) > math.Abs(a[p][c]) {
				p = r
			}
		}
		a[c], a[p] = a[p], a[c]
		for r := 0; r < n; r++ {
			if r != c {
				f := a[r][c] / a[c][c]
				for k := c; k <= n; k++ {
					a[r][k] -= f * a[c][k]
				}
			}
		}
	}
	x := make([]float64, n)
	for i := range x {
		x[i] = a[i][n] / a[i][i]
	}
	return x
}

func TestMatchesDenseSolve(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for trial := 0; trial < 60; trial++ {
		n := 1 + rng.Intn(25)
		var edges [][2]int
		for i := rng.Intn(4 * n); i > 0; i-- {
			edges = append(edges, [2]int{rng.Intn(n), rng.Intn(n)}) // duplicates and self loops included
		}
		d := []float64{0.5, 0.85, 0.99}[rng.Intn(3)]
		got, _, err := Compute(n, edges, Options{Damping: d, Tol: 1e-14, MaxIter: 5000})
		if err != nil {
			t.Fatal(err)
		}
		want := denseSolve(n, edges, d)
		for i := range want {
			if math.Abs(got[i]-want[i]) > 1e-9 {
				t.Fatalf("trial %d n=%d d=%v node %d: %.12f vs %.12f", trial, n, d, i, got[i], want[i])
			}
		}
		if math.Abs(sum(got)-1) > 1e-9 {
			t.Fatalf("trial %d: sum %v", trial, sum(got))
		}
	}
}

func TestSpecialShapes(t *testing.T) {
	// A symmetric cycle is uniform.
	r, _, _ := Compute(5, [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 0}}, Options{})
	for i, v := range r {
		if math.Abs(v-0.2) > 1e-9 {
			t.Errorf("cycle node %d: %v", i, v)
		}
	}
	// No edges: all dangling, uniform.
	r, _, _ = Compute(4, nil, Options{})
	for _, v := range r {
		if math.Abs(v-0.25) > 1e-12 {
			t.Errorf("no edges: %v", v)
		}
	}
	// A page cannot raise its own rank with self loops or repeated links.
	a, _, _ := Compute(3, [][2]int{{0, 1}, {1, 2}, {2, 0}}, Options{})
	b, _, _ := Compute(3, [][2]int{{0, 1}, {0, 1}, {0, 1}, {1, 2}, {1, 1}, {2, 0}, {2, 2}}, Options{})
	for i := range a {
		if math.Abs(a[i]-b[i]) > 1e-12 {
			t.Errorf("self loops/duplicates changed node %d: %v vs %v", i, a[i], b[i])
		}
	}
	// A page everyone links to ranks highest (star).
	var star [][2]int
	for i := 1; i < 10; i++ {
		star = append(star, [2]int{i, 0})
	}
	r, _, _ = Compute(10, star, Options{})
	for i := 1; i < 10; i++ {
		if r[0] <= r[i] {
			t.Errorf("hub %v not above spoke %v", r[0], r[i])
		}
	}
}

func TestErrors(t *testing.T) {
	if _, _, err := Compute(2, [][2]int{{0, 2}}, Options{}); err == nil {
		t.Error("out-of-range edge accepted")
	}
	if _, _, err := Compute(2, nil, Options{Damping: 1}); err == nil {
		t.Error("damping 1 accepted")
	}
	if r, _, err := Compute(0, nil, Options{}); err != nil || r != nil {
		t.Errorf("empty graph: %v %v", r, err)
	}
}
