package search

import (
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

// toks builds tokens at consecutive positions, bypassing the analyzer so the
// tests control exactly which terms exist.
func toks(terms ...string) []analysis.Token {
	out := make([]analysis.Token, len(terms))
	for i, t := range terms {
		out[i] = analysis.Token{Term: t, Pos: uint32(i)}
	}
	return out
}

func build(t *testing.T, docs ...index.Document) *index.Mem {
	t.Helper()
	m := index.NewMem()
	for _, d := range docs {
		if _, err := m.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func tk(field uint8, term string) index.TermKey { return index.TermKey{Field: field, Term: term} }

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// Hand computation, body field only (titles empty), k1=1.2, b=0.75:
//
//	d0 body "x x y"   len 3
//	d1 body "x z"     len 2
//	d2 body "z z z z" len 4        N=3, avgLen = 9/3 = 3
//
// Query "x": df=2.
//
//	idf = ln(1 + (3-2+0.5)/(2+0.5)) = ln(1.6)
//	d0: tf=2, len=3: norm = 1-0.75+0.75*3/3 = 1.0
//	    ts = 2.2*2 / (2 + 1.2*1.0)  = 4.4/3.2  = 1.375
//	d1: tf=1, len=2: norm = 0.25+0.75*2/3 = 0.75
//	    ts = 2.2*1 / (1 + 1.2*0.75) = 2.2/1.9
func TestBM25HandComputed(t *testing.T) {
	m := build(t,
		index.Document{ExtID: "d0", Body: toks("x", "x", "y")},
		index.Document{ExtID: "d1", Body: toks("x", "z")},
		index.Document{ExtID: "d2", Body: toks("z", "z", "z", "z")},
	)
	keys := []index.TermKey{{Field: index.FieldBody, Term: "x"}}
	res := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, 10)

	idf := math.Log(1.6)
	want := []struct {
		ext   string
		score float64
	}{
		{"d0", idf * 4.4 / 3.2},
		{"d1", idf * 2.2 / 1.9},
	}
	if len(res.Hits) != len(want) {
		t.Fatalf("hits = %+v, want 2 (d2 has no 'x')", res.Hits)
	}
	for i, w := range want {
		if res.Hits[i].ExtID != w.ext || !near(res.Hits[i].Score, w.score) {
			t.Errorf("hit %d = %s %.15f, want %s %.15f", i, res.Hits[i].ExtID, res.Hits[i].Score, w.ext, w.score)
		}
	}
	if res.Counters.PostingsScored != 2 {
		t.Errorf("PostingsScored = %d, want 2", res.Counters.PostingsScored)
	}
}

// Title boost. d0 also has title "x": title lengths 1,0,0 -> title avgLen 1/3.
// Title df of x = 1:
//
//	idf_t = ln(1 + (3-1+0.5)/(1+0.5)) = ln(8/3)
//	tf=1, len=1: norm = 0.25 + 0.75*1/(1/3) = 2.5 ; ts = 2.2/(1+1.2*2.5) = 2.2/4 = 0.55
//	contribution = titleBoost(2.0) * idf_t * 0.55
//
// d0 total = body contribution (as above) + that.
func TestTitleBoostHandComputed(t *testing.T) {
	m := build(t,
		index.Document{ExtID: "d0", Title: toks("x"), Body: toks("x", "x", "y")},
		index.Document{ExtID: "d1", Body: toks("x", "z")},
		index.Document{ExtID: "d2", Body: toks("z", "z", "z", "z")},
	)
	keys := []index.TermKey{tk(index.FieldTitle, "x"), tk(index.FieldBody, "x")}
	res := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, 10)

	// body avgLen is 9/3=3 here as well (title tokens are a separate field).
	want := math.Log(1.6)*4.4/3.2 + 2.0*math.Log(8.0/3.0)*0.55
	if res.Hits[0].ExtID != "d0" || !near(res.Hits[0].Score, want) {
		t.Fatalf("d0 score = %.15f, want %.15f", res.Hits[0].Score, want)
	}
	// With boost 0 the title must not matter.
	p0 := DefaultParams
	p0.TitleBoost = 0
	res0 := Exhaustive(m, CollectStats(m, keys), p0, keys, 10)
	if !near(res0.Hits[0].Score, math.Log(1.6)*4.4/3.2) {
		t.Fatalf("boost 0 score = %.15f", res0.Hits[0].Score)
	}
}

// A term in every document must still score above zero (idf stays positive),
// and rarer terms must score higher than common ones for equal tf and length.
func TestIDFPositiveAndMonotone(t *testing.T) {
	if IDF(10, 10) <= 0 {
		t.Fatalf("IDF(10,10) = %v, want > 0", IDF(10, 10))
	}
	for df := uint64(1); df < 10; df++ {
		if !(IDF(10, df) > IDF(10, df+1)) {
			t.Fatalf("IDF not decreasing in df at %d", df)
		}
	}
}

// Equal scores are ordered by external ID, whatever order documents were added.
func TestTieBreakByExternalID(t *testing.T) {
	for _, order := range [][]string{{"b", "a", "c"}, {"c", "b", "a"}, {"a", "c", "b"}} {
		var docs []index.Document
		for _, id := range order {
			docs = append(docs, index.Document{ExtID: id, Body: toks("x")})
		}
		m := build(t, docs...)
		keys := []index.TermKey{tk(index.FieldBody, "x")}
		res := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, 2)
		got := []string{res.Hits[0].ExtID, res.Hits[1].ExtID}
		if !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Errorf("insertion order %v: top 2 = %v, want [a b]", order, got)
		}
	}
}

