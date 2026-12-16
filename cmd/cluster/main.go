// Command cluster runs the sharded search service.
//
//	cluster shard -dir data/shard-00-0 -addr 127.0.0.1:9000
//	cluster coord -shards "http://127.0.0.1:9000,http://127.0.0.1:9001;http://127.0.0.1:9002" -addr 127.0.0.1:8080
//	cluster load  -coord http://127.0.0.1:8080 -beir data/scifact
//
// -shards lists shards separated by ";", each shard's replicas separated by ",".
// Everything binds to loopback by default and has no authentication.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/cluster"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: cluster shard|coord|load [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "shard":
		err = runShard(os.Args[2:])
	case "coord":
		err = runCoord(os.Args[2:])
	case "load":
		err = runLoad(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sc)
	}()
	fmt.Println("listening on", addr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

func runShard(args []string) error {
	fs := flag.NewFlagSet("shard", flag.ExitOnError)
	dir := fs.String("dir", "", "shard index directory (created if missing)")
	addr := fs.String("addr", "127.0.0.1:9000", "listen address")
	identifiers := fs.Bool("identifiers", false, "index full identifier tokens (new shards only)")
	camel := fs.Bool("camel", true, "split camelCase (new shards only)")
	fs.Parse(args)
	if *dir == "" {
		return fmt.Errorf("-dir is required")
	}
	s, err := cluster.OpenShard(*dir, cluster.ShardOptions{
		Analyzer: analysis.Options{Identifiers: *identifiers, CamelCase: *camel},
		Params:   search.Params{K1: 1.2, B: 0.75, TitleBoost: 0.3},
	})
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return serve(ctx, *addr, s.Handler())
}

func runCoord(args []string) error {
	fs := flag.NewFlagSet("coord", flag.ExitOnError)
	shards := fs.String("shards", "", `shards separated by ";", replicas by ","`)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	algo := fs.String("algo", "wand", "wand, bmw or exhaustive")
	timeout := fs.Duration("timeout", 2*time.Second, "per-RPC timeout")
	cacheSize := fs.Int("cache", 1024, "cached queries (0 disables)")
	ttl := fs.Duration("cache-ttl", 30*time.Second, "cache entry lifetime")
	maxInflight := fs.Int("max-inflight", 0, "reject searches with 503 beyond this many running at once (0 = unlimited)")
	partial := fs.Bool("allow-partial", false, "answer from the shards that respond when one is unavailable")
	fs.Parse(args)
	var cfgShards [][]string
	for _, s := range strings.Split(*shards, ";") {
		var reps []string
		for _, r := range strings.Split(s, ",") {
			if r = strings.TrimSpace(r); r != "" {
				reps = append(reps, r)
			}
		}
		if len(reps) > 0 {
			cfgShards = append(cfgShards, reps)
		}
	}
	co, err := cluster.NewCoordinator(cluster.Config{Shards: cfgShards, Algo: *algo, Timeout: *timeout, CacheSize: *cacheSize, CacheTTL: *ttl, AllowPartial: *partial, MaxInflight: *maxInflight})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go co.RunGenerationChecks(ctx, 2*time.Second)
	return serve(ctx, *addr, co.Handler())
}

func runLoad(args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	coord := fs.String("coord", "http://127.0.0.1:8080", "coordinator URL")
	beir := fs.String("beir", "data/scifact", "BEIR dataset directory")
	batch := fs.Int("batch", 500, "documents per write")
	fs.Parse(args)
	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	for i := 0; i < len(ds.Docs); i += *batch {
		var req cluster.WriteReq
		for _, d := range ds.Docs[i:min(len(ds.Docs), i+*batch)] {
			req.Docs = append(req.Docs, cluster.Doc{ID: d.ID, Title: d.Title, Text: d.Text})
		}
		b, _ := json.Marshal(req)
		resp, err := http.Post(strings.TrimRight(*coord, "/")+"/write", "application/json", bytes.NewReader(b))
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("write failed: %s: %s", resp.Status, body)
		}
		fmt.Printf("loaded %d/%d\r", min(len(ds.Docs), i+*batch), len(ds.Docs))
	}
	fmt.Println()
	resp, err := http.Post(strings.TrimRight(*coord, "/")+"/compact", "application/json", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
