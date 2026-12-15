package site

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/crawl"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

func page(title, body string, links ...string) string {
	var a strings.Builder
	for _, l := range links {
		fmt.Fprintf(&a, `<a href="%s">link</a> `, l)
	}
	return fmt.Sprintf("<html><head><title>%s</title></head><body><p>%s</p>%s</body></html>", title, body, a.String())
}

const goText = "Go is a compiled language with goroutines and channels for concurrency. The garbage collector runs concurrently with the program. " +
	"Packages compile quickly and the standard library covers networking and text processing."
const pyText = "Python is an interpreted language with dynamic typing. The interpreter manages memory with reference counting and a cycle detector. " +
	"Comprehensions make loops concise and the standard library includes many modules."
const rustText = "Rust guarantees memory safety without a garbage collector by using ownership and borrowing. " +
	"Cargo builds packages and traits describe shared behaviour across types."

func testServer(t *testing.T) *httptest.Server {
	pages := map[string]string{
		"/":               page("Atlas test home", "Welcome to the language documentation site.", "/go", "/python", "/rust", "/copy-of-go", "/hub", "/tutorial-light", "/tutorial-heavy"),
		"/go":             page("Go <script>alert(1)</script> language", goText, "/hub"),
		"/python":         page("Python language", pyText, "/hub"),
		"/rust":           page("Rust language", rustText, "/hub"),
		"/copy-of-go":     page("Go <script>alert(1)</script> language", goText, "/hub"),
		"/hub":            page("Documentation hub", "All documentation lives here. A tutorial is linked below.", "/go", "/python", "/rust"),
		"/tutorial-light": page("Light page", "A short mention of a tutorial among many unrelated words about weather and rivers and mountains and valleys and forests and oceans."+strings.Repeat(" filler", 20), "/hub"),
		"/tutorial-heavy": page("Heavy page", "tutorial tutorial tutorial tutorial tutorial about tutorial things"),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "User-agent: *\nAllow: /\n") })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, body)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func crawlInto(t *testing.T, srv *httptest.Server, dir string) *Recorder {
	t.Helper()
	rec, err := NewRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := crawl.Run(ctx, crawl.Config{Seeds: []string{srv.URL + "/"}, AllowedHosts: []string{host}, UserAgent: "AtlasTest/1.0",
		MaxDepth: 3, Workers: 4, OnPage: rec.OnPage}); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	return rec
}

func buildAndOpen(t *testing.T, opts Options) (*Site, string, *Recorder) {
	srv := testServer(t)
	dir := filepath.Join(t.TempDir(), "site")
	rec := crawlInto(t, srv, dir)
	if _, err := Build(dir, analysis.DefaultOptions, 0); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, srv.URL, rec
}

func urls(r Response) []string {
	var u []string
	for _, h := range r.Hits {
		u = append(u, h.URL)
	}
	return u
}

func TestPipelineEndToEnd(t *testing.T) {
	s, base, rec := buildAndOpen(t, DefaultOptions)
	// 8 pages crawled; /copy-of-go duplicates /go and is not stored.
	if rec.Stats.Stored != 7 || rec.Stats.Duplicates != 1 || s.NumDocs() != 7 {
		t.Fatalf("recorder %+v, docs %d", rec.Stats, s.NumDocs())
	}

	r, err := s.Search("goroutines channels", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Hits) == 0 || r.Hits[0].URL != base+"/go" {
		t.Fatalf("goroutines: %v", urls(r))
	}
	for _, h := range r.Hits {
		if strings.HasSuffix(h.URL, "copy-of-go") {
			t.Error("duplicate page indexed")
		}
	}
	// Title is kept as plain text (escaping is the page's job), snippet marks the match.
	if !strings.Contains(r.Hits[0].Title, "<script>") {
		t.Errorf("title %q", r.Hits[0].Title)
	}
	var marked []string
	for _, p := range r.Hits[0].Snippet {
		if p.Match {
			marked = append(marked, strings.TrimSpace(p.Text))
		}
	}
	if len(marked) == 0 || !strings.Contains(strings.Join(marked, " "), "goroutines") {
		t.Errorf("snippet %+v", r.Hits[0].Snippet)
	}

	// Phrase: "garbage collector" is in Go and Rust; "collector garbage" in none.
	r, _ = s.Search(`"garbage collector"`, 10)
	got := strings.Join(urls(r), ",")
	if !strings.Contains(got, base+"/go") || !strings.Contains(got, base+"/rust") || len(r.Hits) != 2 {
		t.Errorf("phrase: %v", urls(r))
	}
	if r, _ = s.Search(`"collector garbage"`, 10); len(r.Hits) != 0 {
		t.Errorf("reversed phrase matched %v", urls(r))
	}

	// Spelling.
	r, _ = s.Search("goroutnes", 5)
	if r.DidYouMean != "goroutines" {
		t.Errorf("did you mean %q", r.DidYouMean)
	}
	if r, _ = s.Search("goroutines", 5); r.DidYouMean != "" {
		t.Errorf("correct word flagged: %q", r.DidYouMean)
	}

	// Autocomplete.
	if sg := s.Suggest("gorou", 5); len(sg) == 0 || sg[0] != "goroutines" {
		t.Errorf("suggest gorou: %v", sg)
	}
	if sg := s.Suggest("python lan", 5); len(sg) == 0 || !strings.HasPrefix(strings.ToLower(sg[0]), "python lan") {
		t.Errorf("suggest multiword: %v", sg)
	}
	if sg := s.Suggest("Doc", 5); len(sg) == 0 || sg[0] != "Documentation hub" {
		t.Errorf("title completion: %v", sg)
	}

	// Edge inputs.
	for _, q := range []string{"", "   ", `""`, "the of"} {
		if r, err := s.Search(q, 5); err != nil || len(r.Hits) != 0 {
			t.Errorf("%q: %v %v", q, r.Hits, err)
		}
	}
	if r, _ := s.Search("goroutines", 0); len(r.Hits) != 0 {
		t.Error("k=0")
	}
}

