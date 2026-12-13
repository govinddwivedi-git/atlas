// Package dataset loads BEIR-format retrieval datasets (corpus, queries, qrels).
package dataset

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Doc is one corpus document. IDs are strings, exactly as in the files.
type Doc struct {
	ID    string
	Title string
	Text  string
}

// Query is one evaluation query.
type Query struct {
	ID   string
	Text string
}

// Qrels maps query ID to {document ID: relevance label}. BEIR lists only
// judged-relevant documents; a document not listed is treated as label 0.
type Qrels map[string]map[string]int

// Dataset is a loaded BEIR dataset.
type Dataset struct {
	Docs    []Doc            // in corpus.jsonl order
	Queries []Query          // in queries.jsonl order
	Qrels   map[string]Qrels // split name ("train", "test", ...) -> judgments
}

// Load reads dir/corpus.jsonl, dir/queries.jsonl and every dir/qrels/*.tsv.
func Load(dir string) (*Dataset, error) {
	d := &Dataset{Qrels: map[string]Qrels{}}

	err := readJSONL(filepath.Join(dir, "corpus.jsonl"), func(line []byte) error {
		var r struct {
			ID    string `json:"_id"`
			Title string `json:"title"`
			Text  string `json:"text"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if r.ID == "" {
			return fmt.Errorf("document with empty _id")
		}
		d.Docs = append(d.Docs, Doc{ID: r.ID, Title: r.Title, Text: r.Text})
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = readJSONL(filepath.Join(dir, "queries.jsonl"), func(line []byte) error {
		var r struct {
			ID   string `json:"_id"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if r.ID == "" {
			return fmt.Errorf("query with empty _id")
		}
		d.Queries = append(d.Queries, Query{ID: r.ID, Text: r.Text})
		return nil
	})
	if err != nil {
		return nil, err
	}

	files, err := filepath.Glob(filepath.Join(dir, "qrels", "*.tsv"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		split := strings.TrimSuffix(filepath.Base(f), ".tsv")
		q, err := readQrels(f)
		if err != nil {
			return nil, err
		}
		d.Qrels[split] = q
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	return d, nil
}

// QueriesFor returns the queries that have judgments in the given split, in
// queries.jsonl order. Queries without judgments in that split are excluded,
// which is how BEIR computes its averages.
func (d *Dataset) QueriesFor(split string) ([]Query, error) {
	q, ok := d.Qrels[split]
	if !ok {
		return nil, fmt.Errorf("unknown split %q", split)
	}
	var out []Query
	for _, qu := range d.Queries {
		if len(q[qu.ID]) > 0 {
			out = append(out, qu)
		}
	}
	return out, nil
}

// validate checks the cross-file references so that a broken download fails
// loudly instead of silently lowering a metric.
func (d *Dataset) validate() error {
	docs := make(map[string]struct{}, len(d.Docs))
	for _, doc := range d.Docs {
		if _, dup := docs[doc.ID]; dup {
			return fmt.Errorf("duplicate document id %q", doc.ID)
		}
		docs[doc.ID] = struct{}{}
	}
	queries := make(map[string]struct{}, len(d.Queries))
	for _, q := range d.Queries {
		if _, dup := queries[q.ID]; dup {
			return fmt.Errorf("duplicate query id %q", q.ID)
		}
		queries[q.ID] = struct{}{}
	}
	for split, qr := range d.Qrels {
		for qid, rels := range qr {
			if _, ok := queries[qid]; !ok {
				return fmt.Errorf("qrels %s: unknown query id %q", split, qid)
			}
			for did := range rels {
				if _, ok := docs[did]; !ok {
					return fmt.Errorf("qrels %s: unknown document id %q", split, did)
				}
			}
		}
	}
	return nil
}

func readJSONL(name string, fn func(line []byte) error) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20) // abstracts can be long
	n := 0
	for sc.Scan() {
		n++
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return fmt.Errorf("%s line %d: %w", name, n, err)
		}
	}
	return sc.Err()
}

func readQrels(name string) (Qrels, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := Qrels{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if n == 1 {
			if len(cols) != 3 || cols[0] != "query-id" || cols[1] != "corpus-id" || cols[2] != "score" {
				return nil, fmt.Errorf("%s: unexpected header %q", name, line)
			}
			continue
		}
		if len(cols) != 3 {
			return nil, fmt.Errorf("%s line %d: want 3 tab-separated columns, got %d", name, n, len(cols))
		}
		rel, err := strconv.Atoi(cols[2])
		if err != nil {
			return nil, fmt.Errorf("%s line %d: bad score %q", name, n, cols[2])
		}
		if out[cols[0]] == nil {
			out[cols[0]] = map[string]int{}
		}
		out[cols[0]][cols[1]] = rel
	}
	return out, sc.Err()
}
