// Package web serves the search UI and its JSON API.
//
//	GET /                  the search page
//	GET /static/...        its script and stylesheet (embedded in the binary)
//	GET /api/search?q=&k=  results, did-you-mean, snippets
//	GET /api/suggest?q=&n= autocomplete
//	GET /healthz
//
// The page never receives HTML built from crawled content: titles and snippet
// parts are JSON strings that the script inserts as text, and a strict
// Content-Security-Policy forbids inline script, so a hostile page in the
// index cannot run code in the results page.
package web

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/govinddwivedi-git/atlas/internal/site"
)

//go:embed static
var staticFS embed.FS

const (
	maxQueryRunes = 200
	defaultK      = 10
	maxK          = 50
	maxSuggest    = 10
)

// Handler returns the HTTP handler for a site.
func Handler(s *site.Site) http.Handler {
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(static, "index.html")
		if err != nil {
			http.Error(w, "missing page", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	})
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "docs": s.NumDocs()})
	})
	mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		q, ok := query(w, r)
		if !ok {
			return
		}
		k := intParam(r, "k", defaultK, 1, maxK)
		resp, err := s.Search(q, k)
		if err != nil {
			http.Error(w, "search failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /api/suggest", func(w http.ResponseWriter, r *http.Request) {
		q, ok := query(w, r)
		if !ok {
			return
		}
		n := intParam(r, "n", 8, 1, maxSuggest)
		writeJSON(w, http.StatusOK, map[string]any{"suggestions": s.Suggest(q, n)})
	})
	return secure(mux)
}

// Server wraps a handler in an http.Server with timeouts, so slow clients
// cannot hold connections open forever.
func Server(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// query reads and validates the q parameter. An empty q is allowed (it gives
// an empty answer); an overlong or invalid one is a 400.
func query(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query().Get("q")
	if !utf8.ValidString(q) || utf8.RuneCountInString(q) > maxQueryRunes || strings.ContainsRune(q, 0) {
		http.Error(w, "bad query", http.StatusBadRequest)
		return "", false
	}
	return q, true
}

func intParam(r *http.Request, name string, def, lo, hi int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	return min(max(v, lo), hi)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
