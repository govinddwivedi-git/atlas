// Package site ties the Phase 4 parts together around one directory:
//
//	docs.dat       crawled documents (docstore)
//	links.tsv      from<TAB>to, followable links seen while crawling
//	aliases.tsv    duplicate<TAB>kept, URLs whose page duplicated a stored one
//	index/         the search index built from docs.dat (indexer segment)
//	pagerank.json  PageRank per document, in docs.dat order
//
// Recorder writes the first three while crawling; Build derives the last two;
// Open serves searches from them.
package site

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/crawl"
	"github.com/govinddwivedi-git/atlas/internal/dedup"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
)

// File names inside a site directory.
const (
	docsFile     = "docs.dat"
	linksFile    = "links.tsv"
	aliasesFile  = "aliases.tsv"
	indexDir     = "index"
	pagerankFile = "pagerank.json"
)

// RecordStats counts what the recorder did.
type RecordStats struct {
	Stored     int
	Unchanged  int // update mode: page identical to its stored version (not stored)
	Updated    int // update mode: page whose content changed (new version stored)
	Duplicates int // near-duplicates of an already stored page (not stored)
	Empty      int // pages with no text (not stored)
	Links      int
}

// Recorder is a crawl.Config.OnPage sink: it drops duplicates, stores the
// rest and remembers the links.
type Recorder struct {
	dir     string
	store   *docstore.Store
	dd      *dedup.Index
	docOf   []uint32 // dedup ID -> doc ID
	urls    []string // doc ID -> URL
	links   [][2]string
	aliases map[string]string
	Stats   RecordStats

	// Update mode (NewUpdateRecorder).
	update   bool
	latest   map[string]uint32 // URL -> newest record
	seen     map[string]bool   // URLs fetched in this crawl
	oldLinks [][2]string
	oldAlias [][2]string
	now      func() time.Time
}

// NewRecorder creates dir and an empty store in it. It refuses a directory
// that already holds documents, so two crawls are never mixed by accident.
func NewRecorder(dir string) (*Recorder, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, docsFile)
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		return nil, fmt.Errorf("site: %s already holds documents; choose another directory or remove it", dir)
	}
	s, err := docstore.Open(path)
	if err != nil {
		return nil, err
	}
	return &Recorder{dir: dir, store: s, dd: dedup.NewIndex(dedup.MaxK), aliases: map[string]string{}, seen: map[string]bool{}, now: time.Now}, nil
}

// NewUpdateRecorder opens a directory that already holds a crawl so that a new
// crawl adds to it: pages whose content is unchanged are skipped, changed pages
// are stored as new versions (the next site.Update replaces the old ones in the
// index), and pages not seen before are added. Near-duplicate detection covers
// the existing pages too.
//
// A changed page is compared against its own old fingerprint without treating
// that as a duplicate. The old version's fingerprint stays in the duplicate
// index (it has no delete), so a different page that resembles the old text
// may be aliased to this URL; this is rare and only affects which URL is kept.
func NewUpdateRecorder(dir string) (*Recorder, error) {
	s, err := docstore.Open(filepath.Join(dir, docsFile))
	if err != nil {
		return nil, err
	}
	if s.Len() == 0 {
		s.Close()
		return nil, fmt.Errorf("site: %s holds no documents; use NewRecorder for a first crawl", dir)
	}
	r := &Recorder{dir: dir, store: s, dd: dedup.NewIndex(dedup.MaxK), aliases: map[string]string{}, now: time.Now,
		update: true, latest: map[string]uint32{}, seen: map[string]bool{}}
	for id := 0; id < s.Len(); id++ {
		d, err := s.Get(uint32(id))
		if err != nil {
			s.Close()
			return nil, err
		}
		r.urls = append(r.urls, d.URL)
		r.latest[d.URL] = uint32(id)
	}
	for _, id := range sortedIDs(r.latest) {
		d, err := s.Get(id)
		if err != nil {
			s.Close()
			return nil, err
		}
		if fp := dedup.Fingerprint(d.Title + " " + d.Text); fp != 0 {
			r.docOf = append(r.docOf, id)
			r.dd.Add(fp)
		}
	}
	if r.oldLinks, err = readTSV(filepath.Join(dir, linksFile)); err != nil {
		s.Close()
		return nil, err
	}
	if r.oldAlias, err = readTSV(filepath.Join(dir, aliasesFile)); err != nil {
		s.Close()
		return nil, err
	}
	return r, nil
}

// OnPage is the crawler callback.
func (r *Recorder) OnPage(p *crawl.Page) error {
	body := p.Title + " " + p.Text
	fp := dedup.Fingerprint(body)
	if fp == 0 {
		r.Stats.Empty++
		return nil
	}
	r.seen[p.URL] = true
	replaced := false
	if r.update {
		if old, ok := r.latest[p.URL]; ok {
			d, err := r.store.Get(old)
			if err != nil {
				return err
			}
			if d.Title == p.Title && d.Text == p.Text {
				r.Stats.Unchanged++
				r.addLinks(p)
				return nil
			}
			replaced = true
		}
	}
	if id, dup := r.dd.Find(fp); dup {
		if of := r.urls[r.docOf[id]]; of != p.URL {
			r.aliases[p.URL] = of
			r.Stats.Duplicates++
			r.addLinks(p)
			return nil
		}
		// Near-identical to this URL's own earlier version: an update.
	}
	doc := docstore.Doc{URL: p.URL, Title: p.Title, Text: p.Text, Fetched: r.now().Unix()}
	id, err := r.store.Append(doc)
	if err != nil {
		return err
	}
	r.dd.Add(fp)
	r.docOf = append(r.docOf, id)
	r.urls = append(r.urls, p.URL)
	if r.update {
		r.latest[p.URL] = id
	}
	if replaced {
		r.Stats.Updated++
	} else {
		r.Stats.Stored++
	}
	r.addLinks(p)
	return nil
}

func (r *Recorder) addLinks(p *crawl.Page) {
	for _, l := range p.Links {
		if !l.NoFollow {
			r.links = append(r.links, [2]string{p.URL, l.URL})
			r.Stats.Links++
		}
	}
}

// Close flushes the store and writes links.tsv and aliases.tsv.
func (r *Recorder) Close() error {
	err := r.store.Close()
	links := r.links
	if r.update { // keep old rows from pages this crawl did not revisit
		kept := make([][2]string, 0, len(r.oldLinks)+len(links))
		for _, l := range r.oldLinks {
			if !r.seen[l[0]] {
				kept = append(kept, l)
			}
		}
		links = append(kept, links...)
	}
	if e := writeTSV(filepath.Join(r.dir, linksFile), links); err == nil {
		err = e
	}
	var al [][2]string
	if r.update {
		for _, a := range r.oldAlias {
			if _, redone := r.aliases[a[0]]; !redone && !r.seen[a[0]] {
				al = append(al, a)
			}
		}
	}
	for k, v := range r.aliases {
		al = append(al, [2]string{k, v})
	}
	sort.Slice(al, func(i, j int) bool { return al[i][0] < al[j][0] })
	if e := writeTSV(filepath.Join(r.dir, aliasesFile), al); err == nil {
		err = e
	}
	return err
}

func writeTSV(path string, rows [][2]string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\n", r[0], r[1])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func readTSV(path string) ([][2]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rows [][2]string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		for i := 0; i < len(line); i++ {
			if line[i] == '\t' {
				rows = append(rows, [2]string{line[:i], line[i+1:]})
				break
			}
		}
	}
	return rows, sc.Err()
}
