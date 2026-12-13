package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		err := run("does-not-matter", "test", args[0], args[1], args[2], args[3], args[4], out)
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

	if err := run(mini, "train", "1.2", "0.75", "2", "true", "true", out); err != nil {
		t.Fatal(err)
	}
	if lines() != 0 {
		t.Fatal("a train run must not touch the ledger")
	}
	for want := 1; want <= 2; want++ {
		if err := run(mini, "test", "1.2", "0.75", "2", "true", "true", out); err != nil {
			t.Fatal(err)
		}
		if got := lines(); got != want {
			t.Fatalf("after %d test run(s) the ledger has %d lines", want, got)
		}
	}
}
