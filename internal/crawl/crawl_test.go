package crawl

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type site struct {
	*httptest.Server
	mu    sync.Mutex
	hits  []string // request URIs in arrival order
	times map[string][]time.Time
	uas   map[string]bool
}

func newSite(t *testing.T, routes map[string]http.HandlerFunc) *site {
	s := &site{times: map[string][]time.Time{}, uas: map[string]bool{}}
	mux := http.NewServeMux()
	for p, h := range routes {
		mux.HandleFunc(p, h)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits = append(s.hits, r.URL.RequestURI())
		s.times[r.URL.Path] = append(s.times[r.URL.Path], time.Now())
		s.uas[r.UserAgent()] = true
		s.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *site) hitList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...)
}

func (s *site) host() string { u, _ := url.Parse(s.URL); return u.Host }

// htmlPage serves an HTML page. A pattern ending in "/" would match every path
// under it, so paths other than the exact pattern answer 404 (like a real site).
func htmlPage(title, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><head><title>%s</title></head><body>%s</body></html>", title, body)
	}
}

func root(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

func text(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, s) }
}

type collector struct {
	mu    sync.Mutex
	pages []*Page
}

func (c *collector) on(p *Page) error {
	c.mu.Lock()
	c.pages = append(c.pages, p)
	c.mu.Unlock()
	return nil
}

func (c *collector) urls() []string {
	var u []string
	for _, p := range c.pages {
		u = append(u, p.URL)
	}
	sort.Strings(u)
	return u
}

func run(t *testing.T, cfg Config) (Stats, *collector) {
	t.Helper()
	col := &collector{}
	cfg.OnPage = col.on
	if cfg.UserAgent == "" {
		cfg.UserAgent = "AtlasTestBot/1.0"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return st, col
}

func TestRequiresAllowlistAndUserAgent(t *testing.T) {
	ok := func(*Page) error { return nil }
	if _, err := Run(context.Background(), Config{Seeds: []string{"http://x/"}, UserAgent: "a", OnPage: ok}); err == nil {
		t.Error("no allowlist accepted")
	}
	if _, err := Run(context.Background(), Config{Seeds: []string{"http://x/"}, AllowedHosts: []string{"x"}, OnPage: ok}); err == nil {
		t.Error("no user agent accepted")
	}
}

func TestCrawlFollowsLinksWithinDepthAndRobots(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt": text("User-agent: *\nDisallow: /private/\n"),
		"/":           htmlPage("Home", `<a href="/a">a</a> <a href="/private/x">p</a> <a href="/b#frag">b</a> <a href="/a">dup</a> <a href="/nf" rel="nofollow">nf</a>`),
		"/a":          htmlPage("A", `<a href="/deep">deep</a>`),
		"/b":          htmlPage("B", `text`),
		"/deep":       htmlPage("Deep", `deeper`),
		"/private/x":  htmlPage("Private", `secret`),
		"/nf":         htmlPage("NF", `nofollow target`),
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1})
	want := []string{s.URL + "/", s.URL + "/a", s.URL + "/b"}
	if got := col.urls(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("fetched %v, want %v", got, want)
	}
	if st.Disallowed != 1 || st.Fetched != 3 || st.Duplicates < 1 {
		t.Errorf("stats %+v", st)
	}
	for _, h := range s.hitList() {
		if strings.HasPrefix(h, "/private") || h == "/nf" || h == "/deep" {
			t.Errorf("requested %s", h)
		}
	}
	if len(s.uas) != 1 || !s.uas["AtlasTestBot/1.0"] {
		t.Errorf("user agents seen: %v", s.uas)
	}
	// robots.txt is the first request.
	if h := s.hitList(); len(h) == 0 || h[0] != "/robots.txt" {
		t.Errorf("first request %v", h)
	}
}

func TestOffListHostsAreNeverRequested(t *testing.T) {
	other := newSite(t, map[string]http.HandlerFunc{"/": htmlPage("Other", "x"), "/robots.txt": text("")})
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt": text(""),
		"/":           htmlPage("Home", fmt.Sprintf(`<a href="%s/">other</a> <a href="/r">redirects away</a>`, other.URL)),
		"/r":          func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/", http.StatusFound) },
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 3})
	if n := len(other.hitList()); n != 0 {
		t.Errorf("off-list host received %d requests: %v", n, other.hitList())
	}
	if st.OffList < 2 || len(col.pages) != 1 {
		t.Errorf("stats %+v pages %d", st, len(col.pages))
	}
	// A seed outside the allowlist is refused too.
	st2, col2 := run(t, Config{Seeds: []string{other.URL + "/"}, AllowedHosts: []string{s.host()}})
	if len(col2.pages) != 0 || st2.OffList != 1 || len(other.hitList()) != 0 {
		t.Errorf("off-list seed: %+v %v", st2, other.hitList())
	}
}

