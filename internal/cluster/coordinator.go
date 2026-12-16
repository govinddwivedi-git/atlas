package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures a Coordinator.
type Config struct {
	// Shards[i] lists the base URLs of shard i's replicas.
	Shards [][]string
	// Timeout bounds one RPC to one replica. Default 2 s.
	Timeout time.Duration
	// Algo is the retrieval algorithm sent to shards ("wand" default).
	Algo string
	// AllowPartial returns the results of the shards that answered (flagged
	// Partial) when some shard has no working replica; otherwise that is an error.
	AllowPartial bool
	// DownFor is how long a replica that failed is skipped. Default 2 s.
	DownFor time.Duration
	// CacheSize is the number of cached queries (0 disables the cache).
	CacheSize int
	CacheTTL  time.Duration // default 30 s
	// MaxInflight bounds concurrently executing (uncached) searches; beyond it
	// Search fails fast with ErrOverloaded instead of queueing without limit.
	// 0 means unlimited.
	MaxInflight int
	Client      *http.Client
}

// Hit is a merged result.
type Hit struct {
	ID    string  `json:"id"`
	Score float64 `json:"score"`
}

// Result is the answer to one query.
type Result struct {
	Hits         []Hit `json:"hits"`
	Candidates   int   `json:"candidates"` // documents scored across shards
	Partial      bool  `json:"partial,omitempty"`
	FailedShards []int `json:"failed_shards,omitempty"`
	Cached       bool  `json:"cached,omitempty"`
}

type replica struct {
	url       string
	downUntil atomic.Int64 // unix nanos
	stale     atomic.Bool  // missed a write: never read from again (until restart)
}

type shardRef struct {
	replicas []*replica
	next     atomic.Uint64
}

// Coordinator fans queries out to shards and routes writes.
type Coordinator struct {
	cfg    Config
	shards []*shardRef
	client *http.Client
	cache  *resultCache
	epoch  atomic.Uint64
	wmu    sync.Mutex // writes are applied in one order on every replica

	gmu  sync.Mutex
	gens map[string]uint64 // replica URL -> last generation seen

	flight sync.Map // query key -> *call (in-flight de-duplication)

	inflight atomic.Int64
	Shed     atomic.Uint64 // searches rejected by MaxInflight
}

// ErrOverloaded is returned when MaxInflight searches are already running.
var ErrOverloaded = errors.New("cluster: overloaded")

type call struct {
	done chan struct{}
	res  Result
	err  error
}

// NewCoordinator validates cfg and returns a coordinator.
func NewCoordinator(cfg Config) (*Coordinator, error) {
	if len(cfg.Shards) == 0 {
		return nil, errors.New("cluster: no shards")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.DownFor == 0 {
		cfg.DownFor = 2 * time.Second
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = 30 * time.Second
	}
	c := &Coordinator{cfg: cfg, client: cfg.Client, gens: map[string]uint64{}}
	if c.client == nil {
		c.client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	}
	for i, urls := range cfg.Shards {
		if len(urls) == 0 {
			return nil, fmt.Errorf("cluster: shard %d has no replicas", i)
		}
		s := &shardRef{}
		for _, u := range urls {
			s.replicas = append(s.replicas, &replica{url: strings.TrimRight(u, "/")})
		}
		c.shards = append(c.shards, s)
	}
	if cfg.CacheSize > 0 {
		c.cache = newResultCache(cfg.CacheSize, cfg.CacheTTL)
	}
	return c, nil
}

// ShardFor is the shard an external ID belongs to.
func ShardFor(id string, shards int) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	return int(h.Sum32() % uint32(shards))
}

// rpc posts req to path on one replica and decodes the answer.
func (c *Coordinator) rpc(ctx context.Context, r *replica, method, path string, req, resp any) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	var body io.Reader
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	hr, err := http.NewRequestWithContext(ctx, method, r.url+path, body)
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	hres, err := c.client.Do(hr)
	if err != nil {
		return err
	}
	defer hres.Body.Close()
	if hres.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(hres.Body, 512))
		return fmt.Errorf("%s%s: %s: %s", r.url, path, hres.Status, bytes.TrimSpace(msg))
	}
	return json.NewDecoder(hres.Body).Decode(resp)
}

// call runs fn against the shard's replicas, round-robin, until one succeeds.
// A replica that fails is skipped for DownFor; if every replica is marked down
// they are all tried anyway (a down mark is a hint, not a verdict).
func (c *Coordinator) callShard(ctx context.Context, s *shardRef, fn func(*replica) error) error {
	n := len(s.replicas)
	start := int(s.next.Add(1)-1) % n
	now := time.Now().UnixNano()
	var order []*replica
	var downed []*replica
	for i := 0; i < n; i++ {
		r := s.replicas[(start+i)%n]
		switch {
		case r.stale.Load():
		case r.downUntil.Load() > now:
			downed = append(downed, r)
		default:
			order = append(order, r)
		}
	}
	order = append(order, downed...)
	if len(order) == 0 {
		return errors.New("no usable replica")
	}
	var errs []string
	for _, r := range order {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := fn(r)
		if err == nil {
			r.downUntil.Store(0)
			return nil
		}
		r.downUntil.Store(time.Now().Add(c.cfg.DownFor).UnixNano())
		errs = append(errs, err.Error())
	}
	return errors.New(strings.Join(errs, "; "))
}

