package site

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/crawl"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
)

type liveServer struct {
	*httptest.Server
	mu    sync.Mutex
	pages map[string]string
}

func (s *liveServer) set(path, html string) {
	s.mu.Lock()
	s.pages[path] = html
	s.mu.Unlock()
}

func newLiveServer(t *testing.T) *liveServer {
	ls := &liveServer{pages: map[string]string{
		"/":       page("Home", "Documentation home.", "/go", "/python"),
		"/go":     page("Go language", goText, "/"),
		"/python": page("Python language", pyText, "/"),
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "User-agent: *\nAllow: /\n") })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		ls.mu.Lock()
		body, ok := ls.pages[r.URL.Path]
		ls.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, body)
	})
	ls.Server = httptest.NewServer(mux)
	t.Cleanup(ls.Close)
	return ls
}

func recrawl(t *testing.T, srv *liveServer, rec *Recorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	host := strings.TrimPrefix(srv.URL, "http://")
	if _, err := crawl.Run(ctx, crawl.Config{Seeds: []string{srv.URL + "/"}, AllowedHosts: []string{host}, UserAgent: "AtlasTest/1.0",
		MaxDepth: 3, Workers: 2, OnPage: rec.OnPage}); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalUpdate(t *testing.T) {
	srv := newLiveServer(t)
	dir := filepath.Join(t.TempDir(), "site")
	rec, err := NewRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	recrawl(t, srv, rec)
	if _, err := Build(dir, analysis.DefaultOptions, 0); err != nil {
		t.Fatal(err)
	}

	// Change /go, add /rust, leave /python and / alone.
	srv.set("/go", page("Go language", "Go now has generics and iterators; the compiler got faster.", "/"))
	srv.set("/rust", page("Rust language", rustText, "/"))
	srv.set("/", page("Home", "Documentation home.", "/go", "/python", "/rust"))

	urec, err := NewUpdateRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	recrawl(t, srv, urec)
	// "/" changed too (new link), /go changed, /rust is new, /python unchanged.
	if urec.Stats.Unchanged != 1 || urec.Stats.Updated != 2 || urec.Stats.Stored != 1 {
		t.Fatalf("recorder stats %+v", urec.Stats)
	}
	info, err := Update(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if info.Added != 3 || info.Replaced != 2 || info.Docs != 4 {
		t.Fatalf("update info %+v", info)
	}
	store, _ := docstore.Open(filepath.Join(dir, docsFile))
	if store.Len() != 3+3 { // original 3 records + 3 new versions
		t.Fatalf("docs.dat has %d records", store.Len())
	}
	store.Close()

	s, err := Open(dir, DefaultOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.NumDocs() != 4 {
		t.Fatalf("NumDocs = %d", s.NumDocs())
	}
	// New text is found; text only in the old version is not.
	if r, _ := s.Search("generics iterators", 5); len(r.Hits) == 0 || r.Hits[0].URL != srv.URL+"/go" {
		t.Fatalf("new version not found: %v", urls(r))
	}
	if r, _ := s.Search("goroutines channels", 5); len(r.Hits) != 0 {
		t.Fatalf("old version still searchable: %v", urls(r))
	}
	if r, _ := s.Search("ownership borrowing", 5); len(r.Hits) == 0 || r.Hits[0].URL != srv.URL+"/rust" {
		t.Fatalf("new page not found: %v", urls(r))
	}
	if r, _ := s.Search("reference counting", 5); len(r.Hits) == 0 || r.Hits[0].URL != srv.URL+"/python" {
		t.Fatalf("unchanged page lost: %v", urls(r))
	}
	// Every URL appears at most once.
	r, _ := s.Search("language documentation", 20)
	seen := map[string]bool{}
	for _, h := range r.Hits {
		if seen[h.URL] {
			t.Fatalf("%s returned twice", h.URL)
		}
		seen[h.URL] = true
	}
	// A second update with nothing new changes nothing and is safe to repeat.
	if info, err := Update(dir, 0); err != nil || info.Added != 0 {
		t.Fatalf("idle update: %+v %v", info, err)
	}
}