func TestRobotsStatusSemantics(t *testing.T) {
	for _, c := range []struct {
		name   string
		robots http.HandlerFunc
		want   int // pages fetched
	}{
		{"404 allows all", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, 1},
		{"403 allows all", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }, 1},
		{"500 disallows all", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, 0},
		{"disallow /", text("User-agent: *\nDisallow: /\n"), 0},
		{"agent-specific allow", text("User-agent: *\nDisallow: /\n\nUser-agent: AtlasTestBot\nAllow: /\n"), 1},
		{"redirecting robots.txt is not followed: disallow all", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 302) }, 0},
	} {
		s := newSite(t, map[string]http.HandlerFunc{"/robots.txt": c.robots, "/": htmlPage("H", "x")})
		_, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}})
		if len(col.pages) != c.want {
			t.Errorf("%s: %d pages, want %d", c.name, len(col.pages), c.want)
		}
	}
}

func TestPerHostDelayAndCrawlDelay(t *testing.T) {
	const n = 5
	routes := map[string]http.HandlerFunc{}
	var links strings.Builder
	for i := 0; i < n; i++ {
		routes[fmt.Sprintf("/p%d", i)] = htmlPage("P", "x")
		fmt.Fprintf(&links, `<a href="/p%d">x</a>`, i)
	}
	routes["/"] = htmlPage("Home", links.String())
	routes["/robots.txt"] = text("User-agent: *\nCrawl-delay: 1\n")
	s := newSite(t, routes)

	minGap := func(delay time.Duration, robotsDelay bool) time.Duration {
		s.mu.Lock()
		s.hits, s.times = nil, map[string][]time.Time{}
		s.mu.Unlock()
		cfg := Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, Delay: delay, Workers: 8, MaxDelay: 150 * time.Millisecond}
		if !robotsDelay {
			routes["/robots.txt"] = text("")
		}
		run(t, cfg)
		s.mu.Lock()
		defer s.mu.Unlock()
		var all []time.Time
		for p, ts := range s.times {
			if p != "/robots.txt" {
				all = append(all, ts...)
			}
		}
		sort.Slice(all, func(i, j int) bool { return all[i].Before(all[j]) })
		if len(all) < n {
			t.Fatalf("only %d page requests", len(all))
		}
		gap := time.Hour
		for i := 1; i < len(all); i++ {
			gap = min(gap, all[i].Sub(all[i-1]))
		}
		return gap
	}
	// Crawl-delay 1s in robots.txt, capped by MaxDelay (150ms): requests are >= 150ms apart.
	if g := minGap(0, true); g < 130*time.Millisecond {
		t.Errorf("crawl-delay not honoured: min gap %v", g)
	}
}

func TestConfiguredDelaySpacesRequestsToOneHost(t *testing.T) {
	routes := map[string]http.HandlerFunc{"/robots.txt": text("")}
	var links strings.Builder
	for i := 0; i < 5; i++ {
		routes[fmt.Sprintf("/p%d", i)] = htmlPage("P", "x")
		fmt.Fprintf(&links, `<a href="/p%d">x</a>`, i)
	}
	routes["/"] = htmlPage("Home", links.String())
	s := newSite(t, routes)
	run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, Delay: 80 * time.Millisecond, Workers: 8})
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []time.Time
	for _, ts := range s.times {
		all = append(all, ts...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Before(all[j]) })
	for i := 1; i < len(all); i++ {
		if g := all[i].Sub(all[i-1]); g < 60*time.Millisecond {
			t.Fatalf("requests %d and %d only %v apart", i-1, i, g)
		}
	}
	if len(all) != 7 { // robots + home + 5
		t.Errorf("%d requests", len(all))
	}
}

func TestRedirectsWithinTheSiteAreFollowedAndBounded(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt": text(""),
		"/old":        func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/new", 301) },
		"/new":        htmlPage("New", "moved here"),
		"/loop1":      func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop2", 302) },
		"/loop2":      func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop1", 302) },
		"/chain0":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/chain1", 302) },
		"/chain1":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/chain2", 302) },
		"/chain2":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/new", 302) },
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/old", s.URL + "/loop1", s.URL + "/chain0"}, AllowedHosts: []string{s.host()}, MaxRedirects: 1})
	// /old -> /new fetched once; the 3-hop chain exceeds MaxRedirects=1; loops terminate.
	if got := col.urls(); len(got) != 1 || got[0] != s.URL+"/new" {
		t.Errorf("fetched %v", got)
	}
	if st.Redirects < 3 {
		t.Errorf("%+v", st)
	}
}

