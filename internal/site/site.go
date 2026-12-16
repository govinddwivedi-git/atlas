package site

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/docstore"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/search"
	"github.com/govinddwivedi-git/atlas/internal/snippet"
	"github.com/govinddwivedi-git/atlas/internal/suggest"
)

// Options tune how a Site ranks and presents results.
type Options struct {
	Params         search.Params    // BM25 parameters
	Algorithm      search.Algorithm // retrieval algorithm (all give identical hits)
	PageRankWeight float64          // final = bm25 * (1 + w * pagerank/maxPagerank); 0 = pure BM25
	Rerank         int              // how many BM25 hits are re-ranked by PageRank
	SnippetWords   int
}

// DefaultOptions: the BM25 settings frozen in Phase 1 (tuned on SciFact, not on
// web pages: an assumption here), WAND, and a modest PageRank prior. The
// PageRank weight is a heuristic that has not been evaluated; no relevance
// judgments exist for a crawled site.
var DefaultOptions = Options{
	Params:         search.Params{K1: 1.2, B: 0.75, TitleBoost: 0.3},
	Algorithm:      search.AlgoWAND,
	PageRankWeight: 0.2,
	Rerank:         100,
	SnippetWords:   35,
}

// Site serves searches over a built site directory. It is safe for concurrent use.
type Site struct {
	opts   Options
	docs   *docstore.Store
	ix     *index.Index
	an     *analysis.Analyzer
	latest map[string]uint32  // URL -> newest docs.dat record
	pr     map[string]float64 // raw PageRank per URL
	prMax  float64
	spell  *suggest.Speller
	words  *suggest.Completer
	titles *suggest.Completer
}

// Open loads a site directory built by Build.
func Open(dir string, opts Options) (*Site, error) {
	s := &Site{opts: opts}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	var err error
	if s.docs, err = docstore.Open(filepath.Join(dir, docsFile)); err != nil {
		return nil, err
	}
	if s.ix, err = index.OpenIndex(filepath.Join(dir, indexDir), true); err != nil {
		return nil, err
	}
	snap := s.ix.Snapshot()
	ao := snap.Analyzer()
	live := snap.Reader().NumLive()
	snap.Release()
	if ao == nil {
		return nil, errors.New("site: index does not record its analyzer")
	}
	s.an = analysis.New(*ao)
	if s.latest, err = latestByURL(s.docs); err != nil {
		return nil, err
	}
	if live != len(s.latest) {
		return nil, fmt.Errorf("site: index has %d live documents, store %d distinct pages: run the build or update step", live, len(s.latest))
	}
	b, err := os.ReadFile(filepath.Join(dir, pagerankFile))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.pr); err != nil || len(s.pr) != len(s.latest) {
		return nil, fmt.Errorf("site: %s does not match the document store (%v)", pagerankFile, err)
	}
	for _, v := range s.pr {
		s.prMax = max(s.prMax, v)
	}

	// Spelling and completion data come from the stored text.
	freq := map[string]int{}
	var titles []suggest.Entry
	for _, id := range sortedIDs(s.latest) {
		d, err := s.docs.Get(id)
		if err != nil {
			return nil, err
		}
		for _, w := range suggest.Words(d.Title + " " + d.Text) {
			freq[w]++
		}
		if t := strings.TrimSpace(d.Title); t != "" {
			titles = append(titles, suggest.Entry{Text: t, Weight: 1 + s.prNorm(d.URL)})
		}
	}
	s.spell = suggest.NewSpeller(freq)
	var words []suggest.Entry
	for w, f := range freq {
		words = append(words, suggest.Entry{Text: w, Weight: float64(f)})
	}
	s.words = suggest.NewCompleter(words)
	s.titles = suggest.NewCompleter(titles)
	ok = true
	return s, nil
}

// Close releases the files.
func (s *Site) Close() error {
	var err error
	if s.ix != nil {
		err = s.ix.Close()
	}
	if s.docs != nil {
		if e := s.docs.Close(); err == nil {
			err = e
		}
	}
	return err
}

// NumDocs is the number of indexed pages.
func (s *Site) NumDocs() int { return len(s.latest) }

