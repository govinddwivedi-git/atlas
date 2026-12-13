package main

import (
	"path/filepath"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

func TestPercentileNearestRank(t *testing.T) {
	s := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for _, c := range []struct {
		p    float64
		want float64
	}{{0.5, 5}, {0.9, 9}, {0.95, 10}, {0.99, 10}, {1, 10}, {0.1, 1}, {0.11, 2}} {
		if got := pct(s, c.p); got != c.want {
			t.Errorf("pct(%v) = %v, want %v", c.p, got, c.want)
		}
	}
	if pct(nil, 0.5) != 0 {
		t.Error("empty input")
	}
	if got := pct([]float64{7}, 0.99); got != 7 {
		t.Errorf("single element: %v", got)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]float64{3, 1, 2}); got != 2 {
		t.Errorf("odd: %v", got)
	}
	if got := median([]float64{4, 1, 2, 3}); got != 2.5 {
		t.Errorf("even: %v", got)
	}
}

func TestSummarizeDoesNotReorderInput(t *testing.T) {
	in := []float64{3, 1, 2}
	l := summarize(in)
	if in[0] != 3 || in[1] != 1 || in[2] != 2 {
		t.Errorf("input mutated: %v", in)
	}
	if l.P50US != 2 || l.MaxUS != 3 || l.MeanUS != 2 {
		t.Errorf("summary %+v", l)
	}
}

const mini = "../../testdata/mini"

func TestBuildOnMiniDataset(t *testing.T) {
	out := t.TempDir()
	if err := buildCmd([]string{"-beir", mini, "-reps", "2", "-work", t.TempDir(), "-out", out}); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(out, "bench_build_*.json")); len(files) != 1 {
		t.Fatalf("reports: %v", files)
	}
}

func TestQueryOnMiniDataset(t *testing.T) {
	ds, err := dataset.Load(mini)
	if err != nil {
		t.Fatal(err)
	}
	opts := analysis.Options{CamelCase: true}
	an := analysis.New(opts)
	idx := filepath.Join(t.TempDir(), "idx")
	_, err = index.Publish(idx, func(segDir string) error {
		b, err := index.NewBuilder(index.BuilderOptions{TempDir: t.TempDir(), Analyzer: &opts})
		if err != nil {
			return err
		}
		for _, d := range ds.Docs {
			if err := b.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
				return err
			}
		}
		_, err = b.Finish(segDir)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	// queryCmd fails if memory and disk results differ.
	if err := queryCmd([]string{"-beir", mini, "-index", idx, "-passes", "2", "-out", out}); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(out, "bench_query_*.json")); len(files) != 1 {
		t.Fatalf("reports: %v", files)
	}
}

// The per-query clock must be fine enough to time a query: far below the
// ~0.5 ms step of Go's default clock on Windows.
func TestPerQueryClockIsFineAndMonotonic(t *testing.T) {
	if res := clockResolutionNS(); res <= 0 || res > 50_000 {
		t.Fatalf("clock resolution %d ns", res)
	}
	prev := nowNS()
	for i := 0; i < 10000; i++ {
		n := nowNS()
		if n < prev {
			t.Fatalf("clock went backwards: %d -> %d", prev, n)
		}
		prev = n
	}
}
