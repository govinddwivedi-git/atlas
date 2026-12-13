package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

const mini = "../../testdata/mini"

func TestParseConfigsCartesianProduct(t *testing.T) {
	cs, err := parseConfigs("1.2,1.5", "0.75", "0,2", "true,false", "true")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2*1*2*2*1 {
		t.Fatalf("got %d configs, want 8", len(cs))
	}
	if _, err := parseConfigs("x", "0.75", "2", "true", "true"); err == nil {
		t.Fatal("bad float accepted")
	}
	if _, err := parseConfigs("1.2", "0.75", "2", "maybe", "true"); err == nil {
		t.Fatal("bad bool accepted")
	}
}

// Tuning on the test split must be impossible: a grid is refused before any
// data is even loaded.
func TestTestSplitRefusesGrid(t *testing.T) {
	out := t.TempDir()
	for _, args := range [][5]string{
		{"1.2,1.5", "0.75", "2", "true", "true"},
		{"1.2", "0.75", "1,2", "true", "true"},
		{"1.2", "0.75", "2", "true,false", "true"},
	} {
		err := run("does-not-matter", "test", args[0], args[1], args[2], args[3], args[4], "", out)
		if err == nil || !strings.Contains(err.Error(), "exactly one configuration") {
			t.Errorf("args %v: err = %v, want refusal", args, err)
		}
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("refused run wrote files: %v", entries)
	}
}

// Every test-split run is appended to the ledger; train runs are not.
func TestTestRunsAreLedgered(t *testing.T) {
	out := t.TempDir()
	ledger := filepath.Join(out, "test_ledger.jsonl")
	lines := func() int {
		b, err := os.ReadFile(ledger)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "\n")
	}

	if err := run(mini, "train", "1.2", "0.75", "2", "true", "true", "", out); err != nil {
		t.Fatal(err)
	}
	if lines() != 0 {
		t.Fatal("a train run must not touch the ledger")
	}
	for want := 1; want <= 2; want++ {
		if err := run(mini, "test", "1.2", "0.75", "2", "true", "true", "", out); err != nil {
			t.Fatal(err)
		}
		if got := lines(); got != want {
			t.Fatalf("after %d test run(s) the ledger has %d lines", want, got)
		}
	}
}

// buildMiniIndex writes an on-disk index of the mini dataset.
func buildMiniIndex(t *testing.T, opts *analysis.Options, record bool) string {
	t.Helper()
	ds, err := dataset.Load(mini)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "idx")
	an := analysis.New(*opts)
	_, err = index.Publish(dir, func(segDir string) error {
		bo := index.BuilderOptions{TempDir: t.TempDir()}
		if record {
			bo.Analyzer = opts
		}
		b, err := index.NewBuilder(bo)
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
	return dir
}

func readReport(t *testing.T, out string) Report {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(out, "train_*.json"))
	if len(files) != 1 {
		t.Fatalf("want one train report in %s, got %v", out, files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// Querying the on-disk index must give the same per-query scores as building
// the same index in memory, and the report must say which index it read.
func TestEvalOnDiskIndexMatchesMemory(t *testing.T) {
	opts := &analysis.Options{Identifiers: false, CamelCase: true}
	idx := buildMiniIndex(t, opts, true)

	memOut, diskOut := t.TempDir(), t.TempDir()
	if err := run(mini, "train", "1.2", "0.75", "0.3", "false", "true", "", memOut); err != nil {
		t.Fatal(err)
	}
	// The identifiers/camel arguments here are the ones main would pass by
	// default; the index must override them.
	if err := run(mini, "train", "1.2", "0.75", "0.3", "true", "false", idx, diskOut); err != nil {
		t.Fatal(err)
	}
	mem, disk := readReport(t, memOut), readReport(t, diskOut)
	if len(disk.Runs) != 1 {
		t.Fatalf("disk report has %d runs, want the grid collapsed to 1", len(disk.Runs))
	}
	if got := disk.Runs[0].Config; got.Identifiers || !got.CamelCase {
		t.Errorf("config %+v does not carry the index's analyzer", got)
	}
	if !reflect.DeepEqual(mem.Runs[0].PerQuery, disk.Runs[0].PerQuery) {
		t.Errorf("per-query scores differ:\nmem  %+v\ndisk %+v", mem.Runs[0].PerQuery, disk.Runs[0].PerQuery)
	}
	if disk.Meta.IndexDir == "" || disk.Meta.IndexSegment == "" || len(disk.Meta.IndexFileSHA256) == 0 {
		t.Errorf("report does not identify the index: %+v", disk.Meta)
	}
	if mem.Meta.IndexDir != "" {
		t.Error("in-memory report claims an index dir")
	}
}

func TestEvalIndexErrors(t *testing.T) {
	out := t.TempDir()
	if err := run(mini, "train", "1.2", "0.75", "0.3", "false", "true", t.TempDir(), out); err == nil {
		t.Error("empty index directory accepted")
	}
	// Analyzer not recorded in the segment -> refuse rather than guess.
	unrecorded := buildMiniIndex(t, &analysis.Options{CamelCase: true}, false)
	if err := run(mini, "train", "1.2", "0.75", "0.3", "false", "true", unrecorded, out); err == nil || !strings.Contains(err.Error(), "analyzer") {
		t.Errorf("segment without analyzer: err = %v", err)
	}
	// Built from other data -> refuse (mini has 3 docs; drop one).
	ds, _ := dataset.Load(mini)
	an := analysis.New(analysis.Options{CamelCase: true})
	other := filepath.Join(t.TempDir(), "idx")
	_, err := index.Publish(other, func(segDir string) error {
		b, err := index.NewBuilder(index.BuilderOptions{TempDir: t.TempDir(), Analyzer: &analysis.Options{CamelCase: true}})
		if err != nil {
			return err
		}
		d := ds.Docs[0]
		if err := b.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			return err
		}
		_, err = b.Finish(segDir)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = run(mini, "train", "1.2", "0.75", "0.3", "false", "true", other, out)
	if err == nil || !strings.Contains(err.Error(), "different data") {
		t.Errorf("mismatched index: err = %v", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("refused runs wrote files: %v", entries)
	}
}

// A test-split run against an index is still ledgered.
func TestEvalIndexTestRunLedgered(t *testing.T) {
	idx := buildMiniIndex(t, &analysis.Options{CamelCase: true}, true)
	out := t.TempDir()
	if err := run(mini, "test", "1.2", "0.75", "0.3", "false", "true", idx, out); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(out, "test_ledger.jsonl"))
	if err != nil || strings.Count(string(b), "\n") != 1 {
		t.Fatalf("ledger: %q, %v", b, err)
	}
}
