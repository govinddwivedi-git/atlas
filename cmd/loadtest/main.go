// Command loadtest drives a real, multi-process Atlas cluster over HTTP with an
// open-loop load: requests are issued on a fixed schedule whatever the server
// does, and each latency is measured from the moment the request was
// *scheduled*, not sent. That avoids coordinated omission (a closed-loop client
// that waits for slow responses stops offering load exactly when the server is
// struggling, and so under-reports latency).
//
//	go run ./cmd/loadtest                     # builds cmd/cluster, runs the default matrix
//	go run ./cmd/loadtest -rates 200,400 -duration 5s
//
// For each configuration it starts shard and coordinator processes on loopback,
// loads SciFact through the coordinator, runs each rate step, and stops the
// processes it started (by handle, never by name). The load generator, the
// coordinator and the shards all share this machine's CPU, so the numbers
// describe this laptop, not a deployment.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/dataset"
	"github.com/govinddwivedi-git/atlas/internal/runinfo"
)

type Step struct {
	OfferedQPS  float64 `json:"offered_qps"`
	AchievedQPS float64 `json:"achieved_qps"`
	Sent        int     `json:"requests"`
	Errors      int     `json:"errors"`
	Dropped     int     `json:"dropped_client_overload"`
	P50MS       float64 `json:"p50_ms"`
	P95MS       float64 `json:"p95_ms"`
	P99MS       float64 `json:"p99_ms"`
	MaxMS       float64 `json:"max_ms"`
}

type ConfigResult struct {
	Name     string `json:"name"`
	Shards   int    `json:"shards"`
	Replicas int    `json:"replicas"`
	Cache    bool   `json:"cache"`
	Steps    []Step `json:"steps"`
}

type Report struct {
	runinfo.Info
	Duration string         `json:"step_duration"`
	Queries  int            `json:"distinct_queries"`
	Mix      string         `json:"query_mix"`
	Configs  []ConfigResult `json:"configs"`
	Note     string         `json:"note"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	beir := flag.String("beir", filepath.Join("data", "scifact"), "BEIR dataset directory")
	rates := flag.String("rates", "100,300,600,1000,1500", "offered query rates (per second), comma separated")
	dur := flag.Duration("duration", 8*time.Second, "length of each rate step")
	bin := flag.String("bin", "", "path to a built cmd/cluster binary (default: build one)")
	out := flag.String("out", "results", "directory for result files")
	configs := flag.String("configs", "1x1:nocache,4x1:nocache,4x1:cache", "shards x replicas : cache|nocache, comma separated")
	dump := flag.String("dump-queries", "", "write the query texts (one per line) to this file for the k6 script, then exit")
	flag.Parse()

	ds, err := dataset.Load(*beir)
	if err != nil {
		return err
	}
	train, err := ds.QueriesFor("train")
	if err != nil {
		return err
	}
	var qs []string
	for _, q := range train {
		qs = append(qs, q.Text)
	}
	if *dump != "" {
		return os.WriteFile(*dump, []byte(strings.Join(qs, "\n")+"\n"), 0o644)
	}
	var rs []float64
	for _, s := range strings.Split(*rates, ",") {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || f <= 0 {
			return fmt.Errorf("bad rate %q", s)
		}
		rs = append(rs, f)
	}
	exe := *bin
	if exe == "" {
		dir, err := os.MkdirTemp("", "atlas-loadtest-bin-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		exe = filepath.Join(dir, "cluster.exe")
		if runtime.GOOS != "windows" {
			exe = filepath.Join(dir, "cluster")
		}
		if b, err := exec.Command("go", "build", "-o", exe, "./cmd/cluster").CombinedOutput(); err != nil {
			return fmt.Errorf("building cmd/cluster: %v\n%s", err, b)
		}
	}

	rep := Report{
		Info: runinfo.Collect(), Duration: dur.String(), Queries: len(qs),
		Mix: "SciFact train queries (tuning split), Zipf(1.1) popularity, k=10",
		Note: "Open-loop: a request is scheduled every 1/rate seconds and its latency runs from the scheduled time, so queueing delay " +
			"is included (no coordinated omission). 'dropped' counts scheduled requests the load generator itself could not issue because " +
			"2000 were already in flight. Load generator, coordinator and shards are separate processes on one laptop sharing 8 threads; " +
			"each shard runs at most one replica here. SciFact is 5,183 documents, so this measures protocol and coordination overhead " +
			"more than retrieval work. One run per step; no repetition, so treat differences of a few percent as noise.",
	}
	if rep.PowerSource == "battery" {
		fmt.Fprintln(os.Stderr, "WARNING: running on battery; timings are not comparable with AC runs")
	}
	for _, spec := range strings.Split(*configs, ",") {
		var cfg ConfigResult
		var topo, cache string
		if _, err := fmt.Sscanf(strings.Replace(strings.Replace(spec, "x", " ", 1), ":", " ", 1), "%d %d %s", &cfg.Shards, &cfg.Replicas, &cache); err != nil {
			return fmt.Errorf("bad config %q (want 4x1:cache)", spec)
		}
		_ = topo
		cfg.Cache = cache == "cache"
		cfg.Name = spec
		fmt.Printf("\n== %s ==\n", spec)
		if err := runConfig(exe, *beir, ds, qs, rs, *dur, &cfg); err != nil {
			return err
		}
		rep.Configs = append(rep.Configs, cfg)
	}
	name, err := runinfo.WriteReport(*out, "bench_load", rep)
	if err != nil {
		return err
	}
	fmt.Println("wrote", name)
	return nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// procs tracks the child processes this run started, so only they are stopped.
type procs struct{ cmds []*exec.Cmd }

func (p *procs) start(exe string, args ...string) error {
	c := exec.Command(exe, args...)
	c.Stdout, c.Stderr = io.Discard, os.Stderr
	if err := c.Start(); err != nil {
		return err
	}
	p.cmds = append(p.cmds, c)
	return nil
}

func (p *procs) stop() {
	for _, c := range p.cmds {
		c.Process.Kill()
		c.Wait()
	}
}

func waitHTTP(u string) error {
	for i := 0; i < 100; i++ {
		if r, err := http.Get(u); err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s did not come up", u)
}

func runConfig(exe, beir string, ds *dataset.Dataset, qs []string, rates []float64, dur time.Duration, cfg *ConfigResult) error {
	root, err := os.MkdirTemp("", "atlas-loadtest-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	var ps procs
	defer ps.stop()
	var shardSpec []string
	for s := 0; s < cfg.Shards; s++ {
		var reps []string
		for r := 0; r < cfg.Replicas; r++ {
			port, err := freePort()
			if err != nil {
				return err
			}
			addr := fmt.Sprintf("127.0.0.1:%d", port)
			if err := ps.start(exe, "shard", "-dir", filepath.Join(root, fmt.Sprintf("s%d-r%d", s, r)), "-addr", addr); err != nil {
				return err
			}
			reps = append(reps, "http://"+addr)
		}
		shardSpec = append(shardSpec, strings.Join(reps, ","))
	}
	for _, spec := range shardSpec {
		for _, u := range strings.Split(spec, ",") {
			if err := waitHTTP(u + "/info"); err != nil {
				return err
			}
		}
	}
	port, err := freePort()
	if err != nil {
		return err
	}
	coord := fmt.Sprintf("127.0.0.1:%d", port)
	cache := "0"
	if cfg.Cache {
		cache = "4096"
	}
	if err := ps.start(exe, "coord", "-shards", strings.Join(shardSpec, ";"), "-addr", coord, "-cache", cache, "-cache-ttl", "1h", "-timeout", "10s"); err != nil {
		return err
	}
	base := "http://" + coord
	if err := waitHTTP(base + "/healthz"); err != nil {
		return err
	}
	if b, err := exec.Command(exe, "load", "-coord", base, "-beir", beir).CombinedOutput(); err != nil {
		return fmt.Errorf("load: %v\n%s", err, b)
	}

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2000, MaxConnsPerHost: 0}, Timeout: 30 * time.Second}
	// Check once that the service answers sensibly before measuring.
	if err := probe(client, base, qs[0]); err != nil {
		return err
	}
	for i, r := range rates {
		if i == 0 {
			step(client, base, qs, r, 2*time.Second) // warm-up, discarded
		}
		st := step(client, base, qs, r, dur)
		cfg.Steps = append(cfg.Steps, st)
		fmt.Printf("offered %6.0f qps: achieved %7.1f  errors %d  dropped %d  p50 %7.2f ms  p95 %7.2f ms  p99 %7.2f ms  max %8.2f ms\n",
			st.OfferedQPS, st.AchievedQPS, st.Errors, st.Dropped, st.P50MS, st.P95MS, st.P99MS, st.MaxMS)
	}
	return nil
}

func probe(c *http.Client, base, q string) error {
	resp, err := c.Get(base + "/search?k=10&q=" + url.QueryEscape(q))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var body struct {
		Hits []struct{ ID string } `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 200 || len(body.Hits) == 0 {
		return fmt.Errorf("probe query returned %s, %d hits, %v", resp.Status, len(body.Hits), err)
	}
	return nil
}