func (c *Coordinator) observe(url string, gen uint64) {
	c.gmu.Lock()
	old, seen := c.gens[url]
	c.gens[url] = gen
	c.gmu.Unlock()
	if seen && old != gen {
		c.epoch.Add(1)
	}
}

// Search returns the global top k for text. Phrases in double quotes are
// supported exactly as in a single index.
func (c *Coordinator) Search(ctx context.Context, text string, k int) (Result, error) {
	if k <= 0 {
		return Result{Hits: []Hit{}}, nil
	}
	key := fmt.Sprintf("%d|%s|%s", k, c.cfg.Algo, text)
	if c.cache != nil {
		if res, ok := c.cache.get(key, c.epoch.Load()); ok {
			res.Cached = true
			return res, nil
		}
		// Concurrent identical queries share one execution.
		cl := &call{done: make(chan struct{})}
		if prev, loaded := c.flight.LoadOrStore(key, cl); loaded {
			p := prev.(*call)
			select {
			case <-p.done:
				return p.res, p.err
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}
		epoch := c.epoch.Load()
		cl.res, cl.err = c.search(ctx, text, k)
		if cl.err == nil && !cl.res.Partial && epoch == c.epoch.Load() {
			c.cache.put(key, epoch, cl.res)
		}
		c.flight.Delete(key)
		close(cl.done)
		return cl.res, cl.err
	}
	return c.search(ctx, text, k)
}

func (c *Coordinator) search(ctx context.Context, text string, k int) (Result, error) {
	if max := int64(c.cfg.MaxInflight); max > 0 {
		if c.inflight.Add(1) > max {
			c.inflight.Add(-1)
			c.Shed.Add(1)
			return Result{}, ErrOverloaded
		}
		defer c.inflight.Add(-1)
	}
	n := len(c.shards)
	type stat struct {
		resp StatsResp
		err  error
	}
	stats := make([]stat, n)
	var wg sync.WaitGroup
	for i, s := range c.shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stats[i].err = c.callShard(ctx, s, func(r *replica) error {
				err := c.rpc(ctx, r, http.MethodPost, "/stats", StatsReq{Text: text}, &stats[i].resp)
				if err == nil {
					c.observe(r.url, stats[i].resp.Generation)
				}
				return err
			})
		}()
	}
	wg.Wait()

	var failed []int
	var global SearchReq
	var keys []KeyJSON
	first := true
	for i := range stats {
		if stats[i].err != nil {
			failed = append(failed, i)
			continue
		}
		sr := stats[i].resp
		if first {
			keys = sr.Keys
			global.DF = make([]uint64, len(keys))
			first = false
		} else if !sameKeys(keys, sr.Keys) {
			return Result{}, fmt.Errorf("cluster: shards analyzed the query differently (shard %d)", i)
		}
		global.NumDocs += sr.NumDocs
		for f := range global.TotalLen {
			global.TotalLen[f] += sr.TotalLen[f]
		}
		for j, d := range sr.DF {
			global.DF[j] += d
		}
	}
	if len(failed) > 0 && !c.cfg.AllowPartial {
		return Result{}, fmt.Errorf("cluster: shard(s) %v unavailable: %v", failed, stats[failed[0]].err)
	}
	if first {
		return Result{}, errors.New("cluster: no shard answered")
	}
	if len(keys) == 0 {
		return Result{Hits: []Hit{}, Partial: len(failed) > 0, FailedShards: failed}, nil
	}
	global.Text, global.K, global.Algo, global.Keys = text, k, c.cfg.Algo, keys

	type answer struct {
		resp SearchResp
		err  error
	}
	answers := make([]answer, n)
	for i, s := range c.shards {
		if stats[i].err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i].err = c.callShard(ctx, s, func(r *replica) error {
				err := c.rpc(ctx, r, http.MethodPost, "/search", global, &answers[i].resp)
				if err == nil {
					c.observe(r.url, answers[i].resp.Generation)
				}
				return err
			})
		}()
	}
	wg.Wait()

	var all []Hit
	res := Result{}
	for i := range answers {
		if stats[i].err != nil {
			continue
		}
		if answers[i].err != nil {
			failed = append(failed, i)
			if !c.cfg.AllowPartial {
				return Result{}, fmt.Errorf("cluster: shard %d failed: %v", i, answers[i].err)
			}
			continue
		}
		res.Candidates += answers[i].resp.DocsScored
		for _, h := range answers[i].resp.Hits {
			all = append(all, Hit{ID: h.ID, Score: h.Score})
		}
	}
	// The same total order as a single index: score desc, then ID asc.
	sort.Slice(all, func(a, b int) bool {
		if all[a].Score != all[b].Score {
			return all[a].Score > all[b].Score
		}
		return all[a].ID < all[b].ID
	})
	if len(all) > k {
		all = all[:k]
	}
	sort.Ints(failed)
	res.Hits, res.Partial, res.FailedShards = all, len(failed) > 0, failed
	if res.Hits == nil {
		res.Hits = []Hit{}
	}
	return res, nil
}