func TestQueryKeys(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	keys := QueryKeys(an, "Cells cell the CELL zebra")
	want := []index.TermKey{
		tk(index.FieldTitle, "cell"), tk(index.FieldTitle, "zebra"),
		tk(index.FieldBody, "cell"), tk(index.FieldBody, "zebra"),
	}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %v\nwant %v", keys, want)
	}
	if got := QueryKeys(an, "the of and"); len(got) != 0 {
		t.Fatalf("all-stop-word query gave %v", got)
	}
}

func TestExhaustiveEdgeCases(t *testing.T) {
	m := build(t, index.Document{ExtID: "a", Body: toks("x")}, index.Document{ExtID: "b", Body: toks("x", "y")})
	keys := []index.TermKey{tk(index.FieldBody, "x"), tk(index.FieldBody, "missing")}
	st := CollectStats(m, keys)

	if got := Exhaustive(m, st, DefaultParams, keys, 0).Hits; len(got) != 0 {
		t.Errorf("k=0 gave %v", got)
	}
	if got := Exhaustive(m, st, DefaultParams, keys, 100).Hits; len(got) != 2 {
		t.Errorf("k larger than matches gave %d hits, want 2", len(got))
	}
	only := []index.TermKey{tk(index.FieldBody, "missing")}
	if got := Exhaustive(m, CollectStats(m, only), DefaultParams, only, 5).Hits; len(got) != 0 {
		t.Errorf("no-match query gave %v", got)
	}
	if got := Exhaustive(m, st, DefaultParams, nil, 5).Hits; len(got) != 0 {
		t.Errorf("empty query gave %v", got)
	}
	// A repeated key must not double-count.
	dup := []index.TermKey{tk(index.FieldBody, "x"), tk(index.FieldBody, "x")}
	one := []index.TermKey{tk(index.FieldBody, "x")}
	a := Exhaustive(m, CollectStats(m, dup), DefaultParams, dup, 5).Hits
	b := Exhaustive(m, CollectStats(m, one), DefaultParams, one, 5).Hits
	if !reflect.DeepEqual(a, b) {
		t.Errorf("duplicate key changed the result: %v vs %v", a, b)
	}
}

// TopK must equal "sort everything, take k", including with heavy score ties.
func TestTopKMatchesFullSort(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 500; trial++ {
		n := rng.Intn(60)
		k := rng.Intn(20)
		hits := make([]Hit, n)
		for i := range hits {
			// Few distinct scores -> many ties; external IDs are unique.
			hits[i] = Hit{Doc: index.DocID(i), ExtID: fmt.Sprintf("id%03d", i), Score: float64(rng.Intn(5))}
		}
		rng.Shuffle(len(hits), func(i, j int) { hits[i], hits[j] = hits[j], hits[i] })

		top := NewTopK(k)
		for _, h := range hits {
			top.Push(h)
		}
		got := top.Sorted()

		all := append([]Hit(nil), hits...)
		sort.Slice(all, func(i, j int) bool { return Better(all[i], all[j]) })
		if k < len(all) {
			all = all[:k]
		}
		if len(got) == 0 && len(all) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, all) {
			t.Fatalf("trial %d (n=%d k=%d):\n got %v\nwant %v", trial, n, k, got, all)
		}
	}
}

