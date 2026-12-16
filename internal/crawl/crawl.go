// Package crawl is a polite, bounded web crawler.
//
// Safety rules are structural, not optional:
//   - Config.AllowedHosts is required. A URL whose host (with port) is not in
//     the list is never requested, however it was discovered (link, redirect).
//   - robots.txt is fetched once per host before any page and obeyed, including
//     Crawl-delay. A robots.txt that answers 5xx or cannot be fetched means
//     "disallow everything" for that host; 4xx means "allow everything".
//   - Requests to one host are serialized and spaced by at least Delay.
//   - Page count, depth, body size and redirect chain length are all capped.
//
// Design: one dispatcher goroutine owns every piece of state (frontier, seen
// set, per-host schedule, robots rules). Worker goroutines only perform HTTP
// requests and hand the outcome back, so there are no locks and no races to
// reason about; concurrency only overlaps network waits of different hosts.
package crawl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/temoto/robotstxt"

	"github.com/govinddwivedi-git/atlas/internal/htmlx"
)

// Config controls a crawl.
type Config struct {
	Seeds        []string
	AllowedHosts []string // host or host:port, exactly as it appears in URLs; required
	// AllowedPrefixes, if set, further restricts fetching to URLs that start
	// with one of these (after normalization), e.g. "https://docs.python.org/3/".
	// Links and redirects outside them are not requested. A seed outside them is
	// also not requested.
	AllowedPrefixes []string
	UserAgent       string        // sent with every request and used to select robots.txt rules
	MaxPages        int           // stop after this many pages were delivered (0 = 100)
	MaxDepth        int           // links followed this many hops from a seed (0 = seeds only)
	Delay           time.Duration // minimum gap between requests to one host
	MaxDelay        time.Duration // cap on a robots.txt Crawl-delay (0 = 10s)
	Workers         int           // concurrent requests across hosts (0 = 4)
	MaxBody         int64         // bytes per page (0 = 2 MiB); larger pages are skipped
	Timeout         time.Duration // per request (0 = 15s)
	MaxRedirects    int           // 0 = 5
	Client          *http.Client  // optional, for tests
	// OnPage receives every successfully fetched HTML page, one at a time, in
	// the order they finish. Returning an error stops the crawl.
	OnPage func(*Page) error
}

// Page is a fetched and parsed document.
type Page struct {
	URL   string // normalized URL that was requested (after redirects)
	Depth int
	htmlx.Page
}

// Stats summarizes a crawl.
type Stats struct {
	Fetched     int // pages delivered to OnPage
	Disallowed  int // dropped because robots.txt forbids them
	OffList     int // links/redirects to hosts outside the allowlist, never requested
	NonHTML     int // responses that were not HTML
	TooLarge    int
	HTTPErrors  int // non-2xx final responses and transport errors
	Redirects   int
	NoIndex     int // pages fetched but withheld because of a noindex directive
	Duplicates  int // URLs discovered again (already seen)
	RobotsFetch int
}

type job struct {
	url       string
	host      string
	depth     int
	redirects int
	robots    bool // this job fetches /robots.txt
}

type outcome struct {
	job      job
	status   int
	location string
	ctype    string
	body     []byte
	tooLarge bool
	err      error
}

type hostState struct {
	queue    []job
	nextAt   time.Time
	busy     bool
	robots   *robotstxt.RobotsData // nil until fetched
	rfetched bool                  // a robots job was issued
	delay    time.Duration
}

