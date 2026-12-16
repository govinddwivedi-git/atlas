package cluster

import (
	"container/list"
	"sync"
	"time"
)

// resultCache is an LRU with a TTL. Entries also carry the cluster epoch they
// were computed in; an epoch change (a write, or a shard reporting a new
// generation) makes older entries invalid without scanning them.
type resultCache struct {
	mu   sync.Mutex
	max  int
	ttl  time.Duration
	ll   *list.List
	m    map[string]*list.Element
	now  func() time.Time
	hits uint64
	miss uint64
}

type cacheEntry struct {
	key     string
	val     Result
	epoch   uint64
	expires time.Time
}

func newResultCache(max int, ttl time.Duration) *resultCache {
	return &resultCache{max: max, ttl: ttl, ll: list.New(), m: map[string]*list.Element{}, now: time.Now}
}

func (c *resultCache) get(key string, epoch uint64) (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		e := el.Value.(*cacheEntry)
		if e.epoch == epoch && c.now().Before(e.expires) {
			c.ll.MoveToFront(el)
			c.hits++
			return e.val, true
		}
		c.ll.Remove(el)
		delete(c.m, key)
	}
	c.miss++
	return Result{}, false
}

func (c *resultCache) put(key string, epoch uint64, v Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.ll.Remove(el)
		delete(c.m, key)
	}
	c.m[key] = c.ll.PushFront(&cacheEntry{key: key, val: v, epoch: epoch, expires: c.now().Add(c.ttl)})
	for c.ll.Len() > c.max {
		last := c.ll.Back()
		c.ll.Remove(last)
		delete(c.m, last.Value.(*cacheEntry).key)
	}
}

func (c *resultCache) stats() (hits, misses uint64, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.miss, c.ll.Len()
}
