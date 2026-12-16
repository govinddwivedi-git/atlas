package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

var vocab = strings.Fields(`kernel buffer thread socket parser compiler garbage collector channel mutex
 pointer stack heap queue cache index query shard replica latency throughput network packet protocol
 database transaction commit rollback schema cursor lexer token syntax runtime module package library
 function variable closure iterator generator coroutine scheduler allocator`)

func randText(rng *rand.Rand, n int) string {
	w := make([]string, n)
	for i := range w {
		// Skewed so some terms are common and some rare.
		w[i] = vocab[int(float64(len(vocab))*rng.Float64()*rng.Float64())]
	}
	return strings.Join(w, " ")
}

func randDocs(rng *rand.Rand, prefix string, n int) []Doc {
	docs := make([]Doc, n)
	for i := range docs {
		docs[i] = Doc{ID: fmt.Sprintf("%s%04d", prefix, i), Title: randText(rng, rng.Intn(5)), Text: randText(rng, 5+rng.Intn(60))}
	}
	return docs
}

// flaky wraps a shard handler so tests can slow it, break it, or count calls.
type flaky struct {
	h     http.Handler
	delay atomic.Int64 // nanoseconds
	fail  atomic.Bool
	calls sync.Map // path -> *atomic.Int64
}

func (f *flaky) count(path string) int64 {
	if v, ok := f.calls.Load(path); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v, _ := f.calls.LoadOrStore(r.URL.Path, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
	if d := f.delay.Load(); d > 0 {
		time.Sleep(time.Duration(d))
	}
	if f.fail.Load() {
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	f.h.ServeHTTP(w, r)
}

type testCluster struct {
	co      *Coordinator
	shards  [][]*Shard
	servers [][]*httptest.Server
	flaky   [][]*flaky
	opts    ShardOptions
}

func newCluster(t *testing.T, nShards, nReplicas int, cfg Config) *testCluster {
	t.Helper()
	root := t.TempDir()
	tc := &testCluster{opts: ShardOptions{
		Analyzer: analysis.Options{Identifiers: false, CamelCase: true},
		Params:   search.Params{K1: 1.2, B: 0.75, TitleBoost: 0.3},
		Merge:    index.MergePolicy{Factor: 3, FloorDocs: 50},
	}}
	cfg.Shards = nil
	for i := 0; i < nShards; i++ {
		var urls []string
		var ss []*Shard
		var sv []*httptest.Server
		var fl []*flaky
		for r := 0; r < nReplicas; r++ {
			s, err := OpenShard(ShardDir(root, i, r), tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			f := &flaky{h: s.Handler()}
			srv := httptest.NewServer(f)
			t.Cleanup(func() { s.Close() }) // runs after srv.Close (cleanups are LIFO)
			t.Cleanup(srv.Close)
			ss, sv, fl = append(ss, s), append(sv, srv), append(fl, f)
			urls = append(urls, srv.URL)
		}
		tc.shards, tc.servers, tc.flaky = append(tc.shards, ss), append(tc.servers, sv), append(tc.flaky, fl)
		cfg.Shards = append(cfg.Shards, urls)
	}
	co, err := NewCoordinator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tc.co = co
	return tc
}

// reference is a single index over docs, searched with the same code a shard
// uses, for comparison.
type reference struct {
	mem *index.Mem
	an  *analysis.Analyzer
	p   search.Params
}

func newReference(t *testing.T, opts ShardOptions, docs []Doc) *reference {
	an := analysis.New(opts.Analyzer)
	m := index.NewMem()
	for _, d := range docs {
		if _, err := m.Add(index.Document{ExtID: d.ID, Title: an.Analyze(d.Title), Body: an.Analyze(d.Text)}); err != nil {
			t.Fatal(err)
		}
	}
	return &reference{m, an, opts.Params}
}

func (r *reference) search(text string, k int) []Hit {
	q := search.NewQuery(r.mem, r.an, text)
	res := search.Run(search.AlgoExhaustive, r.mem, search.CollectStats(r.mem, q.Keys), r.p, q, k)
	out := make([]Hit, len(res.Hits))
	for i, h := range res.Hits {
		out[i] = Hit{ID: h.ExtID, Score: h.Score}
	}
	return out
}

func randQuery(rng *rand.Rand, docs []Doc) string {
	if rng.Intn(4) == 0 { // a phrase that really occurs somewhere
		d := docs[rng.Intn(len(docs))]
		w := strings.Fields(d.Text)
		if len(w) >= 3 {
			i := rng.Intn(len(w) - 1)
			return fmt.Sprintf(`"%s %s" %s`, w[i], w[i+1], vocab[rng.Intn(len(vocab))])
		}
	}
	return randText(rng, 1+rng.Intn(4))
}

func sameHits(t *testing.T, label string, got, want []Hit) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d hits, want %d\n got %v\nwant %v", label, len(got), len(want), got, want)
	}
	for i := range got {
		if got[i] != want[i] { // == on float64: bit-identical scores
			t.Fatalf("%s: hit %d = %v, want %v", label, i, got[i], want[i])
		}
	}
}

func load(t *testing.T, tc *testCluster, docs []Doc, batch int) {
	t.Helper()
	for i := 0; i < len(docs); i += batch {
		if _, err := tc.co.Apply(context.Background(), docs[i:min(len(docs), i+batch)], nil); err != nil {
			t.Fatal(err)
		}
	}
}

// The merged answer of any number of shards equals a single index, score for
// score, for every algorithm, with phrases, at several k.
func TestShardedSearchEqualsSingleIndex(t *testing.T) {
	rng := rand.New(rand.NewSource(81))
	docs := randDocs(rng, "d", 400)
	for _, nShards := range []int{1, 2, 3, 5} {
		for _, algo := range []string{"exhaustive", "wand", "bmw"} {
			t.Run(fmt.Sprintf("shards=%d/%s", nShards, algo), func(t *testing.T) {
				tc := newCluster(t, nShards, 1, Config{Algo: algo})
				load(t, tc, docs, 60) // several segments per shard
				ref := newReference(t, tc.opts, docs)
				r := rand.New(rand.NewSource(int64(nShards)))
				for q := 0; q < 40; q++ {
					text := randQuery(r, docs)
					k := []int{1, 5, 10, 50}[r.Intn(4)]
					res, err := tc.co.Search(context.Background(), text, k)
					if err != nil {
						t.Fatal(err)
					}
					sameHits(t, fmt.Sprintf("%q k=%d", text, k), res.Hits, ref.search(text, k))
				}
			})
		}
	}
}

func TestReplicaFailoverAndPartialResults(t *testing.T) {
	rng := rand.New(rand.NewSource(82))
	docs := randDocs(rng, "d", 200)
	tc := newCluster(t, 2, 2, Config{Algo: "wand", Timeout: 500 * time.Millisecond, DownFor: time.Minute})
	load(t, tc, docs, 100)
	ref := newReference(t, tc.opts, docs)
	check := func(label string) {
		for _, text := range []string{"kernel buffer", `"garbage collector"`, "thread"} {
			res, err := tc.co.Search(context.Background(), text, 10)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			if res.Partial {
				t.Fatalf("%s: partial", label)
			}
			sameHits(t, label+" "+text, res.Hits, ref.search(text, 10))
		}
	}
	check("all healthy")
	tc.servers[0][0].Close() // one replica of shard 0 dies
	check("replica 0/0 down")
	tc.flaky[1][1].fail.Store(true) // and one of shard 1 starts erroring
	check("replica 0/0 down, 1/1 erroring")

	// Shard 1 loses its last working replica.
	tc.servers[1][0].Close()
	if _, err := tc.co.Search(context.Background(), "kernel", 10); err == nil {
		t.Fatal("search succeeded with a whole shard missing and AllowPartial off")
	}
	tc.co.cfg.AllowPartial = true
	res, err := tc.co.Search(context.Background(), "kernel buffer", 10)
	if err != nil || !res.Partial || fmt.Sprint(res.FailedShards) != "[1]" {
		t.Fatalf("partial result: %+v %v", res, err)
	}
	for _, h := range res.Hits {
		if ShardFor(h.ID, 2) != 0 {
			t.Fatalf("partial result contains %s from the missing shard", h.ID)
		}
	}
	if len(res.Hits) == 0 {
		t.Fatal("partial result is empty")
	}
}

func TestSlowReplicaTimesOutAndFallsBack(t *testing.T) {
	rng := rand.New(rand.NewSource(83))
	docs := randDocs(rng, "d", 100)
	tc := newCluster(t, 1, 2, Config{Algo: "wand", Timeout: 150 * time.Millisecond})
	load(t, tc, docs, 100)
	ref := newReference(t, tc.opts, docs)
	tc.flaky[0][0].delay.Store(int64(2 * time.Second))
	tc.flaky[0][1].delay.Store(0)
	start := time.Now()
	for i := 0; i < 4; i++ { // round-robin means the slow replica is tried first at least once
		res, err := tc.co.Search(context.Background(), fmt.Sprintf("kernel buffer %s", vocab[i]), 5)
		if err != nil {
			t.Fatal(err)
		}
		sameHits(t, "slow replica", res.Hits, ref.search(fmt.Sprintf("kernel buffer %s", vocab[i]), 5))
	}
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Fatalf("4 queries took %v: the slow replica was waited for", el)
	}
}

