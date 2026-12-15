package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/site"
)

func TestCrawlCommandBuildsASearchableSite(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "User-agent: *\nDisallow: /secret\n") })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<title>Home</title><p>Welcome to the test site about tokenizers.</p><a href="/a">a</a><a href="/secret">s</a>`)
		case "/a":
			fmt.Fprint(w, `<title>Tokenizers</title><p>A tokenizer splits text into tokens for the index.</p>`)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "site")
	host := strings.TrimPrefix(srv.URL, "http://")

	if err := run([]string{"-seed", srv.URL + "/", "-allow", host, "-out", dir, "-delay", "1ms", "-depth", "2"}); err != nil {
		t.Fatal(err)
	}
	s, err := site.Open(dir, site.DefaultOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.NumDocs() != 2 {
		t.Errorf("%d docs, want 2 (the /secret page is disallowed)", s.NumDocs())
	}
	r, _ := s.Search("tokenizer", 5)
	if len(r.Hits) == 0 || r.Hits[0].URL != srv.URL+"/a" {
		t.Errorf("hits %+v", r.Hits)
	}
	_ = time.Second

	// Safety: both flags are required, and an existing crawl is not overwritten.
	if err := run([]string{"-seed", srv.URL + "/", "-out", dir}); err == nil {
		t.Error("missing -allow accepted")
	}
	if err := run([]string{"-seed", srv.URL + "/", "-allow", host, "-out", dir}); err == nil {
		t.Error("second crawl into an existing site accepted")
	}
}