func TestTopKThreshold(t *testing.T) {
	top := NewTopK(2)
	if _, full := top.Threshold(); full {
		t.Fatal("empty heap reported full")
	}
	top.Push(Hit{ExtID: "a", Score: 5})
	if _, full := top.Threshold(); full {
		t.Fatal("heap with 1 of 2 reported full")
	}
	top.Push(Hit{ExtID: "b", Score: 3})
	if s, full := top.Threshold(); !full || s != 3 {
		t.Fatalf("threshold = %v %v, want 3 true", s, full)
	}
	top.Push(Hit{ExtID: "c", Score: 4})
	if s, _ := top.Threshold(); s != 4 {
		t.Fatalf("after better hit threshold = %v, want 4", s)
	}
}

// Exhaustive must agree with an independent brute force that never touches the
// postings: it recounts term frequencies, document frequencies and lengths
// directly from the documents' tokens and scores every document.
func TestExhaustiveMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	vocab := make([]string, 25)
	for i := range vocab {
		vocab[i] = fmt.Sprintf("w%02d", i)
	}
	randToks := func(n int) []analysis.Token {
		ts := make([]string, n)
		for i := range ts {
			ts[i] = vocab[rng.Intn(len(vocab))]
		}
		return toks(ts...)
	}

	for trial := 0; trial < 60; trial++ {
		var docs []index.Document
		for i := 0; i < 1+rng.Intn(80); i++ {
			docs = append(docs, index.Document{
				ExtID: fmt.Sprintf("doc%03d", i),
				Title: randToks(rng.Intn(5)),
				Body:  randToks(rng.Intn(30)),
			})
		}
		rng.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
		m := build(t, docs...)

		var keys []index.TermKey
		for _, w := range rng.Perm(len(vocab))[:1+rng.Intn(5)] {
			for f := uint8(0); f < index.NumFields; f++ {
				keys = append(keys, index.TermKey{Field: f, Term: vocab[w]})
			}
		}
		sortKeys(keys)
		k := 1 + rng.Intn(15)

		got := Exhaustive(m, CollectStats(m, keys), DefaultParams, keys, k).Hits
		want := bruteForce(docs, keys, k)
		if len(got) != len(want) {
			t.Fatalf("trial %d: %d hits, brute force %d", trial, len(got), len(want))
		}
		for i := range want {
			if got[i].ExtID != want[i].ExtID || got[i].Score != want[i].Score {
				t.Fatalf("trial %d rank %d: got %s %.17g, want %s %.17g", trial, i, got[i].ExtID, got[i].Score, want[i].ExtID, want[i].Score)
			}
		}
	}
}

func bruteForce(docs []index.Document, keys []index.TermKey, k int) []Hit {
	field := func(d index.Document, f uint8) []analysis.Token {
		if f == index.FieldTitle {
			return d.Title
		}
		return d.Body
	}
	st := Stats{NumDocs: uint64(len(docs)), DF: map[index.TermKey]uint64{}}
	for _, d := range docs {
		for f := uint8(0); f < index.NumFields; f++ {
			st.TotalLen[f] += uint64(analysis.Length(field(d, f)))
		}
	}
	count := func(d index.Document, key index.TermKey) uint32 {
		var n uint32
		for _, tk := range field(d, key.Field) {
			if tk.Term == key.Term {
				n++
			}
		}
		return n
	}
	for _, key := range keys {
		for _, d := range docs {
			if count(d, key) > 0 {
				st.DF[key]++
			}
		}
	}
	var hits []Hit
	for _, d := range docs {
		var score float64
		matched := false
		for _, key := range keys { // keys are already in (field, term) order
			tf := count(d, key)
			if tf == 0 {
				continue
			}
			matched = true
			score += NewTermScorer(DefaultParams, st, key).Score(tf, uint32(analysis.Length(field(d, key.Field))))
		}
		if matched {
			hits = append(hits, Hit{ExtID: d.ExtID, Score: score})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return Better(hits[i], hits[j]) })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}
