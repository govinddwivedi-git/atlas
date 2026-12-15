package htmlx

import (
	"net/url"
	"reflect"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"HTTP://Example.COM":                "http://example.com/",
		"http://example.com:80/a":           "http://example.com/a",
		"https://example.com:443/a/":        "https://example.com/a/",
		"https://example.com:8443/a":        "https://example.com:8443/a",
		"http://example.com/a/./b/../c":     "http://example.com/a/c",
		"http://example.com/a/b/..":         "http://example.com/a/",
		"http://example.com/../x":           "http://example.com/x",
		"http://example.com/a?q=1&b=2#frag": "http://example.com/a?q=1&b=2",
		"http://example.com/a%20b":          "http://example.com/a%20b",
		"http://[::1]:8080/x":               "http://[::1]:8080/x",
		"http://example.com/a//b":           "http://example.com/a//b",
	} {
		got, ok := Normalize(mustURL(t, in))
		if !ok || got != want {
			t.Errorf("Normalize(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"mailto:a@b.c", "javascript:void(0)", "ftp://x/y", "/relative", "http:///nohost", "tel:123"} {
		if got, ok := Normalize(mustURL(t, in)); ok {
			t.Errorf("Normalize(%q) = %q, want rejection", in, got)
		}
	}
}

func TestNormalizeIsIdempotent(t *testing.T) {
	for _, in := range []string{"HTTP://A.com:80/x/../y/./z?a=b#c", "https://h/%7Euser/", "http://h/a%2Fb", "http://h"} {
		a, _ := Normalize(mustURL(t, in))
		b, ok := Normalize(mustURL(t, a))
		if !ok || a != b {
			t.Errorf("%q -> %q -> %q", in, a, b)
		}
	}
}

const page = `<!DOCTYPE html>
<html><head>
<title> The  Page &amp; Title </title>
<base href="https://example.com/docs/">
<link rel="canonical" href="/docs/page">
<meta name="robots" content="noindex, follow">
<style>body{color:red}</style><script>var x = "hidden text";</script>
</head><body>
<h1>Heading</h1><p>First<b>bold</b> para &lt;tag&gt;.</p><p>Second&nbsp;para</p>
<ul><li>one</li><li>two</li></ul>
<noscript>no script text</noscript>
<a href="rel.html">relative</a>
<a href="/abs#top" rel="nofollow noopener">abs</a>
<a href="mailto:x@y.z">mail</a>
<a href="javascript:alert(1)">js</a>
<a href="https://OTHER.org:443/p/../q">other</a>
<a>no href</a>
</body></html>`

func TestExtract(t *testing.T) {
	p := Extract(mustURL(t, "https://example.com/start/index.html"), []byte(page))
	if p.Title != "The Page & Title" {
		t.Errorf("title %q", p.Title)
	}
	wantText := "Heading First bold para <tag>. Second para one two relative abs mail js other no href"
	// "bold" is inline: it joins "First" with no break.
	wantText = "Heading Firstbold para <tag>. Second para one two relative abs mail js other no href"
	if p.Text != wantText {
		t.Errorf("text\n got  %q\n want %q", p.Text, wantText)
	}
	wantLinks := []Link{
		{"https://example.com/docs/rel.html", false}, // resolved against <base>
		{"https://example.com/abs", true},
		{"https://other.org/q", false},
	}
	if !reflect.DeepEqual(p.Links, wantLinks) {
		t.Errorf("links %+v", p.Links)
	}
	if p.Canonical != "https://example.com/docs/page" || !p.NoIndex || p.NoFollow {
		t.Errorf("canonical %q noindex %v nofollow %v", p.Canonical, p.NoIndex, p.NoFollow)
	}
}

func TestMetaNoFollowMarksAllLinks(t *testing.T) {
	p := Extract(mustURL(t, "http://h/"), []byte(`<meta name="ROBOTS" content="NoFollow"><a href="/a">a</a><a href="/b">b</a>`))
	if !p.NoFollow || len(p.Links) != 2 || !p.Links[0].NoFollow || !p.Links[1].NoFollow {
		t.Errorf("%+v", p)
	}
	n := Extract(mustURL(t, "http://h/"), []byte(`<meta name="robots" content="none">x`))
	if !n.NoIndex || !n.NoFollow {
		t.Errorf("none: %+v", n)
	}
}

func TestMalformedHTMLDoesNotPanic(t *testing.T) {
	for _, in := range []string{"", "<", "<<<>>>", "<a href=", "<p><b>unclosed", "\x00\xff\xfe", "<title>x", "<a href='http://[bad'>"} {
		_ = Extract(mustURL(t, "http://h/"), []byte(in))
	}
}

func FuzzExtract(f *testing.F) {
	f.Add([]byte(page))
	f.Add([]byte("<a href='//x/y'>"))
	f.Fuzz(func(t *testing.T, b []byte) {
		p := Extract(&url.URL{Scheme: "http", Host: "h", Path: "/"}, b)
		for _, l := range p.Links {
			u, err := url.Parse(l.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
				t.Fatalf("bad link %q", l.URL)
			}
		}
	})
}