func sameKeys(a, b []KeyJSON) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Doc is a document to add.
type Doc = DocJSON

// WriteResult sums what the shards did.
type WriteResult struct {
	Added, Deleted, Missing int
}

// Apply adds docs (upserting: an existing document with the same ID is
// replaced, atomically per shard) and deletes ids. Every replica of a shard
// applies the same commit; operations are applied one at a time so replicas see
// the same order. A replica that fails a write is marked stale and not read
// from again until the coordinator restarts and the replica is re-synced from a
// healthy copy (there is no replication log; see DESIGN.md).
func (c *Coordinator) Apply(ctx context.Context, docs []Doc, del []string) (WriteResult, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	n := len(c.shards)
	reqs := make([]CommitReq, n)
	last := map[string]int{}
	for i, d := range docs {
		last[d.ID] = i // a later version of the same ID wins
	}
	for i, d := range docs {
		if last[d.ID] != i {
			continue
		}
		s := ShardFor(d.ID, n)
		reqs[s].Docs = append(reqs[s].Docs, d)
		reqs[s].Delete = append(reqs[s].Delete, d.ID)
	}
	for _, id := range del {
		if _, readded := last[id]; readded {
			continue
		}
		s := ShardFor(id, n)
		reqs[s].Delete = append(reqs[s].Delete, id)
	}
	var out WriteResult
	counted := make([]bool, n)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for i := range reqs {
		if len(reqs[i].Docs) == 0 && len(reqs[i].Delete) == 0 {
			continue
		}
		for _, r := range c.shards[i].replicas {
			if r.stale.Load() {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				var resp CommitResp
				// Writes can be slow (they build a segment); use a longer deadline.
				wctx, cancel := context.WithTimeout(ctx, 10*c.cfg.Timeout)
				defer cancel()
				err := c.rpcNoTimeout(wctx, r, "/commit", reqs[i], &resp)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					r.stale.Store(true)
					if firstErr == nil {
						firstErr = fmt.Errorf("cluster: write to %s failed (replica now stale): %w", r.url, err)
					}
					return
				}
				if !counted[i] { // replicas agree; count each shard once
					counted[i] = true
					out.Added += resp.Added
					out.Deleted += resp.Deleted
					out.Missing += resp.Missing
				}
				c.observe(r.url, resp.Generation)
			}()
		}
	}
	wg.Wait()
	c.epoch.Add(1) // cached answers predate this write
	return out, firstErr
}

func (c *Coordinator) rpcNoTimeout(ctx context.Context, r *replica, path string, req, resp any) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	hres, err := c.client.Do(hr)
	if err != nil {
		return err
	}
	defer hres.Body.Close()
	if hres.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(hres.Body, 512))
		return fmt.Errorf("%s: %s", hres.Status, bytes.TrimSpace(msg))
	}
	return json.NewDecoder(hres.Body).Decode(resp)
}

// Compact asks every replica to merge its segments into one.
func (c *Coordinator) Compact(ctx context.Context) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var firstErr error
	for _, s := range c.shards {
		for _, r := range s.replicas {
			if r.stale.Load() {
				continue
			}
			var resp InfoResp
			if err := c.rpcNoTimeout(ctx, r, "/compact", struct{}{}, &resp); err != nil && firstErr == nil {
				firstErr = err
			}
			c.observe(r.url, resp.Generation)
		}
	}
	c.epoch.Add(1)
	return firstErr
}

// CheckGenerations asks one replica per shard for its generation, so a change
// made behind the coordinator's back invalidates the cache. Run it on a timer
// to bound how stale a cached answer can be.
func (c *Coordinator) CheckGenerations(ctx context.Context) {
	for _, s := range c.shards {
		_ = c.callShard(ctx, s, func(r *replica) error {
			var info InfoResp
			if err := c.rpc(ctx, r, http.MethodGet, "/info", nil, &info); err != nil {
				return err
			}
			c.observe(r.url, info.Generation)
			return nil
		})
	}
}

// CacheStats reports cache hits, misses and size.
func (c *Coordinator) CacheStats() (hits, misses uint64, size int) {
	if c.cache == nil {
		return
	}
	return c.cache.stats()
}
