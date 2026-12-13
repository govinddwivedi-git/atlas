// Package analysis turns text into position-annotated index terms.
//
// The same Analyzer must be used for documents and for queries; otherwise a
// query term can never match the form that was indexed.
package analysis

import (
	"strings"

	"github.com/kljensen/snowball/english"
)

// Token is one index term and its position in the token stream.
type Token struct {
	Term string
	Pos  uint32
}

// Options selects the analysis variants. Both are measured on the SciFact
// development split before the default is chosen.
type Options struct {
	// Identifiers: a raw token with several parts ("os.path.join") also emits
	// the full lowercased token at the position of its first part.
	Identifiers bool
	// CamelCase: split "readFile" into "read", "file".
	CamelCase bool
}

// DefaultOptions is what the live-documentation index will use.
var DefaultOptions = Options{Identifiers: true, CamelCase: true}

// Analyzer is stateless after construction and safe for concurrent use.
type Analyzer struct {
	opts Options
}

// New returns an Analyzer with the given options.
func New(opts Options) *Analyzer { return &Analyzer{opts: opts} }

// Analyze returns the tokens of text, ordered by position (non-decreasing).
//
// Positions: every part of a raw token occupies one position, so a raw token
// with n parts advances the counter by n. Stop words are removed but their
// positions are still consumed, which keeps phrase distances honest. The full
// identifier token (if emitted) shares the position of the first part.
func (a *Analyzer) Analyze(text string) []Token {
	var out []Token
	var pos uint32
	for _, raw := range rawTokens(text) {
		// Without Identifiers and CamelCase a raw token with joiners is still
		// split on them: classic tokenization.
		parts := splitParts(raw, a.opts.CamelCase)
		if len(parts) == 0 {
			continue
		}
		if a.opts.Identifiers && len(parts) > 1 {
			out = append(out, Token{Term: normalizedFull(raw), Pos: pos})
		}
		for i, p := range parts {
			p = strings.ToLower(p)
			if IsStopWord(p) {
				continue
			}
			out = append(out, Token{Term: stem(p), Pos: pos + uint32(i)})
		}
		pos += uint32(len(parts))
	}
	return out
}

// Length is the field length used by BM25: the number of distinct positions
// among the tokens. The full identifier token shares a position with its
// first part, so it does not inflate the length (Lucene's discountOverlaps).
// Removed stop words are not counted either.
func Length(toks []Token) int {
	n := 0
	for i, t := range toks {
		if i == 0 || t.Pos != toks[i-1].Pos {
			n++
		}
	}
	return n
}

// stem applies English Snowball (Porter2). stemStopWords=true makes the
// library ignore its own stop list; ours (applied earlier) is the only one.
func stem(w string) string { return english.Stem(w, true) }