// Run crawls until the frontier is empty, a cap is reached, ctx is cancelled
// or OnPage fails.
func Run(ctx context.Context, cfg Config) (Stats, error) {
	if len(cfg.AllowedHosts) == 0 {
		return Stats{}, errors.New("crawl: AllowedHosts is required; the crawler only fetches hosts it is told to")
	}
	if cfg.UserAgent == "" {
		return Stats{}, errors.New("crawl: UserAgent is required")
	}
	if cfg.OnPage == nil {
		return Stats{}, errors.New("crawl: OnPage is required")
	}
	if cfg.MaxPages <= 0 {
		cfg.MaxPages = 100
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 2 << 20
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.MaxRedirects <= 0 {
		cfg.MaxRedirects = 5
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = 10 * time.Second
	}
	c := &crawler{cfg: cfg, allowed: map[string]bool{}, hosts: map[string]*hostState{}, seen: map[string]bool{}}
	for _, h := range cfg.AllowedHosts {
		c.allowed[strings.ToLower(h)] = true
	}
	c.client = cfg.Client
	if c.client == nil {
		c.client = &http.Client{}
	}
	cl := *c.client
	cl.Timeout = cfg.Timeout
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.client = &cl
	return c.run(ctx)
}

type crawler struct {
	cfg     Config
	client  *http.Client
	allowed map[string]bool
	hosts   map[string]*hostState
	order   []string // hosts in first-seen order, for fair scheduling
	seen    map[string]bool
	stats   Stats
	queued  int // jobs waiting in host queues (not counting robots jobs in flight)
}

func (c *crawler) enqueue(raw string, depth, redirects int) {
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	norm, ok := htmlx.Normalize(u)
	if !ok {
		return
	}
	nu, _ := url.Parse(norm)
	if !c.allowed[strings.ToLower(nu.Host)] {
		c.stats.OffList++
		return
	}
	if len(c.cfg.AllowedPrefixes) > 0 && !c.prefixOK(norm) {
		c.stats.OffList++
		return
	}
	if c.seen[norm] {
		c.stats.Duplicates++
		return
	}
	c.seen[norm] = true
	h := c.host(nu.Host)
	h.queue = append(h.queue, job{url: norm, host: nu.Host, depth: depth, redirects: redirects})
	c.queued++
}

func (c *crawler) prefixOK(norm string) bool {
	for _, p := range c.cfg.AllowedPrefixes {
		if strings.HasPrefix(norm, p) {
			return true
		}
	}
	return false
}

func (c *crawler) host(name string) *hostState {
	h := c.hosts[name]
	if h == nil {
		h = &hostState{delay: c.cfg.Delay}
		c.hosts[name] = h
		c.order = append(c.order, name)
	}
	return h
}

func (c *crawler) run(ctx context.Context) (Stats, error) {
	for _, s := range c.cfg.Seeds {
		c.enqueue(s, 0, 0)
	}
	jobs := make(chan job)
	results := make(chan outcome)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for i := 0; i < c.cfg.Workers; i++ {
		go func() {
			for j := range jobs {
				select {
				case results <- c.fetch(ctx, j):
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	defer close(jobs)

	inFlight := 0
	for {
		// Hand out as many ready jobs as there are idle workers.
		var wake <-chan time.Time
		for inFlight < c.cfg.Workers && c.stats.Fetched+inFlight < c.cfg.MaxPages+c.cfg.Workers {
			j, when, ok := c.nextJob()
			if !ok {
				if !when.IsZero() {
					wake = time.After(time.Until(when))
				}
				break
			}
			select {
			case jobs <- j:
				inFlight++
			case <-ctx.Done():
				return c.stats, ctx.Err()
			}
		}
		if inFlight == 0 && wake == nil {
			return c.stats, nil // nothing running, nothing waiting
		}
		if c.stats.Fetched >= c.cfg.MaxPages && inFlight == 0 {
			return c.stats, nil
		}
		select {
		case <-ctx.Done():
			return c.stats, ctx.Err()
		case <-wake:
		case o := <-results:
			inFlight--
			if err := c.handle(o); err != nil {
				return c.stats, err
			}
		}
	}
}

// nextJob picks a job whose host is idle and past its delay. If none is ready
// but some will be, it returns the earliest time.
func (c *crawler) nextJob() (job, time.Time, bool) {
	now := time.Now()
	var earliest time.Time
	for _, name := range c.order {
		h := c.hosts[name]
		if h.busy || len(h.queue) == 0 {
			continue
		}
		if now.Before(h.nextAt) {
			if earliest.IsZero() || h.nextAt.Before(earliest) {
				earliest = h.nextAt
			}
			continue
		}
		if !h.rfetched { // robots.txt comes before any page of the host
			h.rfetched = true
			h.busy = true
			return job{url: "http://" + name + "/robots.txt", host: name, robots: true}, time.Time{}, true
		}
		if h.robots == nil {
			continue // robots job still in flight (host is busy, unreachable here)
		}
		// Take the first allowed job; drop forbidden ones.
		for len(h.queue) > 0 {
			j := h.queue[0]
			h.queue = h.queue[1:]
			c.queued--
			if c.stats.Fetched >= c.cfg.MaxPages {
				continue
			}
			u, _ := url.Parse(j.url)
			// TestAgent, not FindGroup(...).Test: for a "disallow all" answer FindGroup
			// returns an empty group, which would allow everything.
			if !h.robots.TestAgent(u.RequestURI(), c.cfg.UserAgent) {
				c.stats.Disallowed++
				continue
			}
			h.busy = true
			return j, time.Time{}, true
		}
	}
	return job{}, earliest, false
}

func (c *crawler) fetch(ctx context.Context, j job) outcome {
	o := outcome{job: j}
	target := j.url
	if j.robots {
		target = robotsURL(j.host, c)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		o.err = err
		return o
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1")
	resp, err := c.client.Do(req)
	if err != nil {
		o.err = err
		return o
	}
	defer resp.Body.Close()
	o.status = resp.StatusCode
	o.location = resp.Header.Get("Location")
	o.ctype = strings.ToLower(resp.Header.Get("Content-Type"))
	if o.status >= 300 && o.status < 400 {
		return o
	}
	limit := c.cfg.MaxBody
	if j.robots {
		limit = 512 << 10 // robots.txt: Google reads 500 KiB
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		o.err = err
		return o
	}
	if int64(len(body)) > limit {
		o.tooLarge = true
		body = body[:limit]
	}
	o.body = body
	return o
}

// robotsURL uses https if the seeds for this host did; otherwise http. The
// scheme of the host's first queued URL decides, which keeps robots.txt on the
// same scheme as the pages.
func disallowAll() *robotstxt.RobotsData {
	d, _ := robotstxt.FromStatusAndBytes(500, nil)
	return d
}

func robotsURL(host string, c *crawler) string {
	h := c.hosts[host]
	scheme := "http"
	if len(h.queue) > 0 {
		if u, err := url.Parse(h.queue[0].url); err == nil {
			scheme = u.Scheme
		}
	}
	return scheme + "://" + host + "/robots.txt"
}

func (c *crawler) handle(o outcome) error {
	h := c.hosts[o.job.host]
	h.busy = false
	h.nextAt = time.Now().Add(h.delay)

	if o.job.robots {
		c.stats.RobotsFetch++
		if o.err != nil {
			h.robots = disallowAll() // unreachable: disallow all
			return nil
		}
		// Parse problems in a 2xx body keep whatever rules were understood; an
		// unusable answer (3xx, 1xx, nothing parsed) means disallow everything.
		data, _ := robotstxt.FromStatusAndBytes(o.status, o.body)
		if data == nil {
			data = disallowAll()
		}
		h.robots = data
		if cd := data.FindGroup(c.cfg.UserAgent).CrawlDelay; cd > h.delay {
			h.delay = min(cd, c.cfg.MaxDelay)
			h.nextAt = time.Now().Add(h.delay)
		}
		return nil
	}

	switch {
	case o.err != nil:
		c.stats.HTTPErrors++
		return nil
	case o.status >= 300 && o.status < 400 && o.location != "":
		c.stats.Redirects++
		if o.job.redirects >= c.cfg.MaxRedirects {
			c.stats.HTTPErrors++
			return nil
		}
		base, _ := url.Parse(o.job.url)
		if t, err := base.Parse(o.location); err == nil {
			c.enqueue(t.String(), o.job.depth, o.job.redirects+1)
		}
		return nil
	case o.status < 200 || o.status >= 300:
		c.stats.HTTPErrors++
		return nil
	case !strings.HasPrefix(o.ctype, "text/html") && !strings.HasPrefix(o.ctype, "application/xhtml+xml"):
		c.stats.NonHTML++
		return nil
	case o.tooLarge:
		c.stats.TooLarge++
		return nil
	}

	base, _ := url.Parse(o.job.url)
	pg := htmlx.Extract(base, o.body)
	if pg.NoIndex {
		c.stats.NoIndex++
	} else {
		if c.stats.Fetched >= c.cfg.MaxPages {
			return nil
		}
		c.stats.Fetched++
		if err := c.cfg.OnPage(&Page{URL: o.job.url, Depth: o.job.depth, Page: pg}); err != nil {
			return fmt.Errorf("crawl: OnPage: %w", err)
		}
	}
	if o.job.depth < c.cfg.MaxDepth && !pg.NoFollow {
		for _, l := range pg.Links {
			if !l.NoFollow {
				c.enqueue(l.URL, o.job.depth+1, 0)
			}
		}
	}
	return nil
}
