package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
	"github.com/govinddwivedi-git/atlas/internal/search"
)

const maxBody = 64 << 20

// ShardOptions configure a shard.
type ShardOptions struct {
	Analyzer  analysis.Options
	Params    search.Params
	MemBudget int64 // SPIMI budget for commits; 0 = 16 MiB
	Merge     index.MergePolicy
}

// Shard serves one live index over HTTP. It is safe for concurrent use;
// searches run on snapshots and never block commits.
type Shard struct {
	ix   *index.Index
	an   *analysis.Analyzer
	opts ShardOptions
	wmu  sync.Mutex // one commit+merge at a time (the index serialises anyway; this keeps merges after their commit)
}

// OpenShard opens (creating if needed) the shard index in dir.
func OpenShard(dir string, opts ShardOptions) (*Shard, error) {
	if opts.MemBudget == 0 {
		opts.MemBudget = 16 << 20
	}
	ix, err := index.OpenIndex(dir, true)
	if err != nil {
		return nil, err
	}
	// An existing shard dictates its analyzer: queries must analyze like the data.
	snap := ix.Snapshot()
	if a := snap.Analyzer(); a != nil {
		opts.Analyzer = *a
	}
	snap.Release()
	return &Shard{ix: ix, an: analysis.New(opts.Analyzer), opts: opts}, nil
}

// Close closes the index.
func (s *Shard) Close() error { return s.ix.Close() }

// Index exposes the underlying index (tests, tooling).
func (s *Shard) Index() *index.Index { return s.ix }

func parseAlgo(name string) (search.Algorithm, error) {
	switch name {
	case "", "wand":
		return search.AlgoWAND, nil
	case "exhaustive":
		return search.AlgoExhaustive, nil
	case "bmw", "blockmax", "block-max-wand":
		return search.AlgoBlockMaxWAND, nil
	}
	return 0, fmt.Errorf("unknown algorithm %q", name)
}

// Stats computes this shard's statistics for the terms of a query text.
func (s *Shard) Stats(req StatsReq) StatsResp {
	snap := s.ix.Snapshot()
	defer snap.Release()
	rd := snap.Reader()
	q := search.NewQuery(rd, s.an, req.Text)
	st := search.CollectStats(rd, q.Keys)
	resp := StatsResp{NumDocs: st.NumDocs, Generation: snap.Generation(), Keys: make([]KeyJSON, len(q.Keys)), DF: make([]uint64, len(q.Keys))}
	copy(resp.TotalLen[:], st.TotalLen[:])
	for i, k := range q.Keys {
		resp.Keys[i] = KeyJSON{Field: k.Field, Term: k.Term}
		resp.DF[i] = st.DF[k]
	}
	return resp
}

// Search scores this shard's documents with the global statistics in req.
func (s *Shard) Search(req SearchReq) (SearchResp, error) {
	algo, err := parseAlgo(req.Algo)
	if err != nil {
		return SearchResp{}, err
	}
	if len(req.DF) != len(req.Keys) {
		return SearchResp{}, errors.New("df and keys differ in length")
	}
	snap := s.ix.Snapshot()
	defer snap.Release()
	rd := snap.Reader()
	q := search.NewQuery(rd, s.an, req.Text)
	if len(q.Keys) != len(req.Keys) {
		return SearchResp{}, errors.New("query analyzes to different terms than the coordinator's")
	}
	st := search.Stats{NumDocs: req.NumDocs, TotalLen: req.TotalLen, DF: make(map[index.TermKey]uint64, len(q.Keys))}
	for i, k := range req.Keys {
		if q.Keys[i] != k.Key() {
			return SearchResp{}, errors.New("query analyzes to different terms than the coordinator's")
		}
		st.DF[k.Key()] = req.DF[i]
	}
	res := search.Run(algo, rd, st, s.opts.Params, q, req.K)
	if err := rd.Err(); err != nil {
		return SearchResp{}, err
	}
	out := SearchResp{DocsScored: res.Counters.DocsScored, Generation: snap.Generation(), Hits: make([]HitJSON, len(res.Hits))}
	for i, h := range res.Hits {
		out.Hits[i] = HitJSON{ID: h.ExtID, Score: h.Score}
	}
	return out, nil
}

// Commit analyzes and indexes req.Docs as one new segment and applies
// req.Delete, atomically. Documents whose IDs already exist must be listed in
// Delete by the caller (the coordinator does this for upserts).
func (s *Shard) Commit(req CommitReq) (CommitResp, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ops := index.CommitOps{Delete: req.Delete}
	if len(req.Docs) > 0 {
		ops.Build = func(segDir string) error {
			tmp, err := os.MkdirTemp("", "atlas-shard-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmp)
			b, err := index.NewBuilder(index.BuilderOptions{MemBudget: s.opts.MemBudget, TempDir: tmp, Analyzer: &s.opts.Analyzer})
			if err != nil {
				return err
			}
			for _, d := range req.Docs {
				if err := b.Add(index.Document{ExtID: d.ID, Title: s.an.Analyze(d.Title), Body: s.an.Analyze(d.Text)}); err != nil {
					b.Abort()
					return err
				}
			}
			_, err = b.Finish(segDir)
			return err
		}
	}
	res, err := s.ix.Commit(ops)
	if err != nil {
		return CommitResp{}, err
	}
	if _, err := s.ix.MaybeMerge(s.opts.Merge); err != nil {
		return CommitResp{}, err
	}
	return CommitResp{Added: res.Added, Deleted: res.Deleted, Missing: res.Missing, Generation: s.generation()}, nil
}

// Compact merges all segments into one, dropping deleted documents.
func (s *Shard) Compact() (InfoResp, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.ix.Compact(); err != nil {
		return InfoResp{}, err
	}
	return s.Info(), nil
}

func (s *Shard) generation() uint64 {
	snap := s.ix.Snapshot()
	defer snap.Release()
	return snap.Generation()
}

// Info reports the shard's current state.
func (s *Shard) Info() InfoResp {
	snap := s.ix.Snapshot()
	defer snap.Release()
	return InfoResp{Generation: snap.Generation(), Live: snap.Reader().NumLive(), Segments: snap.NumSegments()}
}

// Handler is the shard's HTTP API: POST /stats /search /commit /compact, GET /info.
func (s *Shard) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(path string, f func(body []byte) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			var body []byte
			if r.Method == http.MethodPost {
				b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
				if err != nil {
					http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
					return
				}
				body = b
			} else if path != "/info" {
				http.Error(w, "POST only", http.StatusMethodNotAllowed)
				return
			}
			out, err := f(body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
		})
	}
	handle("/stats", func(b []byte) (any, error) {
		var req StatsReq
		if err := json.Unmarshal(b, &req); err != nil {
			return nil, err
		}
		return s.Stats(req), nil
	})
	handle("/search", func(b []byte) (any, error) {
		var req SearchReq
		if err := json.Unmarshal(b, &req); err != nil {
			return nil, err
		}
		return s.Search(req)
	})
	handle("/commit", func(b []byte) (any, error) {
		var req CommitReq
		if err := json.Unmarshal(b, &req); err != nil {
			return nil, err
		}
		return s.Commit(req)
	})
	handle("/compact", func([]byte) (any, error) { return s.Compact() })
	handle("/info", func([]byte) (any, error) { return s.Info(), nil })
	return mux
}

// shardDirName is where shard i's replica r lives under a cluster directory.
func ShardDir(root string, shard, replica int) string {
	return filepath.Join(root, fmt.Sprintf("shard-%02d", shard), fmt.Sprintf("replica-%d", replica))
}
