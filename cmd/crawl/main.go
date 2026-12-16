// Command crawl fetches pages from the hosts you name, stores them, and builds
// the search index and PageRank for them.
//
//	go run ./cmd/crawl -seed http://localhost:8000/ -allow localhost:8000 -out site
//
// It only requests hosts listed in -allow (host or host:port, as they appear
// in URLs), obeys robots.txt, and waits -delay between requests to one host.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/crawl"
	"github.com/govinddwivedi-git/atlas/internal/site"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("crawl", flag.ContinueOnError)
	seeds := fs.String("seed", "", "comma-separated start URLs (required)")
	allow := fs.String("allow", "", "comma-separated hosts that may be fetched, e.g. localhost:8000 (required)")
	prefixes := fs.String("prefix", "", "comma-separated URL prefixes; if set, only URLs starting with one are fetched (e.g. https://docs.python.org/3/)")
	out := fs.String("out", "site", "output directory (must not already hold documents unless -update)")
	update := fs.Bool("update", false, "add to an existing site: skip unchanged pages, replace changed ones, add new ones")
	maxPages := fs.Int("max-pages", 100, "stop after this many stored-or-duplicate pages")
	depth := fs.Int("depth", 2, "link hops from a seed")
	delay := fs.Duration("delay", time.Second, "minimum gap between requests to one host")
	workers := fs.Int("workers", 2, "concurrent requests (across hosts)")
	ua := fs.String("user-agent", "AtlasBot/0.1 (learning project)", "User-Agent header and robots.txt identity")
	identifiers := fs.Bool("identifiers", true, "index full identifier tokens such as os.path.join")
	camel := fs.Bool("camel", true, "split camelCase identifiers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *seeds == "" || *allow == "" {
		return fmt.Errorf("-seed and -allow are required: the crawler only fetches hosts it is told to")
	}

	newRec := site.NewRecorder
	if *update {
		newRec = site.NewUpdateRecorder
	}
	rec, err := newRec(*out)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	start := time.Now()
	st, crawlErr := crawl.Run(ctx, crawl.Config{
		Seeds: split(*seeds), AllowedHosts: split(*allow), AllowedPrefixes: split(*prefixes), UserAgent: *ua,
		MaxPages: *maxPages, MaxDepth: *depth, Delay: *delay, Workers: *workers,
		OnPage: rec.OnPage,
	})
	if err := rec.Close(); err != nil {
		return err
	}
	fmt.Printf("crawled in %.1fs: %d pages fetched, %d new, %d changed, %d unchanged, %d near-duplicates, %d empty\n",
		time.Since(start).Seconds(), st.Fetched, rec.Stats.Stored, rec.Stats.Updated, rec.Stats.Unchanged, rec.Stats.Duplicates, rec.Stats.Empty)
	fmt.Printf("skipped: %d disallowed by robots.txt, %d off-list links, %d non-HTML, %d too large, %d noindex, %d errors\n",
		st.Disallowed, st.OffList, st.NonHTML, st.TooLarge, st.NoIndex, st.HTTPErrors)
	if crawlErr != nil && ctx.Err() == nil {
		return crawlErr
	}
	if *update {
		info, err := site.Update(*out, 64<<20)
		if err != nil {
			return err
		}
		fmt.Printf("updated index: %d pages added (%d replaced older versions), %d merges; %d live pages; PageRank in %d iterations\n",
			info.Added, info.Replaced, info.Merges, info.Docs, info.PageRankIts)
		return nil
	}
	if rec.Stats.Stored == 0 {
		return fmt.Errorf("nothing was stored; not building an index")
	}

	info, err := site.Build(*out, analysis.Options{Identifiers: *identifiers, CamelCase: *camel}, 64<<20)
	if err != nil {
		return err
	}
	fmt.Printf("built index for %d documents; link graph: %d edges, PageRank converged in %d iterations\n", info.Docs, info.Edges, info.PageRankIts)
	return nil
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