func (s *Site) prNorm(url string) float64 {
	if s.prMax == 0 {
		return 0
	}
	return s.pr[url] / s.prMax
}

// Hit is one search result.
type Hit struct {
	ID       uint32         `json:"id"`
	URL      string         `json:"url"`
	Title    string         `json:"title"`
	Score    float64        `json:"score"`    // final ranking score
	BM25     float64        `json:"bm25"`     // text relevance before the PageRank prior
	PageRank float64        `json:"pagerank"` // raw PageRank of the page
	Snippet  []snippet.Part `json:"snippet"`
}

// Response is the answer to a search.
type Response struct {
	Query      string `json:"query"`
	DidYouMean string `json:"did_you_mean,omitempty"`
	Hits       []Hit  `json:"hits"`
	Candidates int    `json:"candidates"` // documents scored by the engine
	TookMicros int64  `json:"took_us"`
}

// Search runs query text (phrases in double quotes allowed) and returns the k
// best pages.
func (s *Site) Search(text string, k int) (Response, error) {
	start := time.Now()
	resp := Response{Query: text, Hits: []Hit{}}
	text = strings.TrimSpace(text)
	if text == "" || k <= 0 {
		return resp, nil
	}

	// Spelling: only unquoted words are corrected.
	if fixed, changed := s.spell.CorrectQuery(search.ParseQuery(text).Free, suggest.MaxEdits); changed {
		resp.DidYouMean = fixed
	}

	snap := s.ix.Snapshot()
	defer snap.Release()
	rd := snap.Reader()
	q := search.NewQuery(rd, s.an, text)
	if len(q.Keys) == 0 {
		resp.TookMicros = time.Since(start).Microseconds()
		return resp, nil
	}
	fetch := k
	if s.opts.PageRankWeight > 0 {
		fetch = max(k, s.opts.Rerank)
	}
	st := search.CollectStats(rd, q.Keys)
	res := search.Run(s.opts.Algorithm, rd, st, s.opts.Params, q, fetch)
	resp.Candidates = res.Counters.DocsScored

	hits := make([]Hit, 0, len(res.Hits))
	for _, h := range res.Hits {
		final := h.Score
		if s.opts.PageRankWeight > 0 {
			final = h.Score * (1 + s.opts.PageRankWeight*s.prNorm(h.ExtID))
		}
		hits = append(hits, Hit{ID: s.latest[h.ExtID], URL: h.ExtID, Score: final, BM25: h.Score, PageRank: s.pr[h.ExtID]})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].URL < hits[j].URL
	})
	if len(hits) > k {
		hits = hits[:k]
	}

	terms := map[string]bool{}
	for _, key := range q.Keys {
		terms[key.Term] = true
	}
	for i := range hits {
		d, err := s.docs.Get(hits[i].ID)
		if err != nil {
			return resp, err
		}
		hits[i].Title = d.Title
		if hits[i].Title == "" {
			hits[i].Title = d.URL
		}
		hits[i].Snippet = snippet.Make(d.Text, s.an, terms, s.opts.SnippetWords)
	}
	resp.Hits = hits
	resp.TookMicros = time.Since(start).Microseconds()
	return resp, rd.Err()
}

// Suggest completes what the user is typing: up to 3 page titles that start
// with the whole input, then completions of the last word (keeping the words
// before it), up to n suggestions in total.
func (s *Site) Suggest(input string, n int) []string {
	input = strings.TrimLeft(input, " ")
	if input == "" || n <= 0 {
		return []string{}
	}
	out := []string{}
	seen := map[string]bool{}
	add := func(x string) {
		if k := strings.ToLower(x); !seen[k] && len(out) < n {
			seen[k] = true
			out = append(out, x)
		}
	}
	for _, e := range s.titles.Complete(input, min(3, n)) {
		add(e.Text)
	}
	head, last := "", input
	if i := strings.LastIndexByte(input, ' '); i >= 0 {
		head, last = input[:i+1], input[i+1:]
	}
	if last != "" {
		for _, e := range s.words.Complete(last, n) {
			add(head + e.Text)
		}
	}
	return out
}
