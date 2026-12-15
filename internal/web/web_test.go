package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
	"github.com/govinddwivedi-git/atlas/internal/site"
)

// A tiny site built straight from a docstore (no crawling needed here).
func testSite(t *testing.T) *site.Site {
	dir := filepath.Join(t.TempDir(), "s")
	rec, err := site.NewRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = rec.Close()
	st, err := docstore.Open(filepath.Join(dir, "docs.dat"))
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range []docstore.Doc{
		{URL: "http://example.test/a", Title: `Evil <img src=x onerror=alert(1)> title`, Text: "goroutines are lightweight threads managed by the Go runtime " + strings.Repeat("filler ", 30)},
		{URL: "http://example.test/b", Title: "Second page", Text: "channels carry values between goroutines safely"},
		{URL: "javascript:alert(1)", Title: "Odd URL", Text: "goroutines goroutines goroutines everywhere"},
	} {
		if _, err := st.Append(d); err != nil {
			t.Fatal(i, err)
		}
	}
	st.Close()
	if _, err := site.Build(dir, analysis.DefaultOptions, 0); err != nil {
		t.Fatal(err)
	}
	s, err := site.Open(dir, site.DefaultOptions)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func get(t *testing.T, h http.Handler, path string) (*httptest.ResponseRecorder, string) {
	req := httptest.NewRequest("GET", path, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	b, _ := io.ReadAll(rr.Body)
	return rr, string(b)
}

func TestSearchAPI(t *testing.T) {
	h := Handler(testSite(t))
	rr, body := get(t, h, "/api/search?q="+url.QueryEscape("goroutines")+"&k=2")
	if rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %s", rr.Code, rr.Header().Get("Content-Type"))
	}
	var resp struct {
		Hits []struct {
			URL, Title string
			Snippet    []struct {
				Text  string
				Match bool
			}
		}
		TookUS int64 `json:"took_us"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err, body)
	}
	if len(resp.Hits) != 2 {
		t.Fatalf("k=2 gave %d hits: %s", len(resp.Hits), body)
	}
	// A hostile title is data: it arrives JSON-escaped (no raw "<" in the body) and
	// the page inserts it as text.
	_, all := get(t, h, "/api/search?q=goroutines&k=5")
	if !strings.Contains(all, `\u003cimg`) || strings.Contains(all, "<img") {
		t.Errorf("hostile title not escaped in the JSON: %s", all)
	}
	if rr, rest := get(t, h, "/api/search?q=goroutines&k=1000"); rr.Code != 200 || strings.Count(rest, `"url"`) > maxK {
		t.Errorf("k=1000: %d", rr.Code)
	}
	if rr, _ := get(t, h, "/api/search?q="+strings.Repeat("a", 201)); rr.Code != 400 {
		t.Errorf("overlong query: %d", rr.Code)
	}
	if rr, _ := get(t, h, "/api/search?q=%ff%fe"); rr.Code != 400 {
		t.Errorf("invalid UTF-8: %d", rr.Code)
	}
	if rr, body := get(t, h, "/api/search?q="); rr.Code != 200 || !strings.Contains(body, `"hits":[]`) {
		t.Errorf("empty query: %d %s", rr.Code, body)
	}
}

func TestSuggestAndHealth(t *testing.T) {
	h := Handler(testSite(t))
	_, body := get(t, h, "/api/suggest?q=gorou")
	if !strings.Contains(body, "goroutines") {
		t.Errorf("suggest: %s", body)
	}
	_, body = get(t, h, "/healthz")
	if !strings.Contains(body, `"docs":3`) {
		t.Errorf("health: %s", body)
	}
}

func TestSecurityHeadersAndStaticAssets(t *testing.T) {
	h := Handler(testSite(t))
	rr, body := get(t, h, "/")
	if rr.Code != 200 || !strings.Contains(body, `<script src="/static/app.js">`) {
		t.Fatalf("index: %d", rr.Code)
	}
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %q", csp)
	}
	// No inline scripts or handlers in the page.
	if strings.Contains(strings.ToLower(body), "onclick") || strings.Count(body, "<script") != 1 {
		t.Error("index page has inline script")
	}
	for _, p := range []string{"/static/app.js", "/static/style.css"} {
		if rr, b := get(t, h, p); rr.Code != 200 || len(b) == 0 {
			t.Errorf("%s: %d", p, rr.Code)
		}
	}
	// The script must not build HTML from data.
	_, js := get(t, h, "/static/app.js")
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
		if strings.Contains(js, bad) {
			t.Errorf("app.js uses %s", bad)
		}
	}
	// Other methods and paths.
	req := httptest.NewRequest("POST", "/api/search?q=x", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", rec.Code)
	}
	if rr, _ := get(t, h, "/nope"); rr.Code != 404 {
		t.Errorf("unknown path: %d", rr.Code)
	}
	if rr, _ := get(t, h, "/static/../secret"); rr.Code == 200 {
		t.Errorf("path traversal: %d", rr.Code)
	}
}

func TestServerHasTimeouts(t *testing.T) {
	s := Server(":0", http.NotFoundHandler())
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.IdleTimeout == 0 || s.MaxHeaderBytes == 0 {
		t.Errorf("%+v", s)
	}
}
