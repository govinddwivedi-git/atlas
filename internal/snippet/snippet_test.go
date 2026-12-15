package snippet

import (
	"fmt"
	"strings"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

func join(ps []Part) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(p.Text)
	}
	return b.String()
}

func matches(ps []Part) []string {
	var m []string
	for _, p := range ps {
		if p.Match {
			m = append(m, strings.TrimSpace(p.Text))
		}
	}
	return m
}

func TestWindowAroundMatchesWithStemming(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	filler := strings.Repeat("lorem ipsum dolor sit amet ", 40)
	text := filler + "Parsing the abstract syntax tree is easy. " + filler
	terms := map[string]bool{}
	for _, tk := range an.Analyze("parse syntax") {
		terms[tk.Term] = true
	}
	ps := Make(text, an, terms, 20)
	if got := matches(ps); len(got) != 2 || got[0] != "Parsing" || got[1] != "syntax" {
		t.Errorf("matched %q (parts %+v)", got, ps)
	}
	if n := len(strings.Fields(strings.ReplaceAll(join(ps), "…", ""))); n > 20 {
		t.Errorf("%d words", n)
	}
	if !strings.HasPrefix(join(ps), "…") || !strings.HasSuffix(join(ps), "…") {
		t.Errorf("window in the middle must be ellipsised: %q", join(ps))
	}
}

func TestPrefersWindowWithMoreDistinctTerms(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	text := "alpha " + strings.Repeat("x ", 50) + "alpha beta gamma " + strings.Repeat("y ", 50)
	terms := map[string]bool{"alpha": true, "beta": true, "gamma": true}
	ps := Make(text, an, terms, 10)
	got := matches(ps)
	if len(got) == 0 || !strings.Contains(strings.Join(got, " "), "beta") {
		t.Errorf("window should be the one with three distinct terms: %q", join(ps))
	}
}

func TestNoMatchReturnsStartAndShortTextIsWhole(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	ps := Make("one two three four five six", an, map[string]bool{"zzz": true}, 3)
	if join(ps) != "one two three…" || len(matches(ps)) != 0 {
		t.Errorf("%q", join(ps))
	}
	ps = Make("just a short text", an, map[string]bool{"short": true}, 50)
	if join(ps) != "just a short text" || strings.Join(matches(ps), "") != "short" {
		t.Errorf("%q %v", join(ps), ps)
	}
	if Make("", an, nil, 10) != nil || Make("x", an, nil, 0) != nil {
		t.Error("empty input")
	}
}

// Markup in the document stays inert text.
func TestDoesNotInterpretMarkup(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	ps := Make(`<script>alert(1)</script> go <b>bold</b>`, an, map[string]bool{"go": true}, 10)
	if !strings.Contains(join(ps), "<script>alert(1)</script>") {
		t.Errorf("text altered: %q", join(ps))
	}
	for _, p := range ps {
		if p.Match && strings.ContainsAny(p.Text, "<>") {
			t.Errorf("markup inside a matched part: %q", p.Text)
		}
	}
}

func TestReassemblesOriginalWords(t *testing.T) {
	an := analysis.New(analysis.DefaultOptions)
	words := make([]string, 200)
	for i := range words {
		words[i] = fmt.Sprintf("w%d", i)
	}
	words[120] = "needle"
	ps := Make(strings.Join(words, " "), an, map[string]bool{"needl": true, "needle": true}, 15)
	got := strings.Fields(strings.ReplaceAll(join(ps), "…", ""))
	// The snippet is a contiguous run of the original words.
	var first int
	fmt.Sscanf(got[0], "w%d", &first)
	for i, w := range got {
		if w != words[first+i] {
			t.Fatalf("not contiguous at %d: %q vs %q", i, w, words[first+i])
		}
	}
}
