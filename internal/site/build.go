package site

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/pagerank"
)

// BuildInfo describes a finished build.
type BuildInfo struct {
	Docs        int
	Edges       int // links between stored documents, after aliasing
	PageRankIts int
}

// Build derives the search index and PageRank from docs.dat, links.tsv and
// aliases.tsv in dir. An existing index directory is replaced: it is a
// derived artifact and docs.dat is the source of truth.
func Build(dir string, an analysis.Options, memBudget int64) (BuildInfo, error) {
	var info BuildInfo
	store, err := docstore.Open(filepath.Join(dir, docsFile))
	if err != nil {
		return info, err
	}
	defer store.Close()
	info.Docs = store.Len()
	if info.Docs == 0 {
		return info, fmt.Errorf("site: %s holds no documents", dir)
	}

	idxPath := filepath.Join(dir, indexDir)
	if err := os.RemoveAll(idxPath); err != nil {
		return info, err
	}
	a := analysis.New(an)
	urls := make([]string, info.Docs)
	_, err = index.Publish(idxPath, func(segDir string) error {
		b, err := index.NewBuilder(index.BuilderOptions{MemBudget: memBudget, Analyzer: &an})
		if err != nil {
			return err
		}
		for id := 0; id < info.Docs; id++ {
			d, err := store.Get(uint32(id))
			if err != nil {
				b.Abort()
				return err
			}
			urls[id] = d.URL
			// ExtID is the URL; the docstore ID equals the DocID because both follow the same order.
			if err := b.Add(index.Document{ExtID: d.URL, Title: a.Analyze(d.Title), Body: a.Analyze(d.Text)}); err != nil {
				b.Abort()
				return err
			}
		}
		_, err = b.Finish(segDir)
		return err
	})
	if err != nil {
		return info, err
	}

	// Link graph over stored documents.
	node := make(map[string]int, len(urls))
	for i, u := range urls {
		node[u] = i
	}
	aliases, err := readTSV(filepath.Join(dir, aliasesFile))
	if err != nil {
		return info, err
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
		return info, err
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
	pr, its, err := pagerank.Compute(info.Docs, edges, pagerank.Options{})
	if err != nil {
		return info, err
	}
	info.PageRankIts = its
	b, err := json.Marshal(pr)
	if err != nil {
		return info, err
	}
	tmp := filepath.Join(dir, pagerankFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return info, err
	}
	return info, os.Rename(tmp, filepath.Join(dir, pagerankFile))
}
