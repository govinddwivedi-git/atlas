package runinfo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reports written in the same second must all survive.
func TestWriteReportNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		p, err := WriteReport(dir, "x", map[string]int{"i": i})
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("path %s returned twice", p)
		}
		seen[p] = true
	}
	files, _ := filepath.Glob(filepath.Join(dir, "x_*.json"))
	if len(files) != 5 {
		t.Fatalf("%d files, want 5", len(files))
	}
	for p := range seen { // each file holds its own content
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), `"i"`) {
			t.Errorf("%s: %s", p, b)
		}
	}
}

func TestCollectFillsTheFields(t *testing.T) {
	i := Collect()
	if i.PowerSource != "ac" && i.PowerSource != "battery" && i.PowerSource != "unknown" {
		t.Fatalf("power source %q", i.PowerSource)
	}
	if i.GoVersion == "" || i.GOOS == "" || i.NumCPU < 1 || i.CPUModel == "" || i.GitCommit == "" || i.Time == "" {
		t.Fatalf("%+v", i)
	}
}

func TestClassifyPower(t *testing.T) {
	for in, want := range map[string]string{
		"none": "ac", "": "unknown", "1": "battery", "1\r\n": "battery", "2": "ac", "3": "ac", "4": "battery", "5": "battery",
		"6": "ac", "9": "ac", "10": "unknown", "x": "unknown",
	} {
		if got := classifyPower(in); got != want {
			t.Errorf("classifyPower(%q) = %q, want %q", in, got, want)
		}
	}
}
