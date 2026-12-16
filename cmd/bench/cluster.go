package main

import (
	"context"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/cluster"
	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

// bench cluster: SciFact split over S shards (1 replica each), everything in
// this process, talking HTTP over loopback. Before any timing, 100 queries are
// compared with a single index and must match bit for bit.

type ClusterRow struct {
	Shards         int     `json:"shards"`
	Sequential     Latency `json:"sequential_latency"`
	ThroughputQPS  float64 `json:"throughput_qps_16_clients"`
	ThroughputLat  Latency `json:"latency_under_16_clients"`
	CachedLatency  Latency `json:"cached_latency_zipf_repeats"`
	CacheHitRatio  float64 `json:"cache_hit_ratio"`
	LoadSeconds    float64 `json:"load_seconds"`
	SegmentsPerSh  float64 `json:"avg_segments_per_shard"`
	DocsPerShardMn int     `json:"min_docs_per_shard"`
	DocsPerShardMx int     `json:"max_docs_per_shard"`
}

type ClusterReport struct {
	runinfo.Info
	Docs         int          `json:"docs"`
	Queries      int          `json:"queries"`
	TopK         int          `json:"k"`
	ResultsMatch bool         `json:"results_identical_to_single_index"`
	Rows         []ClusterRow `json:"rows"`
	Note         string       `json:"note"`
}

func clusterCmd(args []string) error {
	fs := flag.NewFlagSet("cluster", flag.ExitOnError)
	beir := fs.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	seconds := fs.Int("seconds", 5, "duration of each throughput run")
	work := fs.String("work", "", "scratch directory (default: system temp)")
	out := fs.String("out", "results", "directory for result files")
	fs.Parse(args)

	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	queries, err := ds.QueriesFor("train")
	if err != nil {
		return err
	}
	opts := analysis.Options{Identifiers: false, CamelCase: true}
	params := search.Params{K1: 1.2, B: 0.75, TitleBoost: 0.3}
	an := analysis.New(opts)
	docs := make([]cluster.Doc, len(ds.Docs))
	ref := index.NewMem()
	for i, d := range ds.Docs {
		docs[i] = cluster.Doc{ID: d.ID, Title: d.Title, Text: d.Text}
		if _, err := ref.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			return err
		}
	}
	const k = 10
	rep := ClusterReport{
		Info: runinfo.Collect(), Docs: len(docs), Queries: len(queries), TopK: k, ResultsMatch: true,
		Note: "Coordinator, all shards and the load generator share one process and one 8-thread CPU, talking HTTP/JSON over loopback, " +
			"so more shards means more goroutines competing for the same cores, not more machines. Each query is two RPC rounds per shard " +
			"(statistics, then scoring). Sequential = one client, no cache. Throughput = 16 concurrent clients, no cache, for the stated duration. " +
			"Cached = a cache of 4096 entries and queries drawn from the train queries with a Zipf(1.1) popularity (so repeats are common by construction). " +
			"SciFact is small (5,183 docs): per-shard work is microseconds, so network and coordination overhead dominate; the numbers say nothing about large collections.",
	}
	warnPower(rep.Info)

	for _, nShards := range []int{1, 2, 4, 8} {
		row, err := runClusterConfig(*work, nShards, opts, params, docs, queries, ref, an, k, *seconds)
		if err != nil {
			return err
		}
		rep.Rows = append(rep.Rows, row)
	}
	fmt.Printf("\n%-7s %-30s %-34s %-30s %s\n", "shards", "sequential p50/p95/p99 µs", "16 clients: qps, p50/p99 µs", "cached p50/p99 µs (hit ratio)", "docs/shard, segs")
	for _, r := range rep.Rows {
		fmt.Printf("%-7d %8.0f %8.0f %8.0f   %9.0f %9.0f %9.0f      %8.0f %8.0f (%.2f)       %d-%d, %.1f\n", r.Shards,
			r.Sequential.P50US, r.Sequential.P95US, r.Sequential.P99US, r.ThroughputQPS, r.ThroughputLat.P50US, r.ThroughputLat.P99US,
			r.CachedLatency.P50US, r.CachedLatency.P99US, r.CacheHitRatio, r.DocsPerShardMn, r.DocsPerShardMx, r.SegmentsPerSh)
	}
	name, err := runinfo.WriteReport(*out, "bench_cluster", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	return nil
}

func runClusterConfig(work string, nShards int, opts analysis.Options, params search.Params, docs []cluster.Doc, queries []dataset.Query,
	ref *index.Mem, an *analysis.Analyzer, k, seconds int) (ClusterRow, error) {
	row := ClusterRow{Shards: nShards}
	root, err := os.MkdirTemp(work, "atlas-cluster-*")
	if err != nil {
		return row, err
	}
	defer os.RemoveAll(root)
	var urls [][]string
	var shards []*cluster.Shard
	var servers []*http.Server
	defer func() {
		for _, s := range servers {
			s.Close()
		}
		for _, s := range shards {
			s.Close()
		}
	}()
	for i := 0; i < nShards; i++ {
		s, err := cluster.OpenShard(cluster.ShardDir(root, i, 0), cluster.ShardOptions{Analyzer: opts, Params: params})
		if err != nil {
			return row, err
		}
		shards = append(shards, s)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return row, err
		}
		srv := &http.Server{Handler: s.Handler()}
		servers = append(servers, srv)
		go srv.Serve(ln)
		urls = append(urls, []string{"http://" + ln.Addr().String()})
	}
	mk := func(cache int) (*cluster.Coordinator, error) {
		return cluster.NewCoordinator(cluster.Config{Shards: urls, Algo: "wand", Timeout: 10 * time.Second, CacheSize: cache, CacheTTL: time.Hour})
	}
	co, err := mk(0)
	if err != nil {
		return row, err
	}
	ctx := context.Background()
	t0 := time.Now()
	for i := 0; i < len(docs); i += 500 {
		if _, err := co.Apply(ctx, docs[i:min(len(docs), i+500)], nil); err != nil {
			return row, err
		}
	}
	if err := co.Compact(ctx); err != nil { // one segment per shard: measures sharding, not multi-segment cost
		return row, err
	}
	row.LoadSeconds = time.Since(t0).Seconds()
	row.DocsPerShardMn = 1 << 30
	for _, s := range shards {
		in := s.Info()
		row.DocsPerShardMn, row.DocsPerShardMx = min(row.DocsPerShardMn, in.Live), max(row.DocsPerShardMx, in.Live)
		row.SegmentsPerSh += float64(in.Segments) / float64(nShards)
	}

	// Correctness first: identical to a single index.
	for i, q := range queries {
		if i >= 100 {
			break
		}
		res, err := co.Search(ctx, q.Text, k)
		if err != nil {
			return row, err
		}
		iq := search.NewQuery(ref, an, q.Text)
		want := search.Run(search.AlgoExhaustive, ref, search.CollectStats(ref, iq.Keys), params, iq, k)
		if len(res.Hits) != len(want.Hits) {
			return row, fmt.Errorf("%d shards: query %s: %d hits, single index %d: this is a bug", nShards, q.ID, len(res.Hits), len(want.Hits))
		}
		for j, h := range res.Hits {
			if h.ID != want.Hits[j].ExtID || h.Score != want.Hits[j].Score {
				return row, fmt.Errorf("%d shards: query %s hit %d differs from the single index: this is a bug", nShards, q.ID, j)
			}
		}
	}

	// Sequential latency (one warm-up pass, three measured).
	var lat []float64
	for pass := 0; pass < 4; pass++ {
		for _, q := range queries {
			t := nowNS()
			if _, err := co.Search(ctx, q.Text, k); err != nil {
				return row, err
			}
			if pass > 0 {
				lat = append(lat, float64(nowNS()-t)/1e3)
			}
		}
	}
	row.Sequential = summarize(lat)

	// Throughput with 16 clients, no cache.
	var mu sync.Mutex
	var tl []float64
	var done atomic.Int64
	stop := time.Now().Add(time.Duration(seconds) * time.Second)
	var wg sync.WaitGroup
	start := time.Now()
	for c := 0; c < 16; c++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			var local []float64
			for time.Now().Before(stop) {
				q := queries[rng.Intn(len(queries))]
				t := nowNS()
				if _, err := co.Search(ctx, q.Text, k); err != nil {
					return
				}
				local = append(local, float64(nowNS()-t)/1e3)
				done.Add(1)
			}
			mu.Lock()
			tl = append(tl, local...)
			mu.Unlock()
		}(int64(c))
	}
	wg.Wait()
	row.ThroughputQPS = float64(done.Load()) / time.Since(start).Seconds()
	row.ThroughputLat = summarize(tl)

	// Cache: Zipf-popular queries through a cached coordinator.
	cc, err := mk(4096)
	if err != nil {
		return row, err
	}
	rng := rand.New(rand.NewSource(1))
	zipf := rand.NewZipf(rng, 1.1, 1, uint64(len(queries)-1))
	var cl []float64
	for i := 0; i < 5000; i++ {
		q := queries[zipf.Uint64()]
		t := nowNS()
		if _, err := cc.Search(ctx, q.Text, k); err != nil {
			return row, err
		}
		cl = append(cl, float64(nowNS()-t)/1e3)
	}
	hits, misses, _ := cc.CacheStats()
	row.CachedLatency = summarize(cl)
	row.CacheHitRatio = float64(hits) / float64(hits+misses)
	return row, nil
}
