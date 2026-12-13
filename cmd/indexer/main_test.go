package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

const mini = "../../testdata/mini"

func TestBuildStatsAndOverwriteProtection(t *testing.T) {
	root := t.TempDir()
	idx, out := filepath.Join(root, "index"), filepath.Join(root, "results")
	opts := analysis.Options{Identifiers: false, CamelCase: true}

	if err := build(mini, idx, 1<<20, opts, false, out); err != nil {
		t.Fatal(err)
	}
	m, err := index.ReadManifest(idx)
	if err != nil || len(m.Segments) != 1 {
		t.Fatalf("manifest %+v %v", m, err)
	}
	seg, err := index.OpenSegment(filepath.Join(idx, m.Segments[0]), true)
	if err != nil {
		t.Fatal(err)
	}
	if seg.NumDocs() != 3 || seg.Meta().Analyzer == nil || *seg.Meta().Analyzer != opts {
		t.Errorf("docs=%d analyzer=%+v", seg.NumDocs(), seg.Meta().Analyzer)
	}
	seg.Close()

	// A second build must refuse rather than add a duplicate segment...
	if err := build(mini, idx, 1<<20, opts, false, out); err == nil || !strings.Contains(err.Error(), "-replace") {
		t.Fatalf("second build: err = %v, want a refusal that mentions -replace", err)
	}
	// ...and -replace rebuilds it.
	if err := build(mini, idx, 1<<20, opts, true, out); err != nil {
		t.Fatal(err)
	}
	if m, _ := index.ReadManifest(idx); len(m.Segments) != 1 || m.Generation != 1 {
		t.Fatalf("after -replace: %+v", m)
	}

	// -stats works on the existing index and writes a report.
	if err := stats(idx, nil, out, 0, 0); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(out, "index_*.json")); len(files) < 2 {
		t.Errorf("expected reports in %s, found %v", out, files)
	}
}

// -replace must never delete a directory that is not an Atlas index.
func TestReplaceRefusesNonIndexDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "precious")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "thesis.txt"), []byte("do not delete"), 0o644)

	if err := prepareIndexDir(dir, true); err != nil {
		t.Fatalf("a directory without a manifest is simply used, not deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "thesis.txt")); err != nil {
		t.Fatalf("unrelated file was deleted: %v", err)
	}
}
