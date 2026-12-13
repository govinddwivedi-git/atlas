// Package eval computes retrieval-quality metrics the way BEIR reports them.
package eval

import (
	"math"
	"sort"

	"github.com/govinddwivedi-git/atlas/internal/dataset"
)

// NDCGAtK is the normalized discounted cumulative gain of a ranked list of
// document IDs, cut off at k.
//
//	DCG  = sum over ranks i=1..k of  rel(doc_i) / log2(i+1)
//	IDCG = DCG of the best possible ordering of the judged documents
//	NDCG = DCG / IDCG
//
// Gain is the relevance label itself (linear), as in trec_eval and therefore
// pytrec_eval, which BEIR uses. ok is false when the query has no relevant
// document (IDCG = 0): BEIR leaves such queries out of the average.
func NDCGAtK(ranked []string, rel map[string]int, k int) (ndcg float64, ok bool) {
	var labels []int
	for _, r := range rel {
		if r > 0 {
			labels = append(labels, r)
		}
	}
	if len(labels) == 0 {
		return 0, false
	}
	sort.Sort(sort.Reverse(sort.IntSlice(labels)))

	var dcg, idcg float64
	for i := 0; i < k && i < len(ranked); i++ {
		if r := rel[ranked[i]]; r > 0 {
			dcg += float64(r) / math.Log2(float64(i)+2) // rank = i+1, discount log2(rank+1)
		}
	}
	for i := 0; i < k && i < len(labels); i++ {
		idcg += float64(labels[i]) / math.Log2(float64(i)+2)
	}
	return dcg / idcg, true
}

// RecallAtK is the fraction of the query's relevant documents found in the
// first k results. ok is false when the query has no relevant document.
func RecallAtK(ranked []string, rel map[string]int, k int) (recall float64, ok bool) {
	total := 0
	for _, r := range rel {
		if r > 0 {
			total++
		}
	}
	if total == 0 {
		return 0, false
	}
	found := 0
	seen := map[string]bool{}
	for i := 0; i < k && i < len(ranked); i++ {
		id := ranked[i]
		if rel[id] > 0 && !seen[id] { // a repeated ID must not count twice
			seen[id] = true
			found++
		}
	}
	return float64(found) / float64(total), true
}

// QueryScore is the per-query result.
type QueryScore struct {
	QueryID   string  `json:"query_id"`
	NDCG10    float64 `json:"ndcg_at_10"`
	Recall100 float64 `json:"recall_at_100"`
}

// Summary is the mean over the evaluated queries.
type Summary struct {
	NDCG10     float64      `json:"ndcg_at_10"`
	Recall100  float64      `json:"recall_at_100"`
	NumQueries int          `json:"num_queries"`
	Skipped    int          `json:"skipped_no_judgments"`
	PerQuery   []QueryScore `json:"per_query"`
}

// SearchFunc returns the ranked external IDs for a query text (best first,
// at least 100 deep so Recall@100 is meaningful).
type SearchFunc func(queryText string) []string

// Evaluate runs every query and averages NDCG@10 and Recall@100. Queries
// without a relevant judgment are skipped and counted.
func Evaluate(queries []dataset.Query, qrels dataset.Qrels, search SearchFunc) Summary {
	var s Summary
	for _, q := range queries {
		rel := qrels[q.ID]
		ranked := search(q.Text)
		n, ok1 := NDCGAtK(ranked, rel, 10)
		r, ok2 := RecallAtK(ranked, rel, 100)
		if !ok1 || !ok2 {
			s.Skipped++
			continue
		}
		s.PerQuery = append(s.PerQuery, QueryScore{QueryID: q.ID, NDCG10: n, Recall100: r})
		s.NDCG10 += n
		s.Recall100 += r
	}
	s.NumQueries = len(s.PerQuery)
	if s.NumQueries > 0 {
		s.NDCG10 /= float64(s.NumQueries)
		s.Recall100 /= float64(s.NumQueries)
	}
	return s
}
