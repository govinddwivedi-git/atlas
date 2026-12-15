// Package suggest provides spelling correction ("did you mean") and prefix
// autocomplete.
//
// Spelling uses the words as they appear in the documents (lowercased, not
// stemmed): the index stores stems, and a stem such as "analyz" is not
// something to suggest to a person.
package suggest

import (
	"sort"
	"strings"
	"unicode"
)

// MaxEdits is the largest edit distance Speller supports.
const MaxEdits = 2

// maxWordLen: longer words are neither indexed for correction nor corrected
// (their delete neighbourhoods are large and typos in them are rarely
// recoverable anyway).
const maxWordLen = 24

// Words splits text into lowercase words of letters and digits.
func Words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Speller finds dictionary words within edit distance 2 of a given word.
//
// Distance is the optimal string alignment distance: insertions, deletions,
// substitutions and transpositions of two adjacent letters each cost 1. The
// index is SymSpell's: every dictionary word is stored under each string that
// can be obtained by deleting up to 2 of its letters. Two words within
// distance 2 then share at least one such "delete" key, so a lookup generates
// the query's deletes, collects the words stored under them and verifies each
// candidate with the real distance. This finds every word within distance 2
// (verified against a scan in the tests) at a cost independent of the
// dictionary size.
type Speller struct {
	freq    map[string]int
	deletes map[string][]string
}

// NewSpeller builds a speller from word frequencies.
func NewSpeller(freq map[string]int) *Speller {
	s := &Speller{freq: map[string]int{}, deletes: map[string][]string{}}
	for w, f := range freq {
		if f <= 0 || w == "" || len([]rune(w)) > maxWordLen {
			continue
		}
		s.freq[w] = f
		for d := range deletesUpTo(w, MaxEdits) {
			s.deletes[d] = append(s.deletes[d], w)
		}
	}
	return s
}

// Freq is the frequency of w in the dictionary (0 if absent).
func (s *Speller) Freq(w string) int { return s.freq[w] }

// Candidate is a suggested word.
type Candidate struct {
	Word     string
	Distance int
	Freq     int
}

// Suggest returns dictionary words within maxEdits (0..MaxEdits) of word,
// best first: smaller distance, then higher frequency, then alphabetical. A
// word that is itself in the dictionary is returned first with distance 0.
func (s *Speller) Suggest(word string, maxEdits int) []Candidate {
	word = strings.ToLower(word)
	if maxEdits > MaxEdits {
		maxEdits = MaxEdits
	}
	if word == "" || len([]rune(word)) > maxWordLen {
		return nil
	}
	seen := map[string]bool{}
	var out []Candidate
	consider := func(w string) {
		if seen[w] {
			return
		}
		seen[w] = true
		if d := Distance(word, w, maxEdits); d >= 0 {
			out = append(out, Candidate{Word: w, Distance: d, Freq: s.freq[w]})
		}
	}
	if _, ok := s.freq[word]; ok {
		consider(word)
	}
	for d := range deletesUpTo(word, maxEdits) {
		if _, ok := s.freq[d]; ok {
			consider(d) // the query with letters deleted may itself be a word
		}
		for _, w := range s.deletes[d] {
			consider(w)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Distance != b.Distance {
			return a.Distance < b.Distance
		}
		if a.Freq != b.Freq {
			return a.Freq > b.Freq
		}
		return a.Word < b.Word
	})
	return out
}

// CorrectQuery suggests a corrected version of a query: every word that is not
// in the dictionary is replaced by its best suggestion (at most maxEdits away),
// others are kept. It returns the corrected text and whether anything changed.
func (s *Speller) CorrectQuery(text string, maxEdits int) (string, bool) {
	words := Words(text)
	changed := false
	for i, w := range words {
		if s.freq[w] > 0 {
			continue
		}
		if c := s.Suggest(w, maxEdits); len(c) > 0 {
			words[i] = c[0].Word
			changed = true
		}
	}
	return strings.Join(words, " "), changed
}

// deletesUpTo returns every string obtainable from w by deleting up to n
// letters (including w itself and, for short words, the empty string: "a" and "c" are one substitution apart and share only that key).
func deletesUpTo(w string, n int) map[string]struct{} {
	out := map[string]struct{}{w: {}}
	frontier := []string{w}
	for step := 0; step < n; step++ {
		var next []string
		for _, f := range frontier {
			r := []rune(f)
			if len(r) == 0 {
				continue
			}
			for i := range r {
				d := string(r[:i]) + string(r[i+1:])
				if _, ok := out[d]; !ok {
					out[d] = struct{}{}
					next = append(next, d)
				}
			}
		}
		frontier = next
	}
	return out
}

// Distance is the optimal string alignment distance between a and b, or -1 if
// it exceeds max.
func Distance(a, b string, max int) int {
	ra, rb := []rune(a), []rune(b)
	if d := len(ra) - len(rb); d > max || -d > max {
		return -1
	}
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
			rowMin = min(rowMin, v)
		}
		if rowMin > max {
			return -1
		}
		prev2, prev, cur = prev, cur, prev2
	}
	if prev[len(rb)] > max {
		return -1
	}
	return prev[len(rb)]
}
