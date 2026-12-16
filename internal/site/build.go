package site

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/pagerank"
)

// BuildInfo describes a finished build or update.
type BuildInfo struct {
	Docs        int // live pages
	Added       int // pages (new or changed) indexed by this run
	Replaced    int // of those, how many replaced an older version
	Merges      int // segment merges the update triggered
	Edges       int // links between live pages, after aliasing
	PageRankIts int
}

// indexedFile records how many docs.dat records the index already covers, so
// Update knows where the new ones start.
const indexedFile = "indexed.json"

type indexedState struct {
	Records int `json:"records"`
}

// latestByURL returns, for each URL, the ID of its newest record in the store
// (docs.dat is append-only, so an updated page is a later record).
func latestByURL(store *docstore.Store) (map[string]uint32, error) {
	latest := make(map[string]uint32, store.Len())
	for id := 0; id < store.Len(); id++ {
		d, err := store.Get(uint32(id))
		if err != nil {
			return nil, err
		}
		latest[d.URL] = uint32(id)
	}
	return latest, nil
}

func sortedIDs(m map[string]uint32) []uint32 {
	ids := make([]uint32, 0, len(m))
	for _, id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// segmentBuilder returns an index build function indexing the given records.
func segmentBuilder(store *docstore.Store, ids []uint32, an analysis.Options, memBudget int64) func(string) error {
	a := analysis.New(an)
	return func(segDir string) error {
		b, err := index.NewBuilder(index.BuilderOptions{MemBudget: memBudget, Analyzer: &an})
		if err != nil {
			return err
		}
		for _, id := range ids {
			d, err := store.Get(id)
			if err != nil {
				b.Abort()
				return err
			}
			if err := b.Add(index.Document{ExtID: d.URL, Title: a.Analyze(d.Title), Body: a.Analyze(d.Text)}); err != nil {
				b.Abort()
				return err
			}
		}
		_, err = b.Finish(segDir)
		return err
	}
}

// Build derives the search index and PageRank from docs.dat, links.tsv and
// aliases.tsv in dir. An existing index directory is replaced: it is a
// derived artifact and docs.dat is the source of truth. If a URL has several
// records, only the newest is indexed.
func Build(dir string, an analysis.Options, memBudget int64) (BuildInfo, error) {
	var info BuildInfo
	store, err := docstore.Open(filepath.Join(dir, docsFile))
	if err != nil {
		return info, err
	}
	defer store.Close()
	if store.Len() == 0 {
		return info, fmt.Errorf("site: %s holds no documents", dir)
	}
	latest, err := latestByURL(store)
	if err != nil {
		return info, err
	}
	idxPath := filepath.Join(dir, indexDir)
	if err := os.RemoveAll(idxPath); err != nil {
		return info, err
	}
	ix, err := index.OpenIndex(idxPath, false)
	if err != nil {
		return info, err
	}
	defer ix.Close()
	ids := sortedIDs(latest)
	if _, err := ix.Commit(index.CommitOps{Build: segmentBuilder(store, ids, an, memBudget)}); err != nil {
		return info, err
	}
	info.Added = len(ids)
	if err := writeJSON(filepath.Join(dir, indexedFile), indexedState{Records: store.Len()}); err != nil {
		return info, err
	}
	return info, finishRank(dir, latest, &info)
}

// Update indexes the records appended to docs.dat since the last Build or
// Update: one new segment for them, and tombstones for the older versions of
// pages that were re-crawled, committed atomically. Small segments are then
// merged by the tiered policy, and PageRank is recomputed over the live pages.
//
// Pages that a later crawl no longer reaches are not deleted: absence from a
// crawl (robots, depth, a transient error) is not evidence the page is gone.
func Update(dir string, memBudget int64) (BuildInfo, error) {
	var info BuildInfo
	store, err := docstore.Open(filepath.Join(dir, docsFile))
	if err != nil {
		return info, err
	}
	defer store.Close()
	var st indexedState
	if err := readJSON(filepath.Join(dir, indexedFile), &st); err != nil {
		return info, fmt.Errorf("site: %w (run a full build first)", err)
	}
	if st.Records > store.Len() {
		return info, fmt.Errorf("site: index covers %d records but docs.dat has %d", st.Records, store.Len())
	}
	ix, err := index.OpenIndex(filepath.Join(dir, indexDir), false)
	if err != nil {
		return info, err
	}
	defer ix.Close()
	snap := ix.Snapshot()
	an := snap.Analyzer()
	snap.Release()
	if an == nil {
		return info, errors.New("site: index does not record its analyzer")
	}

	newest := map[string]uint32{} // newest record per URL among the unindexed ones
	for id := st.Records; id < store.Len(); id++ {
		d, err := store.Get(uint32(id))
		if err != nil {
			return info, err
		}
		newest[d.URL] = uint32(id)
	}
	if len(newest) > 0 {
		var del []string
		for u := range newest {
			del = append(del, u)
		}
		sort.Strings(del)
		res, err := ix.Commit(index.CommitOps{Build: segmentBuilder(store, sortedIDs(newest), *an, memBudget), Delete: del})
		if err != nil {
			return info, err
		}
		info.Added, info.Replaced = res.Added, res.Deleted
	}
	// The commit is durable; only now record that the records are covered. A
	// crash in between makes the next Update redo this one, which is harmless
	// (delete + add of the same URLs).
	if err := writeJSON(filepath.Join(dir, indexedFile), indexedState{Records: store.Len()}); err != nil {
		return info, err
	}
	if info.Merges, err = ix.MaybeMerge(index.MergePolicy{}); err != nil {
		return info, err
	}
	latest, err := latestByURL(store)
	if err != nil {
		return info, err
	}
	return info, finishRank(dir, latest, &info)
}

// finishRank computes PageRank over the live pages and writes pagerank.json
// (URL -> score).
func finishRank(dir string, latest map[string]uint32, info *BuildInfo) error {
	ids := sortedIDs(latest)
	urls := make([]string, 0, len(ids))
	store, err := docstore.Open(filepath.Join(dir, docsFile))
	if err != nil {
		return err
	}
	for _, id := range ids {
		d, err := store.Get(id)
		if err != nil {
			store.Close()
			return err
		}
		urls = append(urls, d.URL)
	}
	store.Close()
	info.Docs = len(urls)

	node := make(map[string]int, len(urls))
	for i, u := range urls {
		node[u] = i
	}
	aliases, err := readTSV(filepath.Join(dir, aliasesFile))
	if err != nil {
		return err
	}
	canon := map[string]string{}
	for _, a := range aliases {
		canon[a[0]] = a[1]
	}
	resolve := func(u string) (int, bool) {
		if c, ok := canon[u]; ok {
			u = c
		}
		n, ok := node[u]
		return n, ok
	}
	links, err := readTSV(filepath.Join(dir, linksFile))
	if err != nil {
		return err
	}
	var edges [][2]int
	for _, l := range links {
		from, ok1 := resolve(l[0])
		to, ok2 := resolve(l[1])
		if ok1 && ok2 {
			edges = append(edges, [2]int{from, to})
		}
	}
	info.Edges = len(edges)
	pr, its, err := pagerank.Compute(len(urls), edges, pagerank.Options{})
	if err != nil {
		return err
	}
	info.PageRankIts = its
	byURL := make(map[string]float64, len(urls))
	for i, u := range urls {
		byURL[u] = pr[i]
	}
	return writeJSON(filepath.Join(dir, pagerankFile), byURL)
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
