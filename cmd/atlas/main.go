// Command atlas serves the search page and API for a site built by cmd/crawl.
//
//	go run ./cmd/atlas -site site -addr 127.0.0.1:8080
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/search"
	"github.com/govinddwivedi-git/atlas/internal/site"
	"github.com/govinddwivedi-git/atlas/internal/web"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("atlas", flag.ContinueOnError)
	dir := fs.String("site", "site", "site directory built by cmd/crawl")
	addr := fs.String("addr", "127.0.0.1:8080", "listen address (loopback by default; there is no authentication)")
	algo := fs.String("algo", "wand", "retrieval algorithm: exhaustive, wand or bmw (identical results)")
	prWeight := fs.Float64("pagerank-weight", site.DefaultOptions.PageRankWeight, "PageRank prior weight; 0 = pure BM25")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts := site.DefaultOptions
	opts.PageRankWeight = *prWeight
	switch *algo {
	case "exhaustive":
		opts.Algorithm = search.AlgoExhaustive
	case "wand":
		opts.Algorithm = search.AlgoWAND
	case "bmw":
		opts.Algorithm = search.AlgoBlockMaxWAND
	default:
		return fmt.Errorf("unknown -algo %q", *algo)
	}
	s, err := site.Open(*dir, opts)
	if err != nil {
		return err
	}
	defer s.Close()

	srv := web.Server(*addr, web.Handler(s))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	fmt.Printf("serving %d pages on http://%s/\n", s.NumDocs(), *addr)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sc)
	}
	return nil
}
