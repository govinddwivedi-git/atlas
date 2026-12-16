// Package cluster splits an index across shards and answers queries by
// fanning out to them.
//
// Documents are assigned to shards by a hash of their external ID. Each shard
// is an independent live index (internal/index) behind a small HTTP/JSON API;
// a shard may have several replicas holding the same data.
//
// The central problem is scoring. BM25 needs collection statistics (document
// count, average field length, document frequency of each term). If every shard
// used its own, the same document would score differently depending on which
// shard it landed on, and the merged ranking would not equal a single index's.
// So a query takes two rounds, as in Elasticsearch's DFS_QUERY_THEN_FETCH:
//
//  1. every shard reports its statistics for the query's terms;
//  2. the coordinator sums them and sends the global statistics with the query,
//     each shard returns its top k scored with them, and the coordinator merges.
//
// With global statistics each document's score is computed by exactly the same
// float operations as on one big index, so the merged result is bit-identical
// (tests check this against a single index).
package cluster

import "github.com/govinddwivedi-git/atlas/internal/index"

// KeyJSON is an index.TermKey on the wire.
type KeyJSON struct {
	Field uint8  `json:"f"`
	Term  string `json:"t"`
}

func (k KeyJSON) Key() index.TermKey { return index.TermKey{Field: k.Field, Term: k.Term} }

// StatsReq asks a shard for its statistics for a query's terms.
type StatsReq struct {
	Text string `json:"text"`
}

// StatsResp holds one shard's statistics. DF is parallel to Keys.
type StatsResp struct {
	Keys       []KeyJSON `json:"keys"`
	NumDocs    uint64    `json:"num_docs"`
	TotalLen   [2]uint64 `json:"total_len"`
	DF         []uint64  `json:"df"`
	Generation uint64    `json:"generation"`
}

// SearchReq asks a shard for its top K, scored with the given global statistics.
type SearchReq struct {
	Text     string    `json:"text"`
	K        int       `json:"k"`
	Algo     string    `json:"algo"`
	Keys     []KeyJSON `json:"keys"`
	NumDocs  uint64    `json:"num_docs"`
	TotalLen [2]uint64 `json:"total_len"`
	DF       []uint64  `json:"df"`
}

// HitJSON is one scored document.
type HitJSON struct {
	ID    string  `json:"id"`
	Score float64 `json:"score"`
}

// SearchResp is a shard's answer.
type SearchResp struct {
	Hits       []HitJSON `json:"hits"`
	DocsScored int       `json:"docs_scored"`
	Generation uint64    `json:"generation"`
}

// DocJSON is a document to index; the shard analyzes it.
type DocJSON struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// CommitReq applies deletes and adds in one atomic commit on a shard.
type CommitReq struct {
	Docs   []DocJSON `json:"docs"`
	Delete []string  `json:"delete"`
}

// CommitResp reports a commit.
type CommitResp struct {
	Added      int    `json:"added"`
	Deleted    int    `json:"deleted"`
	Missing    int    `json:"missing"`
	Generation uint64 `json:"generation"`
}

// InfoResp describes a shard.
type InfoResp struct {
	Generation uint64 `json:"generation"`
	Live       int    `json:"live"`
	Segments   int    `json:"segments"`
}