func TestPageRankFromCrawledLinks(t *testing.T) {
	// Every page links to /hub, so it has the highest PageRank, and the
	// duplicate's links are credited to the kept page.
	s, base, _ := buildAndOpen(t, Options{Params: DefaultOptions.Params, Algorithm: DefaultOptions.Algorithm, SnippetWords: 20})
	r, _ := s.Search("documentation", 5)
	if len(r.Hits) == 0 || r.Hits[0].URL != base+"/hub" {
		t.Fatalf("hub: %v", urls(r))
	}
	var hubPR, maxOther float64
	for _, d := range []string{"/go", "/python", "/rust", "/tutorial-light", "/tutorial-heavy", "/"} {
		rr, _ := s.Search("language tutorial documentation welcome", 20)
		for _, h := range rr.Hits {
			if h.URL == base+d {
				maxOther = math.Max(maxOther, h.PageRank)
			}
			if h.URL == base+"/hub" {
				hubPR = h.PageRank
			}
		}
	}
	if hubPR <= maxOther {
		t.Errorf("hub PageRank %v not above others %v", hubPR, maxOther)
	}
}

func TestPageRankPriorChangesOrderAsConfigured(t *testing.T) {
	// "tutorial": the heavy page has the higher BM25; the hub the higher PageRank.
	plain, base, _ := buildAndOpen(t, Options{Params: DefaultOptions.Params, Algorithm: DefaultOptions.Algorithm, SnippetWords: 20})
	r, _ := plain.Search("tutorial", 5)
	if r.Hits[0].URL != base+"/tutorial-heavy" {
		t.Fatalf("pure BM25 order: %v", urls(r))
	}
	for _, h := range r.Hits {
		if h.Score != h.BM25 {
			t.Errorf("weight 0 must leave the score alone: %+v", h)
		}
	}
	strong, base2, _ := buildAndOpen(t, Options{Params: DefaultOptions.Params, Algorithm: DefaultOptions.Algorithm, PageRankWeight: 50, Rerank: 100, SnippetWords: 20})
	r, _ = strong.Search("tutorial", 5)
	if r.Hits[0].URL != base2+"/hub" {
		t.Fatalf("with a strong PageRank prior: %v", urls(r))
	}
	for _, h := range r.Hits {
		if h.Score < h.BM25 {
			t.Errorf("prior must not lower a score: %+v", h)
		}
	}
}

func TestAllAlgorithmsServeTheSameResults(t *testing.T) {
	srv := testServer(t)
	dir := filepath.Join(t.TempDir(), "site")
	crawlInto(t, srv, dir)
	if _, err := Build(dir, analysis.DefaultOptions, 0); err != nil {
		t.Fatal(err)
	}
	var ref []Hit
	for i, algo := range []search.Algorithm{search.AlgoExhaustive, search.AlgoWAND, search.AlgoBlockMaxWAND} {
		o := DefaultOptions
		o.Algorithm = algo
		s, err := Open(dir, o)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := s.Search("language collector tutorial", 10)
		s.Close()
		if i == 0 {
			ref = r.Hits
			continue
		}
		if len(r.Hits) != len(ref) {
			t.Fatalf("algo %d: %d hits vs %d", i, len(r.Hits), len(ref))
		}
		for j := range ref {
			if r.Hits[j].URL != ref[j].URL || r.Hits[j].Score != ref[j].Score {
				t.Fatalf("algo %d rank %d: %+v vs %+v", i, j, r.Hits[j], ref[j])
			}
		}
	}
}

func TestRecorderRefusesExistingStoreAndOpenRejectsMismatch(t *testing.T) {
	srv := testServer(t)
	dir := filepath.Join(t.TempDir(), "site")
	crawlInto(t, srv, dir)
	if _, err := NewRecorder(dir); err == nil {
		t.Error("a second crawl into the same directory must be refused")
	}
	if _, err := Open(dir, DefaultOptions); err == nil {
		t.Error("opening before Build must fail (no index)")
	}
}
