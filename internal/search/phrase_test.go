package search

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

func TestParseQuery(t *testing.T) {
	for _, c := range []struct {
		in      string
		free    string
		phrases []string
	}{
		{"plain words", "plain words", nil},
		{`python "list comprehension" tutorial`, "python   tutorial", []string{"list comprehension"}},
		{`"a b" "c d"`, "   ", []string{"a b", "c d"}},
		{`x "unbalanced phrase`, `x  unbalanced phrase`, nil},
		{`"closed" and "open`, `  and  open`, []string{"closed"}},
		{`""`, " ", []string{""}},
		{``, ``, nil},
		{`"only"`, ` `, []string{"only"}},
		{`a"b"c`, `a c`, []string{"b"}},
		{`"""`, `  `, []string{""}}, // one empty phrase, then a stray quote
	} {
		got := ParseQuery(c.in)
		if got.Free != c.free || !reflect.DeepEqual(got.Phrases, c.phrases) {
			t.Errorf("ParseQuery(%q) = %q %q, want %q %q", c.in, got.Free, got.Phrases, c.free, c.phrases)
		}
	}
}

func TestAnalyzePhraseKeepsStopWordGaps(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	got := AnalyzePhrase(an, "state of the art")
	want := Phrase{{"state", 0}, {"art", 3}} // "of" and "the" occupy positions 1 and 2
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if AnalyzePhrase(an, "of the") != nil || AnalyzePhrase(an, "") != nil || AnalyzePhrase(an, "!!!") != nil {
		t.Error("a phrase with no content terms must be nil")
	}
	// Leading stop words only move the base; offsets are relative.
	if got := AnalyzePhrase(an, "the art"); !reflect.DeepEqual(got, Phrase{{"art", 0}}) {
		t.Errorf("the art: %+v", got)
	}
}

// ---- brute-force reference -------------------------------------------------

type posTok = analysis.Token

// gapTokens makes n tokens with strictly increasing positions that skip
// numbers now and then (as dropped stop words do), and sometimes put a second
// term at the same position (as the identifier option does).
func gapTokens(rng *rand.Rand, vocab []string, n int) []posTok {
	var out []posTok
	pos := uint32(rng.Intn(3))
	for i := 0; i < n; i++ {
		out = append(out, posTok{Term: vocab[rng.Intn(len(vocab))], Pos: pos})
		if rng.Intn(12) == 0 { // overlapping token
			out = append(out, posTok{Term: vocab[rng.Intn(len(vocab))], Pos: pos})
		}
		pos += 1 + uint32(rng.Intn(5)/4+rng.Intn(9)/8)
	}
	return out
}

// bruteMatch is the definition of a phrase match, written straight from it.
func bruteMatch(d index.Document, ph Phrase) bool {
	for _, field := range [][]posTok{d.Title, d.Body} {
		has := map[posTok]bool{}
		for _, tk := range field {
			has[tk] = true
		}
		for _, tk := range field {
			if tk.Term != ph[0].Term {
				continue
			}
			ok := true
			for _, pt := range ph {
				if !has[posTok{Term: pt.Term, Pos: tk.Pos + pt.Offset}] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func phraseKeys(phs []Phrase, free []string) []index.TermKey {
	seen := map[string]bool{}
	var keys []index.TermKey
	add := func(t string) {
		if !seen[t] {
			seen[t] = true
			for f := uint8(0); f < index.NumFields; f++ {
				keys = append(keys, index.TermKey{Field: f, Term: t})
			}
		}
	}
	for _, t := range free {
		add(t)
	}
	for _, ph := range phs {
		for _, pt := range ph {
			add(pt.Term)
		}
	}
	sortKeys(keys)
	return keys
}

// Every algorithm, on memory and on disk, must return exactly the documents
// that match the phrase by the definition above, ranked by the usual scores.
func TestPhraseFilterMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(31))
	var matched, rejected int
	for trial := 0; trial < 30; trial++ {
		vocab := make([]string, 4+rng.Intn(8))
		for i := range vocab {
			vocab[i] = fmt.Sprintf("w%d", i)
		}
		var docs []index.Document
		for i := 0; i < 100+rng.Intn(500); i++ {
			docs = append(docs, index.Document{
				ExtID: fmt.Sprintf("doc%05d", i),
				Title: gapTokens(rng, vocab, rng.Intn(6)),
				Body:  gapTokens(rng, vocab, rng.Intn(40)),
			})
		}
		m := build(t, docs...)
		seg := writeAndOpen(t, m)

		for q := 0; q < 25; q++ {
			// 1-2 phrases, mostly cut out of a real document so matches exist.
			var phs []Phrase
			for n := 1 + rng.Intn(2); n > 0; n-- {
				var ph Phrase
				if rng.Intn(4) != 0 {
					d := docs[rng.Intn(len(docs))]
					field := d.Body
					if rng.Intn(4) == 0 {
						field = d.Title
					}
					if len(field) == 0 {
						continue
					}
					lo := rng.Intn(len(field))
					hi := min(len(field), lo+1+rng.Intn(4))
					for _, tk := range field[lo:hi] {
						ph = append(ph, PhraseTerm{Term: tk.Term, Offset: tk.Pos - field[lo].Pos})
					}
				} else {
					for off := uint32(0); off < uint32(1+rng.Intn(3)); off += 1 + uint32(rng.Intn(2)) {
						ph = append(ph, PhraseTerm{Term: vocab[rng.Intn(len(vocab))], Offset: off})
					}
				}
				if len(ph) > 0 {
					phs = append(phs, ph)
				}
			}
			if len(phs) == 0 {
				continue
			}
			var free []string
			for i := rng.Intn(3); i > 0; i-- {
				free = append(free, vocab[rng.Intn(len(vocab))])
			}
			keys := phraseKeys(phs, free)
			p := randomParams(rng)
			k := []int{1, 5, 20, 1000}[rng.Intn(4)]

			// Reference: rank everyone by BM25, keep documents the definition accepts.
			st := CollectStats(m, keys)
			all := ExhaustiveQuery(m, st, p, Query{Keys: keys}, len(docs)).Hits
			var want []Hit
			for _, h := range all {
				ok := true
				for _, ph := range phs {
					if !bruteMatch(docs[h.Doc], ph) {
						ok = false
						break
					}
				}
				if ok {
					want = append(want, h)
				}
			}
			matched += len(want)
			rejected += len(all) - len(want)
			if len(want) > k {
				want = want[:k]
			}

			for name, r := range map[string]index.Reader{"mem": m, "disk": seg} {
				for _, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
					st := CollectStats(r, keys)
					got := Run(algo, r, st, p, Query{Keys: keys, NewFilter: func() DocFilter { return NewPhraseFilter(r, phs) }}, k)
					if len(got.Hits) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got.Hits, want)) {
						t.Fatalf("trial %d q %d %s %v k=%d phrases=%+v\nwant %+v\ngot  %+v", trial, q, name, algo, k, phs, want, got.Hits)
					}
				}
			}
		}
		if err := seg.Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d (query, document) pairs accepted by phrases, %d rejected", matched, rejected)
	if matched < 500 || rejected < 500 {
		t.Fatalf("the test is not discriminating: %d accepted, %d rejected", matched, rejected)
	}
}