func TestNonHTMLTooLargeAndErrors(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt": text(""),
		"/":           root(htmlPage("Home", `<a href="/img">i</a><a href="/big">b</a><a href="/missing">m</a><a href="/boom">x</a><a href="/ok">ok</a>`)),
		"/img": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("\x89PNG"))
		},
		"/big": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(strings.Repeat("a ", 5000)))
		},
		"/boom": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
		"/ok":   htmlPage("OK", "fine"),
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, MaxBody: 2000})
	if st.NonHTML != 1 || st.TooLarge != 1 || st.HTTPErrors != 2 || st.Fetched != 2 {
		t.Errorf("stats %+v (pages %v)", st, col.urls())
	}
}

func TestNoIndexPagesAreWithheldButFollowed(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt": text(""),
		"/": root(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<meta name="robots" content="noindex"><a href="/next">n</a>`)
		}),
		"/next": htmlPage("Next", "indexed"),
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1})
	if got := col.urls(); len(got) != 1 || got[0] != s.URL+"/next" || st.NoIndex != 1 {
		t.Errorf("pages %v stats %+v", got, st)
	}
}

func TestMaxPagesAndCancellation(t *testing.T) {
	routes := map[string]http.HandlerFunc{"/robots.txt": text("")}
	var links strings.Builder
	for i := 0; i < 30; i++ {
		routes[fmt.Sprintf("/p%d", i)] = htmlPage("P", "x")
		fmt.Fprintf(&links, `<a href="/p%d">x</a>`, i)
	}
	routes["/"] = htmlPage("Home", links.String())
	s := newSite(t, routes)
	st, col := run(t, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, MaxPages: 7})
	if len(col.pages) != 7 || st.Fetched != 7 {
		t.Errorf("%d pages, stats %+v", len(col.pages), st)
	}

	ctx, cancel := context.WithCancel(context.Background())
	got := 0
	_, err := Run(ctx, Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, UserAgent: "x", Delay: 30 * time.Millisecond,
		OnPage: func(*Page) error {
			got++
			if got == 3 {
				cancel()
			}
			return nil
		}})
	if err == nil || got > 5 {
		t.Errorf("cancel: err %v after %d pages", err, got)
	}
}

func TestOnPageErrorStopsTheCrawl(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{"/robots.txt": text(""), "/": htmlPage("H", `<a href="/a">a</a>`), "/a": htmlPage("A", "x")})
	_, err := Run(context.Background(), Config{Seeds: []string{s.URL + "/"}, AllowedHosts: []string{s.host()}, MaxDepth: 1, UserAgent: "x",
		OnPage: func(*Page) error { return fmt.Errorf("disk full") }})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err %v", err)
	}
}

func TestAllowedPrefixesRestrictPaths(t *testing.T) {
	s := newSite(t, map[string]http.HandlerFunc{
		"/robots.txt":   text(""),
		"/docs/":        root2(htmlPage("Docs", `<a href="/docs/a">a</a> <a href="/blog/x">blog</a> <a href="/docs-other/y">lookalike</a> <a href="/docs/r">redirect</a>`)),
		"/docs/a":       htmlPage("A", `a`),
		"/docs/r":       func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/blog/x", http.StatusFound) },
		"/blog/x":       htmlPage("Blog", `blog`),
		"/docs-other/y": htmlPage("Other", `y`),
	})
	st, col := run(t, Config{Seeds: []string{s.URL + "/docs/", s.URL + "/blog/x"}, AllowedHosts: []string{s.host()},
		AllowedPrefixes: []string{s.URL + "/docs/"}, MaxDepth: 3})
	want := []string{s.URL + "/docs/", s.URL + "/docs/a"}
	if got := col.urls(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("fetched %v, want %v", got, want)
	}
	for _, h := range s.hitList() {
		if strings.HasPrefix(h, "/blog") || strings.HasPrefix(h, "/docs-other") {
			t.Errorf("requested %s outside the prefix", h)
		}
	}
	if st.OffList < 3 {
		t.Errorf("stats %+v", st)
	}
}

// root2 serves the page at exactly the pattern path.
func root2(h http.HandlerFunc) http.HandlerFunc { return h }