// step offers load at rate qps for dur and reports latency from scheduled time.
func step(c *http.Client, base string, qs []string, rate float64, dur time.Duration) Step {
	const maxInflight = 2000
	rng := rand.New(rand.NewSource(1))
	zipf := rand.NewZipf(rng, 1.1, 1, uint64(len(qs)-1))
	interval := time.Duration(float64(time.Second) / rate)
	total := int(rate * dur.Seconds())
	var mu sync.Mutex
	var lat []float64
	var errs, dropped atomic.Int64
	var inflight atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < total; i++ {
		sched := start.Add(time.Duration(i) * interval)
		if d := time.Until(sched); d > 0 {
			time.Sleep(d)
		}
		if inflight.Load() >= maxInflight {
			dropped.Add(1)
			continue
		}
		q := qs[zipf.Uint64()]
		inflight.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer inflight.Add(-1)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/search?k=10&q="+url.QueryEscape(q), nil)
			resp, err := c.Do(req)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					err = fmt.Errorf("status %d", resp.StatusCode)
				}
			}
			if err != nil {
				errs.Add(1)
				return
			}
			ms := float64(time.Since(sched).Microseconds()) / 1e3
			mu.Lock()
			lat = append(lat, ms)
			mu.Unlock()
		}()
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()
	st := Step{OfferedQPS: rate, Sent: total, Errors: int(errs.Load()), Dropped: int(dropped.Load())}
	if len(lat) > 0 {
		sort.Float64s(lat)
		st.AchievedQPS = float64(len(lat)) / elapsed
		st.P50MS, st.P95MS, st.P99MS, st.MaxMS = pct(lat, .50), pct(lat, .95), pct(lat, .99), lat[len(lat)-1]
	}
	return st
}

func pct(s []float64, p float64) float64 {
	rank := int(p*float64(len(s)) + 0.999999999)
	return s[min(max(rank, 1), len(s))-1]
}