// ---- end to end through the analyzer ---------------------------------------

func analyzedDocs(t *testing.T, an *analysis.Analyzer, docs [][3]string) *index.Mem {
	t.Helper()
	m := index.NewMem()
	for _, d := range docs {
		if _, err := m.Add(index.Document{ExtID: d[0], Title: an.Analyze(d[1]), Body: an.Analyze(d[2])}); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func ids(h []Hit) []string {
	out := make([]string, len(h))
	for i, x := range h {
		out[i] = x.ExtID
	}
	return out
}

func TestPhraseQueriesEndToEnd(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	m := analyzedDocs(t, an, [][3]string{
		{"exact", "", "this is the state of the art in parsing"},
		{"wildcard", "", "a state or a art form"},           // stop words in between: matches (wildcards)
		{"reversed", "", "art of the state"},                // wrong order
		{"apart", "", "state parsing art"},                  // terms present, not adjacent
		{"title", "State of the Art", "unrelated body"},     // phrase in the title only
		{"split", "state", "of the art"},                    // phrase spread over two fields
		{"gap", "", "state of art"},                         // one stop word where two are required
		{"twice", "", "state state of the art art"},         // repeated words
		{"other", "", "something about list comprehension"}, // for the second phrase
		{"both", "", "state of the art list comprehension"},
	})
	q := func(text string) Query { return NewQuery(m, an, text) }
	run := func(text string) []string {
		query := q(text)
		st := CollectStats(m, query.Keys)
		var res [3][]string
		for i, algo := range []Algorithm{AlgoExhaustive, AlgoWAND, AlgoBlockMaxWAND} {
			// The same Query value is run three times: each run must get its own filter.
			res[i] = sorted(ids(Run(algo, m, st, DefaultParams, query, 100).Hits))
		}
		if !reflect.DeepEqual(res[0], res[1]) || !reflect.DeepEqual(res[0], res[2]) {
			t.Fatalf("%q: algorithms disagree: %v", text, res)
		}
		return res[0]
	}
	all9 := []string{"apart", "both", "exact", "gap", "reversed", "split", "title", "twice", "wildcard"}
	for _, c := range []struct {
		q    string
		want []string
	}{
		{`"state of the art"`, []string{"both", "exact", "title", "twice", "wildcard"}},
		{`"state art"`, nil}, // adjacent only; no document has them adjacent
		{`"art of the state"`, []string{"reversed"}},
		{`"state of the art" "list comprehension"`, []string{"both"}},
		{`"state of the art" parsing`, []string{"both", "exact", "title", "twice", "wildcard"}}, // the free word only scores
		{`"the of"`, nil},          // only stop words: ignored, nothing else in the query
		{`"nonexistentword"`, nil}, // a term absent from the index: nothing
		{`"state"`, all9},          // a one-word phrase is a required word
	} {
		got := run(c.q)
		if len(c.want) == 0 && len(got) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got  %v\n want %v", c.q, got, c.want)
		}
	}
	// Without quotes the same words are an OR query and match every document
	// with any of them: no filter.
	if q := NewQuery(m, an, "state of the art"); q.NewFilter != nil {
		t.Error("an unquoted query must not carry a filter")
	}
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}