func TestWritesMatchModelAfterCompaction(t *testing.T) {
	rng := rand.New(rand.NewSource(84))
	tc := newCluster(t, 3, 2, Config{Algo: "wand"})
	ctx := context.Background()
	model := map[string]Doc{}
	apply := func(add []Doc, del []string) {
		if _, err := tc.co.Apply(ctx, add, del); err != nil {
			t.Fatal(err)
		}
		for _, id := range del {
			delete(model, id)
		}
		for _, d := range add {
			model[d.ID] = d
		}
	}
	apply(randDocs(rng, "a", 150), nil)
	apply(randDocs(rng, "b", 150), nil)
	// Updates (same IDs, new text), deletes, a mixed batch.
	upd := randDocs(rng, "a", 40)
	apply(upd, nil)
	var del []string
	for i := 0; i < 50; i++ {
		del = append(del, fmt.Sprintf("b%04d", i*2))
	}
	apply(nil, del)
	apply(randDocs(rng, "c", 30), []string{"a0100", "nonexistent"})

	if err := tc.co.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	var live []Doc
	for _, d := range model {
		live = append(live, d)
	}
	ref := newReference(t, tc.opts, live)
	for q := 0; q < 40; q++ {
		text := randQuery(rng, live)
		res, err := tc.co.Search(ctx, text, 20)
		if err != nil {
			t.Fatal(err)
		}
		sameHits(t, fmt.Sprintf("%q", text), res.Hits, ref.search(text, 20))
	}
	// Replicas of a shard hold the same documents.
	total := 0
	for i := range tc.shards {
		a, b := tc.shards[i][0].Info(), tc.shards[i][1].Info()
		if a.Live != b.Live || a.Segments != 1 || b.Segments != 1 {
			t.Fatalf("shard %d replicas differ or not compacted: %+v %+v", i, a, b)
		}
		total += a.Live
	}
	if total != len(model) {
		t.Fatalf("shards hold %d live documents, model %d", total, len(model))
	}
}

