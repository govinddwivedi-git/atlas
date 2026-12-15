// Package snippet picks the part of a document to show under a search result
// and marks the words that matched the query.
//
// The server never builds HTML from document text: a snippet is a list of
// parts, each plain text with a flag saying whether it matched, and the page
// inserts the text as text. Untrusted page content therefore cannot inject
// markup.
package snippet

import (
	"strings"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

// Part is a run of snippet text.
type Part struct {
	Text  string `json:"text"`
	Match bool   `json:"match,omitempty"`
}

// Make returns a window of about maxWords words of text with the most distinct
// query terms in it (earliest window on ties). Words match when the analyzer
// turns them into one of queryTerms (so "parsing" matches a query for
// "parse"). If nothing matches, the start of the text is returned.
func Make(text string, an *analysis.Analyzer, queryTerms map[string]bool, maxWords int) []Part {
	words := strings.Fields(text)
	if len(words) == 0 || maxWords <= 0 {
		return nil
	}
	matched := make([][]string, len(words)) // query terms each word matches
	any := false
	for i, w := range words {
		seen := map[string]bool{}
		for _, tk := range an.Analyze(w) {
			if queryTerms[tk.Term] && !seen[tk.Term] {
				seen[tk.Term] = true
				matched[i] = append(matched[i], tk.Term)
				any = true
			}
		}
	}
	start, end := 0, min(maxWords, len(words))
	if any {
		// Slide a window; score = number of distinct query terms inside.
		count := map[string]int{}
		distinct := 0
		add := func(i, delta int) {
			for _, t := range matched[i] {
				if delta > 0 {
					if count[t] == 0 {
						distinct++
					}
					count[t]++
				} else {
					count[t]--
					if count[t] == 0 {
						distinct--
					}
				}
			}
		}
		best, bestStart := -1, 0
		for i := 0; i < len(words); i++ {
			add(i, +1)
			if i >= maxWords {
				add(i-maxWords, -1)
			}
			lo := max(0, i-maxWords+1)
			if distinct > best {
				best, bestStart = distinct, lo
			}
		}
		// Start the window a little before the first match inside it, so the
		// match has some context on the left.
		start = bestStart
		for i := bestStart; i < min(bestStart+maxWords, len(words)); i++ {
			if len(matched[i]) > 0 {
				start = max(bestStart, i-maxWords/4)
				break
			}
		}
		end = min(start+maxWords, len(words))
	}

	var parts []Part
	var run []string
	flush := func(match bool) {
		if len(run) > 0 {
			parts = append(parts, Part{Text: strings.Join(run, " "), Match: match})
			run = nil
		}
	}
	if start > 0 {
		parts = append(parts, Part{Text: "…"})
	}
	curMatch := false
	for i := start; i < end; i++ {
		m := len(matched[i]) > 0
		if m != curMatch {
			flush(curMatch)
			curMatch = m
		}
		run = append(run, words[i])
	}
	flush(curMatch)
	if end < len(words) {
		parts = append(parts, Part{Text: "…"})
	}
	// Spaces between parts: each part's text is joined with single spaces.
	for i := 1; i < len(parts); i++ {
		if parts[i].Text != "…" && parts[i-1].Text != "…" {
			parts[i].Text = " " + parts[i].Text
		}
	}
	return parts
}
