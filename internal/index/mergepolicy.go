package index

import (
	"fmt"
	"os"
	"path/filepath"
)

// SegInfo is what the merge policy knows about a segment.
type SegInfo struct {
	Docs    int // including deleted
	Deleted int
}

// Live is the number of documents not deleted.
func (s SegInfo) Live() int { return s.Docs - s.Deleted }

// MergePolicy tunes ChooseMerge.
type MergePolicy struct {
	// Factor is how many same-sized segments are merged at once (and the size
	// ratio between tiers). Default 4.
	Factor int
	// FloorDocs: segments with fewer live documents all count as one tier.
	// Default 1000.
	FloorDocs int
	// MaxDeleteRatio: a segment with a larger share of deleted documents is
	// rewritten to reclaim the space. Default 0.3.
	MaxDeleteRatio float64
}

func (p MergePolicy) withDefaults() MergePolicy {
	if p.Factor < 2 {
		p.Factor = 4
	}
	if p.FloorDocs < 1 {
		p.FloorDocs = 1000
	}
	if p.MaxDeleteRatio <= 0 {
		p.MaxDeleteRatio = 0.3
	}
	return p
}

func (p MergePolicy) tier(live int) int {
	t, size := 0, p.FloorDocs
	for live > size {
		size *= p.Factor
		t++
	}
	return t
}

// ChooseMerge picks a window [start,end) of adjacent segments to merge, or
// ok=false when the index is in good shape. Only adjacent segments are merged
// so the manifest order, and with it DocID order, stays the arrival order.
//
// Rules, in priority order:
//  1. A segment whose deleted share exceeds MaxDeleteRatio is rewritten
//     on its own, which reclaims the space and fixes its statistics.
//  2. Otherwise the first run of Factor consecutive segments in the same size
//     tier is merged. Tiers grow by Factor, so each document is rewritten
//     O(log_Factor N) times in total, the usual log-structured trade-off.
//
// It is a pure function of the segment sizes, so it is testable without disk.
func ChooseMerge(segs []SegInfo, p MergePolicy) (start, end int, ok bool) {
	p = p.withDefaults()
	for i, s := range segs {
		if s.Docs > 0 && float64(s.Deleted) > p.MaxDeleteRatio*float64(s.Docs) {
			return i, i + 1, true
		}
	}
	for i := 0; i+p.Factor <= len(segs); i++ {
		t := p.tier(segs[i].Live())
		same := true
		for j := i + 1; j < i+p.Factor; j++ {
			if p.tier(segs[j].Live()) != t {
				same = false
				break
			}
		}
		if same {
			return i, i + p.Factor, true
		}
	}
	return 0, 0, false
}

// MaybeMerge applies the policy until it has nothing left to do and returns
// how many merges it ran. It holds the writer lock throughout.
func (ix *Index) MaybeMerge(p MergePolicy) (int, error) {
	n := 0
	for {
		ix.wmu.Lock()
		ix.rmu.Lock()
		cur := ix.cur
		ix.rmu.Unlock()
		if cur == nil {
			ix.wmu.Unlock()
			return n, fmt.Errorf("index: closed")
		}
		infos := make([]SegInfo, len(cur.handles))
		for i, h := range cur.handles {
			infos[i] = SegInfo{Docs: h.seg.NumDocs(), Deleted: cur.dels[i].Count()}
		}
		start, end, ok := ChooseMerge(infos, p)
		var err error
		if ok {
			err = ix.mergeWindow(cur, start, end)
		}
		ix.wmu.Unlock()
		if err != nil || !ok {
			return n, err
		}
		n++
	}
}

// mergeWindow replaces segments [start,end) of cur with their merge. Called
// with the writer lock held.
func (ix *Index) mergeWindow(cur *state, start, end int) error {
	next := cur.m.Generation + 1
	srcs := make([]*Segment, 0, end-start)
	dels := make([]*Bitset, 0, end-start)
	live := 0
	for i := start; i < end; i++ {
		srcs = append(srcs, cur.handles[i].seg)
		dels = append(dels, cur.dels[i])
		live += cur.handles[i].seg.NumDocs() - cur.dels[i].Count()
	}
	m := Manifest{Format: manifestFormat, Generation: next, Deletes: map[string]string{}}
	var newName, tmp string
	if live > 0 {
		newName = fmt.Sprintf("seg-%06d", next)
		tmp = filepath.Join(ix.dir, newName+".tmp")
		crashHook("before-merge")
		if err := MergeSegments(tmp, srcs, dels); err != nil {
			os.RemoveAll(tmp)
			return err
		}
		crashHook("merge-complete")
		syncDir(tmp)
		if err := os.Rename(tmp, filepath.Join(ix.dir, newName)); err != nil {
			os.RemoveAll(tmp)
			return err
		}
		syncDir(ix.dir)
		crashHook("merge-renamed")
	}
	for i, h := range cur.handles {
		if i == start && newName != "" {
			m.Segments = append(m.Segments, newName)
		}
		if i >= start && i < end {
			continue
		}
		m.Segments = append(m.Segments, h.name)
		if f, ok := cur.m.Deletes[h.name]; ok {
			m.Deletes[h.name] = f
		}
	}
	if len(m.Deletes) == 0 {
		m.Deletes = nil
	}
	if err := WriteManifest(ix.dir, m); err != nil {
		if newName != "" {
			os.RemoveAll(filepath.Join(ix.dir, newName))
		}
		return err
	}
	reuse := map[string]*segHandle{}
	for _, h := range cur.handles {
		reuse[h.name] = h
	}
	st, err := ix.loadState(m, reuse)
	if err != nil {
		return fmt.Errorf("merge %d written but not loadable: %w", next, err)
	}
	ix.swap(cur, st)
	for i := start; i < end; i++ {
		if f, ok := cur.m.Deletes[cur.handles[i].name]; ok {
			os.Remove(filepath.Join(ix.dir, f))
		}
	}
	return nil
}

// Compact merges every segment into one, dropping deleted documents. It is
// what a shard does to make its statistics exactly those of its live documents.
func (ix *Index) Compact() error {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	ix.rmu.Lock()
	cur := ix.cur
	ix.rmu.Unlock()
	if cur == nil {
		return fmt.Errorf("index: closed")
	}
	if len(cur.handles) == 0 {
		return nil
	}
	if len(cur.handles) == 1 && cur.dels[0].Count() == 0 {
		return nil
	}
	return ix.mergeWindow(cur, 0, len(cur.handles))
}