func TestFailedWriteMarksReplicaStale(t *testing.T) {
	rng := rand.New(rand.NewSource(85))
	tc := newCluster(t, 1, 2, Config{Algo: "wand"})
	load(t, tc, randDocs(rng, "a", 50), 50)
	tc.flaky[0][1].fail.Store(true)
	if _, err := tc.co.Apply(context.Background(), randDocs(rng, "b", 10), nil); err == nil {
		t.Fatal("write error not reported")
	}
	tc.flaky[0][1].fail.Store(false) // healthy again, but it missed a write
	before := tc.flaky[0][1].count("/stats")
	for i := 0; i < 6; i++ {
		res, err := tc.co.Search(context.Background(), "kernel", 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range res.Hits {
			found = found || strings.HasPrefix(h.ID, "b")
		}
		_ = found
	}
	if tc.flaky[0][1].count("/stats") != before {
		t.Fatal("a stale replica was read from")
	}
	if tc.shards[0][0].Info().Live != 60 {
		t.Fatalf("healthy replica holds %d docs", tc.shards[0][0].Info().Live)
	}
}

func TestCacheHitsInvalidationAndSingleflight(t *testing.T) {
	rng := rand.New(rand.NewSource(86))
	docs := randDocs(rng, "d", 100)
	tc := newCluster(t, 2, 1, Config{Algo: "wand", CacheSize: 16, CacheTTL: time.Minute})
	load(t, tc, docs, 100)
	ctx := context.Background()
	r1, _ := tc.co.Search(ctx, "kernel buffer", 5)
	r2, _ := tc.co.Search(ctx, "kernel buffer", 5)
	if r1.Cached || !r2.Cached {
		t.Fatalf("cached flags %v %v", r1.Cached, r2.Cached)
	}
	sameHits(t, "cached", r2.Hits, r1.Hits)
	rpcs := tc.flaky[0][0].count("/search")
	if h, m, _ := tc.co.CacheStats(); h != 1 || m != 1 {
		t.Fatalf("cache stats %d/%d", h, m)
	}

	// A write through the coordinator invalidates.
	if _, err := tc.co.Apply(ctx, []Doc{{ID: "new", Title: "kernel kernel buffer", Text: "kernel buffer kernel"}}, nil); err != nil {
		t.Fatal(err)
	}
	r3, _ := tc.co.Search(ctx, "kernel buffer", 5)
	if r3.Cached || tc.flaky[0][0].count("/search") == rpcs {
		t.Fatal("stale cached answer served after a write")
	}
	found := false
	for _, h := range r3.Hits {
		found = found || h.ID == "new"
	}
	if !found {
		t.Fatalf("new document missing after write: %v", r3.Hits)
	}

	// A write made directly on a shard (not via the coordinator) is noticed by CheckGenerations.
	r4, _ := tc.co.Search(ctx, "kernel buffer", 5)
	if !r4.Cached {
		t.Fatal("expected a cache hit")
	}
	if _, err := tc.shards[ShardFor("new", 2)][0].Commit(CommitReq{Delete: []string{"new"}}); err != nil {
		t.Fatal(err)
	}
	tc.co.CheckGenerations(ctx)
	if r5, _ := tc.co.Search(ctx, "kernel buffer", 5); r5.Cached {
		t.Fatal("cache not invalidated by a generation change behind the coordinator's back")
	}

	// Concurrent identical queries run once.
	before := tc.flaky[0][0].count("/stats")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tc.co.Search(ctx, "socket parser protocol", 5); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := tc.flaky[0][0].count("/stats") - before; n > 3 { // allows a few that raced past the flight map
		t.Fatalf("%d stats RPCs for 20 identical concurrent queries", n)
	}
}

func TestCacheUnit(t *testing.T) {
	c := newResultCache(2, time.Minute)
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	c.put("a", 1, Result{Candidates: 1})
	c.put("b", 1, Result{Candidates: 2})
	if _, ok := c.get("a", 1); !ok {
		t.Fatal("miss")
	}
	c.put("c", 1, Result{}) // evicts b (least recently used), not a
	if _, ok := c.get("b", 1); ok {
		t.Fatal("LRU did not evict b")
	}
	if _, ok := c.get("a", 2); ok { // epoch changed
		t.Fatal("entry of an old epoch served")
	}
	c.put("d", 3, Result{})
	now = now.Add(2 * time.Minute)
	if _, ok := c.get("d", 3); ok {
		t.Fatal("expired entry served")
	}
}

func TestShardRejectsBadRequests(t *testing.T) {
	rng := rand.New(rand.NewSource(87))
	tc := newCluster(t, 1, 1, Config{})
	load(t, tc, randDocs(rng, "a", 10), 10)
	s := tc.shards[0][0]
	if _, err := s.Search(SearchReq{Text: "kernel", K: 5, Algo: "nope"}); err == nil {
		t.Error("unknown algorithm accepted")
	}
	if _, err := s.Search(SearchReq{Text: "kernel", K: 5, Keys: []KeyJSON{{1, "kernel"}}}); err == nil {
		t.Error("mismatched df accepted")
	}
	if _, err := s.Search(SearchReq{Text: "kernel", K: 5, Keys: []KeyJSON{{1, "other"}}, DF: []uint64{1}}); err == nil {
		t.Error("keys that differ from the shard's analysis accepted")
	}
	resp, err := http.Get(tc.servers[0][0].URL + "/stats")
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /stats: %v %v", resp, err)
	}
	if _, err := NewCoordinator(Config{Shards: [][]string{{}}}); err == nil {
		t.Error("shard without replicas accepted")
	}
}

