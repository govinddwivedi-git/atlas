package dataset

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadMini(t *testing.T) {
	d, err := Load(filepath.Join("..", "..", "testdata", "mini"))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Docs) != 3 || d.Docs[0].ID != "d1" || d.Docs[0].Title != "Cell division" {
		t.Fatalf("docs = %+v", d.Docs)
	}
	if len(d.Queries) != 3 {
		t.Fatalf("queries = %+v", d.Queries)
	}
	wantTrain := Qrels{"q1": {"d1": 1, "d3": 1}}
	if !reflect.DeepEqual(d.Qrels["train"], wantTrain) {
		t.Fatalf("train qrels = %v", d.Qrels["train"])
	}
	// test.tsv uses CRLF line endings; they must not leak into IDs.
	if !reflect.DeepEqual(d.Qrels["test"], Qrels{"q2": {"d2": 1}}) {
		t.Fatalf("test qrels = %v", d.Qrels["test"])
	}
}

func TestQueriesForExcludesUnjudged(t *testing.T) {
	d, err := Load(filepath.Join("..", "..", "testdata", "mini"))
	if err != nil {
		t.Fatal(err)
	}
	for split, want := range map[string]string{"train": "q1", "test": "q2"} {
		qs, err := d.QueriesFor(split)
		if err != nil {
			t.Fatal(err)
		}
		if len(qs) != 1 || qs[0].ID != want {
			t.Errorf("%s: got %+v, want only %s (q3 has no judgments and must be excluded)", split, qs, want)
		}
	}
	if _, err := d.QueriesFor("nope"); err == nil {
		t.Error("unknown split should error")
	}
}

func TestLoadRejectsDanglingReferences(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, s string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("corpus.jsonl", `{"_id":"a","title":"t","text":"x"}`+"\n")
	write("queries.jsonl", `{"_id":"q","text":"x"}`+"\n")

	cases := map[string]string{
		"unknown doc":   "query-id\tcorpus-id\tscore\nq\tmissing\t1\n",
		"unknown query": "query-id\tcorpus-id\tscore\nmissing\ta\t1\n",
		"bad header":    "q\td\ts\nq\ta\t1\n",
		"non-int score": "query-id\tcorpus-id\tscore\nq\ta\t1abc\n",
		"wrong columns": "query-id\tcorpus-id\tscore\nq\ta\n",
	}
	for name, qrels := range cases {
		write("qrels/test.tsv", qrels)
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestLoadRejectsDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "corpus.jsonl"), []byte(`{"_id":"a","title":"","text":""}`+"\n"+`{"_id":"a","title":"","text":""}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "queries.jsonl"), []byte(`{"_id":"q","text":"x"}`+"\n"), 0o644)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v, want duplicate id error", err)
	}
}

// makeZip builds a zip with the given entry names, all containing "x".
func makeZip(t *testing.T, names ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("x"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestExtractOK(t *testing.T) {
	out := t.TempDir()
	if err := Extract(makeZip(t, "ds/", "ds/sub/a.txt", "ds/b.txt"), out); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"ds/sub/a.txt", "ds/b.txt"} {
		if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
}

// Zip-slip: an entry whose name climbs out of the destination must be
// rejected, and nothing may be written anywhere (not even the good entry).
func TestExtractRejectsZipSlip(t *testing.T) {
	evil := []string{
		"../evil.txt",
		"a/../../evil.txt",
		"/abs/evil.txt",
		`..\evil.txt`,
		`a\..\..\evil.txt`,
		`C:\evil.txt`,
		"C:evil.txt",
		"ok/../../evil.txt",
	}
	for _, name := range evil {
		root := t.TempDir()
		dest := filepath.Join(root, "dest")
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		err := Extract(makeZip(t, "good.txt", name), dest)
		if err == nil {
			t.Errorf("%q: expected rejection", name)
			continue
		}
		if _, statErr := os.Stat(filepath.Join(dest, "good.txt")); statErr == nil {
			t.Errorf("%q: validation must happen before any write, but good.txt was written", name)
		}
		if _, statErr := os.Stat(filepath.Join(root, "evil.txt")); statErr == nil {
			t.Errorf("%q: file escaped the destination", name)
		}
	}
}

func TestExtractRefusesToOverwrite(t *testing.T) {
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "a.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Extract(makeZip(t, "a.txt"), out); err == nil {
		t.Fatal("expected error when target exists")
	}
	b, _ := os.ReadFile(filepath.Join(out, "a.txt"))
	if string(b) != "original" {
		t.Fatalf("existing file was modified: %q", b)
	}
}

func TestDownloadChecksum(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f.bin")
	os.WriteFile(f, []byte("hello"), 0o644)
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" // sha256("hello")
	got, err := Download("http://unused.invalid/f", f, want)                        // file exists: no network access
	if err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := Download("http://unused.invalid/f", f, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
}

// TestLoadSciFact checks the real dataset against the counts verified by hand
// when the data was first inspected. It skips only when the (git-ignored)
// dataset is not downloaded; it never relaxes the expected numbers.
func TestLoadSciFact(t *testing.T) {
	dir := filepath.Join("..", "..", "data", "scifact")
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("dataset not downloaded (%v); run the fetch step first", err)
	}
	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Docs) != 5183 || len(d.Queries) != 1109 {
		t.Fatalf("docs=%d queries=%d, want 5183 and 1109", len(d.Docs), len(d.Queries))
	}
	train, _ := d.QueriesFor("train")
	test, _ := d.QueriesFor("test")
	if len(train) != 809 || len(test) != 300 {
		t.Fatalf("train=%d test=%d queries, want 809 and 300", len(train), len(test))
	}
	seen := map[string]bool{}
	for _, q := range train {
		seen[q.ID] = true
	}
	for _, q := range test {
		if seen[q.ID] {
			t.Fatalf("query %s is in both train and test", q.ID)
		}
	}
}
