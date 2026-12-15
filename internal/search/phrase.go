package search

import (
	"sort"
	"strings"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
	"github.com/govinddwivedi-git/atlas/internal/index"
)

// Phrase queries.
//
// Syntax: text in double quotes is a phrase. Everything outside quotes is
// ordinary free text. An unbalanced quote is not special: it is ignored.
//
//	python "list comprehension" tutorial
//
// Semantics, chosen for being simple and exactly checkable:
//
//   - A phrase is a hard filter. A document is returned only if, for every
//     phrase of the query, some single field (title or body) contains the
//     phrase's terms at the same relative positions as in the query.
//   - Scoring is unchanged: BM25 summed over every term of the query, phrase
//     terms included, exactly as for a query without quotes. Documents that
//     pass the filter are ranked as before; the phrase does not add a bonus.
//     (Rejected: scoring a phrase as its own pseudo-term with the phrase
//     frequency as tf, as Lucene does. It needs a phrase IDF and loses the
//     property that all algorithms use one scoring function over postings.)
//   - Positions come from the analyzer, which keeps the position of every
//     dropped stop word. So "state of the art" matches the text "state of the
//     art" and also "state or a art", where the two dropped words only have to
//     occupy the two positions between. Stop words inside a phrase act as
//     single-word wildcards. A phrase made only of stop words is ignored.
//   - A phrase of one word is a required word.
//   - A phrase that contains a term absent from the index matches nothing, so
//     the whole query returns nothing.
//
// The filter makes phrase queries slower than plain ones: candidates are still
// produced by the OR of all terms and rejected afterwards. A conjunctive
// candidate generator would be faster; it is not done here.

// ParsedQuery is the query text split into free text and phrases.
type ParsedQuery struct {
	Free    string
	Phrases []string
}

// ParseQuery splits text on double quotes.
func ParseQuery(text string) ParsedQuery {
	parts := strings.Split(text, `"`)
	var free []string
	var pq ParsedQuery
	for i, part := range parts {
		// Part i is quoted when it is odd-numbered and a closing quote follows.
		if i%2 == 1 && i < len(parts)-1 {
			pq.Phrases = append(pq.Phrases, part)
		} else {
			free = append(free, part)
		}
	}
	pq.Free = strings.Join(free, " ")
	return pq
}

// PhraseTerm is one token of a phrase: a term and its position relative to the
// first token.
type PhraseTerm struct {
	Term   string
	Offset uint32
}

// Phrase is the analyzed tokens of one quoted phrase, in position order.
type Phrase []PhraseTerm

// AnalyzePhrase runs the analyzer over a phrase. It returns nil if nothing is
// left (only stop words or punctuation).
func AnalyzePhrase(an *analysis.Analyzer, text string) Phrase {
	toks := an.Analyze(text)
	if len(toks) == 0 {
		return nil
	}
	base := toks[0].Pos
	for _, tk := range toks {
		base = min(base, tk.Pos)
	}
	p := make(Phrase, len(toks))
	for i, tk := range toks {
		p[i] = PhraseTerm{Term: tk.Term, Offset: tk.Pos - base}
	}
	sort.SliceStable(p, func(i, j int) bool { return p[i].Offset < p[j].Offset })
	return p
}

// NewQuery builds the Query for query text that may contain phrases. The
// scored keys are every term of the text (free and in phrases), once each, in
// both fields; the filter is present only if there is at least one non-empty
// phrase.
func NewQuery(r index.Reader, an *analysis.Analyzer, text string) Query {
	pq := ParseQuery(text)
	seen := map[string]struct{}{}
	var terms []string
	add := func(t string) {
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			terms = append(terms, t)
		}
	}
	for _, tk := range an.Analyze(pq.Free) {
		add(tk.Term)
	}
	var phrases []Phrase
	for _, ptext := range pq.Phrases {
		if ph := AnalyzePhrase(an, ptext); ph != nil {
			phrases = append(phrases, ph)
			for _, pt := range ph {
				add(pt.Term)
			}
		}
	}
	var keys []index.TermKey
	for _, t := range terms {
		for f := uint8(0); f < index.NumFields; f++ {
			keys = append(keys, index.TermKey{Field: f, Term: t})
		}
	}
	sortKeys(keys)
	q := Query{Keys: keys}
	if len(phrases) > 0 {
		q.NewFilter = func() DocFilter { return NewPhraseFilter(r, phrases) }
	}
	return q
}

// PhraseFilter accepts documents that contain every phrase (see above). It
// holds postings iterators, so it serves one execution (Query.NewFilter makes a
// new one each time), is not safe for concurrent use, and Match must be called
// with increasing document IDs.
type PhraseFilter struct {
	phrases []phraseMatcher
}

// phraseMatcher checks one phrase in each field.
type phraseMatcher struct {
	byField [index.NumFields]*fieldMatcher // nil if the field cannot contain the phrase
}

type fieldMatcher struct {
	terms []fmTerm   // distinct terms; terms[0] has offset 0
	pos   [][]uint32 // scratch: the current document's positions per term
}

type fmTerm struct {
	it      index.PostingsIterator
	offsets []uint32
}

// NewPhraseFilter opens the postings the phrases need. A field in which some
// term does not occur at all is dropped up front.
func NewPhraseFilter(r index.Reader, phrases []Phrase) *PhraseFilter {
	f := &PhraseFilter{}
	for _, ph := range phrases {
		var pm phraseMatcher
		for field := uint8(0); field < index.NumFields; field++ {
			fm := &fieldMatcher{}
			idx := map[string]int{}
			ok := true
			for _, pt := range ph {
				i, seen := idx[pt.Term]
				if !seen {
					key := index.TermKey{Field: field, Term: pt.Term}
					if r.DF(key) == 0 {
						ok = false
						break
					}
					i = len(fm.terms)
					idx[pt.Term] = i
					fm.terms = append(fm.terms, fmTerm{it: r.Postings(key)})
				}
				fm.terms[i].offsets = append(fm.terms[i].offsets, pt.Offset)
			}
			if ok {
				pm.byField[field] = fm
			}
		}
		f.phrases = append(f.phrases, pm)
	}
	return f
}

// Match implements DocFilter.
func (f *PhraseFilter) Match(doc index.DocID) bool {
	for i := range f.phrases {
		found := false
		for _, fm := range f.phrases[i].byField {
			if fm != nil && fm.matches(doc) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// matches reports whether the phrase occurs in this field of doc: some anchor
// position a such that every (term, offset) has the term at a+offset.
func (fm *fieldMatcher) matches(doc index.DocID) bool {
	fm.pos = fm.pos[:0]
	for i := range fm.terms {
		if fm.terms[i].it.Advance(doc) != doc {
			return false
		}
		// Each iterator owns its position buffer, so all lists can be held at once.
		fm.pos = append(fm.pos, fm.terms[i].it.Positions())
	}
	// terms[0] has offset 0, so its positions are the candidate anchors.
	for _, a := range fm.pos[0] {
		ok := true
	check:
		for i := range fm.terms {
			pos := fm.pos[i]
			for _, off := range fm.terms[i].offsets {
				want := a + off
				j := sort.Search(len(pos), func(k int) bool { return pos[k] >= want })
				if j == len(pos) || pos[j] != want {
					ok = false
					break check
				}
			}
		}
		if ok {
			return true
		}
	}
	return false
}