func TestCoordinatorHTTPAPI(t *testing.T) {
	tc := newCluster(t, 2, 1, Config{Algo: "wand", CacheSize: 8})
	srv := httptest.NewServer(tc.co.Handler())
	defer srv.Close()
	post := func(path, body string) (*http.Response, string) {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return resp, b.String()
	}
	if resp, body := post("/write", `{"docs":[{"id":"x1","title":"Kernel notes","text":"the kernel scheduler and the allocator"},{"id":"x2","text":"garbage collector pauses"}]}`); resp.StatusCode != 200 {
		t.Fatalf("write: %s %s", resp.Status, body)
	}
	get := func(u string) (int, string) {
		resp, err := http.Get(srv.URL + u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return resp.StatusCode, b.String()
	}
	if code, body := get("/search?q=kernel+scheduler&k=5"); code != 200 || !strings.Contains(body, `"x1"`) || strings.Contains(body, `"x2"`) {
		t.Fatalf("search: %d %s", code, body)
	}
	for _, bad := range []string{"/search", "/search?q=a&k=0", "/search?q=a&k=101", "/search?q=a&k=x", "/search?q=" + strings.Repeat("a", 1001)} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", bad, code)
		}
	}
	if resp, _ := post("/write", `{"docs": not json`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad json: %s", resp.Status)
	}
	if code, _ := get("/write"); code != http.StatusMethodNotAllowed {
		t.Errorf("GET /write: %d", code)
	}
	if resp, _ := post("/compact", ""); resp.StatusCode != 200 {
		t.Errorf("compact: %s", resp.Status)
	}
	if code, body := get("/cache"); code != 200 || !strings.Contains(body, "hits") {
		t.Errorf("cache: %d %s", code, body)
	}
}

func TestOverloadIsShedNotQueued(t *testing.T) {
	rng := rand.New(rand.NewSource(88))
	tc := newCluster(t, 1, 1, Config{Algo: "wand", MaxInflight: 2})
	load(t, tc, randDocs(rng, "a", 50), 50)
	tc.flaky[0][0].delay.Store(int64(300 * time.Millisecond))
	var wg sync.WaitGroup
	var shed, ok atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tc.co.Search(context.Background(), "kernel buffer", 5)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrOverloaded):
				shed.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() < 2 || shed.Load() == 0 || ok.Load()+shed.Load() != 8 {
		t.Fatalf("ok %d shed %d", ok.Load(), shed.Load())
	}
	if tc.co.Shed.Load() != uint64(shed.Load()) {
		t.Fatal("Shed counter")
	}
	// Once the burst is over the coordinator serves normally again.
	tc.flaky[0][0].delay.Store(0)
	if _, err := tc.co.Search(context.Background(), "kernel", 5); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(tc.co.Handler())
	defer srv.Close()
	tc.co.cfg.MaxInflight = 1
	tc.co.inflight.Store(5) // pretend a burst is running
	resp, _ := http.Get(srv.URL + "/search?q=kernel")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("status %d retry-after %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}
