// Package htmlx turns an HTML page into what the crawler and indexer need:
// visible text, title, outgoing links and the page's own robots directives.
package htmlx

import (
	"bytes"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// Link is one outgoing hyperlink, already resolved and normalized.
type Link struct {
	URL      string
	NoFollow bool // rel="nofollow" (or the page asked for no following at all)
}

// Page is the extracted content.
type Page struct {
	Title     string
	Text      string
	Links     []Link
	Canonical string // <link rel=canonical>, normalized, or ""
	NoIndex   bool   // <meta name=robots content=noindex>
	NoFollow  bool   // <meta name=robots content=nofollow>
}

// skipped elements contribute no visible text.
var skipped = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true, "svg": true,
	"head": true, "iframe": true, "object": true, "canvas": true,
}

// block elements separate words even without whitespace between them.
var block = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "ul": true, "ol": true, "tr": true, "td": true, "th": true,
	"table": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "pre": true,
	"section": true, "article": true, "header": true, "footer": true, "nav": true, "aside": true,
	"blockquote": true, "dt": true, "dd": true, "dl": true, "hr": true, "form": true, "main": true, "figure": true,
}

// Extract parses body (any bytes: the HTML parser accepts everything) and
// resolves links against base.
func Extract(base *url.URL, body []byte) Page {
	doc, err := html.Parse(bytes.NewReader(body))
	var p Page
	if err != nil || doc == nil {
		return p
	}
	// <base href> changes how relative links resolve.
	if b := findBase(doc); b != "" {
		if u, err := base.Parse(b); err == nil {
			base = u
		}
	}
	var text strings.Builder
	var walk func(n *html.Node, hidden bool)
	walk = func(n *html.Node, hidden bool) {
		switch n.Type {
		case html.TextNode:
			if !hidden {
				text.WriteString(n.Data)
			}
			return
		case html.ElementNode:
			switch n.Data {
			case "title":
				if p.Title == "" {
					p.Title = collapse(textOf(n))
				}
			case "meta":
				if strings.EqualFold(attr(n, "name"), "robots") {
					for _, d := range strings.Split(strings.ToLower(attr(n, "content")), ",") {
						switch strings.TrimSpace(d) {
						case "noindex", "none":
							p.NoIndex = true
						}
						switch strings.TrimSpace(d) {
						case "nofollow", "none":
							p.NoFollow = true
						}
					}
				}
			case "link":
				if hasToken(attr(n, "rel"), "canonical") && p.Canonical == "" {
					if u, err := base.Parse(strings.TrimSpace(attr(n, "href"))); err == nil {
						if s, ok := Normalize(u); ok {
							p.Canonical = s
						}
					}
				}
			case "a":
				if href := strings.TrimSpace(attr(n, "href")); href != "" {
					if u, err := base.Parse(href); err == nil {
						if s, ok := Normalize(u); ok {
							p.Links = append(p.Links, Link{URL: s, NoFollow: hasToken(attr(n, "rel"), "nofollow")})
						}
					}
				}
			}
			if n.Data == "head" {
				hidden = true // its title, meta and link elements are read, its text is not content
			} else if skipped[n.Data] {
				return
			}
			if block[n.Data] && !hidden {
				text.WriteByte('\n')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, hidden)
		}
		if n.Type == html.ElementNode && block[n.Data] && !hidden {
			text.WriteByte('\n')
		}
	}
	walk(doc, false)
	p.Text = collapse(text.String())
	if p.NoFollow {
		for i := range p.Links {
			p.Links[i].NoFollow = true
		}
	}
	return p
}

func findBase(n *html.Node) string {
	if n.Type == html.ElementNode && n.Data == "base" {
		if h := attr(n, "href"); h != "" {
			return h
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if h := findBase(c); h != "" {
			return h
		}
	}
	return ""
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasToken(list, tok string) bool {
	for _, f := range strings.Fields(strings.ToLower(list)) {
		if f == tok {
			return true
		}
	}
	return false
}

func textOf(n *html.Node) string {
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return b.String()
}

// collapse replaces every run of whitespace (including non-breaking spaces)
// by one space and trims the ends.
func collapse(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v'
	}), " ")
}

// Normalize returns the canonical string form of an http(s) URL, or false for
// anything else (mailto:, javascript:, ftp:, no host). The form is lowercase
// scheme and host, default port dropped, fragment dropped, "." and ".."
// segments resolved, empty path as "/". The query string is kept as is.
func Normalize(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	n := url.URL{Scheme: scheme, Host: host, RawQuery: u.RawQuery}
	if port != "" {
		n.Host = host + ":" + port
	}
	if strings.Contains(host, ":") { // IPv6 literal
		n.Host = "[" + host + "]"
		if port != "" {
			n.Host += ":" + port
		}
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	n.Path, _ = url.PathUnescape(removeDots(path))
	n.RawPath = removeDots(path)
	return n.String(), true
}

func removeDots(p string) string {
	var out []string
	segs := strings.Split(p, "/")
	for i, s := range segs {
		switch s {
		case ".":
			if i == len(segs)-1 {
				out = append(out, "")
			}
		case "..":
			if len(out) > 1 {
				out = out[:len(out)-1]
			}
			if i == len(segs)-1 {
				out = append(out, "")
			}
		default:
			out = append(out, s)
		}
	}
	r := strings.Join(out, "/")
	if !strings.HasPrefix(r, "/") {
		r = "/" + r
	}
	return r
}
