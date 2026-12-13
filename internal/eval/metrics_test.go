package eval

import (
	"math"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/dataset"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// Graded example worked out by hand. Relevance: a=3, b=2, c=1.
// Ranking [b, x, a, c], k=3:
//
//	DCG  = 2/log2(2) + 0 + 3/log2(4)         = 2 + 1.5 = 3.5
//	IDCG = 3/log2(2) + 2/log2(3) + 1/log2(4) = 3 + 2/log2(3) + 0.5
func TestNDCGGradedHandComputed(t *testing.T) {
	rel := map[string]int{"a": 3, "b": 2, "c": 1}
	got, ok := NDCGAtK([]string{"b", "x", "a", "c"}, rel, 3)
	want := 3.5 / (3 + 2/math.Log2(3) + 0.5)
	if !ok || !near(got, want) {
		t.Fatalf("NDCG = %.15f, want %.15f", got, want)
	}
}

// Binary example: relevant a and b; ranking [a, x, b], k=10.
//
//	DCG = 1/log2(2) + 1/log2(4) = 1.5 ;  IDCG = 1 + 1/log2(3)
func TestNDCGBinaryHandComputed(t *testing.T) {
	rel := map[string]int{"a": 1, "b": 1}
	got, _ := NDCGAtK([]string{"a", "x", "b"}, rel, 10)
	if want := 1.5 / (1 + 1/math.Log2(3)); !near(got, want) {
		t.Fatalf("NDCG = %.15f, want %.15f", got, want)
	}
}

func TestNDCGBoundaries(t *testing.T) {
	rel := map[string]int{"a": 1, "b": 1}
	if got, _ := NDCGAtK([]string{"a", "b", "x"}, rel, 10); !near(got, 1) {
		t.Errorf("perfect ranking = %v, want 1", got)
	}
	if got, ok := NDCGAtK([]string{"x", "y", "z"}, rel, 10); !ok || got != 0 {
		t.Errorf("no relevant retrieved = %v %v, want 0 true", got, ok)
	}
	if _, ok := NDCGAtK([]string{"a"}, map[string]int{}, 10); ok {
		t.Error("query with no judgments must report ok=false")
	}
	if _, ok := NDCGAtK([]string{"a"}, map[string]int{"a": 0}, 10); ok {
		t.Error("label 0 is not relevant: ok must be false")
	}
	// A relevant document at rank 11 is outside the cutoff.
	ranked := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "a"}
	if got, _ := NDCGAtK(ranked, map[string]int{"a": 1}, 10); got != 0 {
		t.Errorf("hit beyond cutoff counted: %v", got)
	}
	if got, _ := NDCGAtK(ranked, map[string]int{"a": 1}, 11); got == 0 {
		t.Error("hit at rank 11 must count when k=11")
	}
}

func TestRecall(t *testing.T) {
	rel := map[string]int{"a": 1, "b": 1, "c": 1, "d": 1}
	if got, _ := RecallAtK([]string{"a", "x", "b"}, rel, 100); !near(got, 0.5) {
		t.Errorf("recall = %v, want 0.5", got)
	}
	if got, _ := RecallAtK([]string{"a", "x", "b"}, rel, 1); !near(got, 0.25) {
		t.Errorf("recall@1 = %v, want 0.25", got)
	}
	if got, _ := RecallAtK([]string{"a", "a", "a"}, rel, 100); !near(got, 0.25) {
		t.Errorf("repeated id counted more than once: %v", got)
	}
	if _, ok := RecallAtK(nil, map[string]int{}, 100); ok {
		t.Error("no judgments must report ok=false")
	}
}

func TestEvaluateAveragesAndSkips(t *testing.T) {
	queries := []dataset.Query{{ID: "q1", Text: "one"}, {ID: "q2", Text: "two"}, {ID: "q3", Text: "three"}}
	qrels := dataset.Qrels{"q1": {"a": 1}, "q2": {"b": 1}} // q3 has no judgments
	ranked := map[string][]string{
		"one":   {"a"},      // perfect: NDCG 1, recall 1
		"two":   {"x", "b"}, // relevant at rank 2: NDCG 1/log2(3), recall 1
		"three": {"a"},
	}
	s := Evaluate(queries, qrels, func(q string) []string { return ranked[q] })
	if s.NumQueries != 2 || s.Skipped != 1 {
		t.Fatalf("NumQueries=%d Skipped=%d, want 2 and 1", s.NumQueries, s.Skipped)
	}
	if want := (1 + 1/math.Log2(3)) / 2; !near(s.NDCG10, want) {
		t.Errorf("mean NDCG = %v, want %v", s.NDCG10, want)
	}
	if !near(s.Recall100, 1) {
		t.Errorf("mean recall = %v, want 1", s.Recall100)
	}
}
