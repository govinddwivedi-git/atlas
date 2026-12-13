package analysis

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// render shows tokens as "term@pos" so expectations read like the spec.
func render(toks []Token) []string {
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = fmt.Sprintf("%s@%d", t.Term, t.Pos)
	}
	return out
}

func TestAnalyze(t *testing.T) {
	both := DefaultOptions
	classic := Options{}
	camelOnly := Options{CamelCase: true}

	tests := []struct {
		name string
		opts Options
		in   string
		want []string
	}{
		{"empty", both, "", nil},
		{"punctuation only", both, " ... --- !!! ", nil},
		{"lowercase and stem", both, "Running Studies", []string{"run@0", "studi@1"}},
		{"stop word leaves a position gap", both, "The quick fox", []string{"quick@1", "fox@2"}},
		{"stop words in the middle keep distance", both, "state of the art", []string{"state@0", "art@3"}},
		{"trailing period is not part of the token", both, "end.", []string{"end@0"}},

		// Identifiers: the full token shares the position of the first part;
		// the next raw token starts after the last part.
		{"dotted identifier", both, "os.path.join now", []string{"os.path.join@0", "os@0", "path@1", "join@2", "now@3"}},
		{"module path with slash", both, "net/http", []string{"net/http@0", "net@0", "http@1"}},
		{"cpp scope", both, "std::vector", []string{"std::vector@0", "std@0", "vector@1"}},
		{"single colon is a separator", both, "note: text", []string{"note@0", "text@1"}},
		{"snake case", both, "max_open_conns", []string{"max_open_conns@0", "max@0", "open@1", "conn@2"}},
		{"hyphenated word", both, "T-cell", []string{"t-cell@0", "t@0", "cell@1"}},
		{"stop word inside an identifier keeps its position", both, "state-of-the-art", []string{"state-of-the-art@0", "state@0", "art@3"}},

		// CamelCase.
		{"camel case", both, "ReadFile", []string{"readfile@0", "read@0", "file@1"}},
		{"upper-case run before a word", both, "HTTPServer", []string{"httpserver@0", "http@0", "server@1"}},
		{"digits never split", both, "BRCA1 IL6R H1N1", []string{"brca1@0", "il6r@1", "h1n1@2"}},
		{"all caps is one part", both, "DNA", []string{"dna@0"}},

		// Apostrophes.
		{"possessive", both, "patient's data", []string{"patient@0", "data@1"}},
		{"contraction", both, "don't", []string{"dont@0"}},
		{"typographic apostrophe", both, "patient’s", []string{"patient@0"}},

		// Options off.
		{"classic splits on joiners, no full token", classic, "os.path.join", []string{"os@0", "path@1", "join@2"}},
		{"classic does not split camel case", classic, "ReadFile", []string{"readfil@0"}},
		{"camel only has no full token", camelOnly, "ReadFile", []string{"read@0", "file@1"}},

		// Porter2 only knows aeiouy as vowels, so with accented vowels its
		// final-"e" rule does not fire: "ünïcode" is left as is. A known
		// limitation of the English stemmer, pinned here on purpose.
		{"unicode letters are kept and lowercased", both, "Ünïcode ΑΒΓ", []string{"ünïcode@0", "αβγ@1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := render(New(tc.opts).Analyze(tc.in))
			if len(got) == 0 && len(tc.want) == 0 {
				return // nil and empty both mean "no tokens"
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Analyze(%q)\n got %v\nwant %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestLength(t *testing.T) {
	a := New(DefaultOptions)
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"quick brown fox", 3},
		{"state of the art", 2},          // removed stop words are not counted
		{"os.path.join", 3},              // the full token shares a position: not counted
		{"os.path.join and ReadFile", 5}, // 3 + (and removed) + 2
	}
	for _, c := range cases {
		if got := Length(a.Analyze(c.in)); got != c.want {
			t.Errorf("Length(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// Documents and queries must go through identical analysis: the same text
// analyzed twice (and by two Analyzers) gives identical tokens.
func TestAnalyzeIsDeterministic(t *testing.T) {
	text := "The os.path.join function; ReadFile() reads patient's T-cell data."
	a, b := New(DefaultOptions), New(DefaultOptions)
	if !reflect.DeepEqual(a.Analyze(text), a.Analyze(text)) || !reflect.DeepEqual(a.Analyze(text), b.Analyze(text)) {
		t.Fatal("analysis is not deterministic")
	}
}

// A phrase must analyze to the same tokens, shifted only by its start
// position, wherever it appears. This is what makes phrase matching by
// relative position valid for identifiers and stop-word gaps.
func TestPhraseShapeIsContextIndependent(t *testing.T) {
	a := New(DefaultOptions)
	phrase := a.Analyze("os.path.join of paths")
	in := a.Analyze("use os.path.join of paths here")
	// "use" occupies position 0, so every token of the phrase moves by 1.
	var shifted []Token
	for _, tk := range phrase {
		shifted = append(shifted, Token{tk.Term, tk.Pos + 1})
	}
	if !containsSeq(in, shifted) {
		t.Fatalf("phrase tokens %v not found shifted in %v", render(phrase), render(in))
	}
}

func containsSeq(hay, needle []Token) bool {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if reflect.DeepEqual(hay[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

func FuzzAnalyze(f *testing.F) {
	for _, s := range []string{"", "os.path.join", "ReadFile", "state of the art", "a..b", "::", "''", "x'y's", "日本語 テキスト", "\xff\xfe", "A.B-C_D/E::F", strings.Repeat("a.", 50)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, opts := range []Options{{}, {Identifiers: true}, {CamelCase: true}, DefaultOptions} {
			a := New(opts)
			toks := a.Analyze(s) // must not panic
			var prev uint32
			for i, tk := range toks {
				if tk.Term == "" {
					t.Fatalf("empty term at %d for %q", i, s)
				}
				if !utf8.ValidString(tk.Term) {
					t.Fatalf("invalid UTF-8 term %q for %q", tk.Term, s)
				}
				if tk.Pos < prev {
					t.Fatalf("positions decrease at %d: %v for %q", i, render(toks), s)
				}
				prev = tk.Pos
			}
			if n := Length(toks); n > len(toks) {
				t.Fatalf("Length %d > token count %d", n, len(toks))
			}
			if !reflect.DeepEqual(toks, a.Analyze(s)) {
				t.Fatalf("not deterministic for %q", s)
			}
		}
	})
}
