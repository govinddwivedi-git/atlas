package suggest

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"", "", 0}, {"a", "a", 0}, {"abc", "abd", 1}, {"abc", "ab", 1}, {"ab", "abc", 1},
		{"ab", "ba", 1}, {"abcd", "acbd", 1}, {"ca", "abc", 3 /* OSA, not Damerau-Levenshtein (2) */},
		{"kitten", "sitting", 3}, {"flaw", "lawn", 2}, {"über", "uber", 1}, {"日本語", "日本", 1},
	} {
		got := Distance(c.a, c.b, 10)
		if got != c.want {
			t.Errorf("Distance(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got2 := Distance(c.b, c.a, 10); got2 != got {
			t.Errorf("not symmetric for %q %q: %d vs %d", c.a, c.b, got, got2)
		}
	}
	if Distance("kitten", "sitting", 2) != -1 || Distance("abc", "abcdef", 2) != -1 {
		t.Error("distance above max must be -1")
	}
}

func randWord(rng *rand.Rand, alphabet string, lo, hi int) string {
	n := lo + rng.Intn(hi-lo+1)
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.Intn(len(alphabet))]
	}
	return string(b)
}

// The delete index must return exactly the words a full scan finds.
func TestSpellerMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for trial := 0; trial < 20; trial++ {
		freq := map[string]int{}
		for i := 0; i < 300; i++ {
			freq[randWord(rng, "abcde", 1, 8)] = 1 + rng.Intn(50)
		}
		sp := NewSpeller(freq)
		var words []string
		for w := range freq {
			words = append(words, w)
		}
		for q := 0; q < 100; q++ {
			word := randWord(rng, "abcde", 1, 9)
			me := rng.Intn(MaxEdits + 1)
			var want []Candidate
			for _, w := range words {
				if d := Distance(word, w, me); d >= 0 {
					want = append(want, Candidate{w, d, freq[w]})
				}
			}
			sort.Slice(want, func(i, j int) bool {
				a, b := want[i], want[j]
				if a.Distance != b.Distance {
					return a.Distance < b.Distance
				}
				if a.Freq != b.Freq {
					return a.Freq > b.Freq
				}
				return a.Word < b.Word
			})
			got := sp.Suggest(word, me)
			if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Fatalf("Suggest(%q, %d):\n got  %v\n want %v", word, me, got, want)
			}
		}
	}
}

func TestSpellerEndToEnd(t *testing.T) {
	freq := map[string]int{"python": 90, "pythons": 3, "parsing": 40, "parser": 50, "compiler": 30, "the": 1000}
	sp := NewSpeller(freq)
	if c := sp.Suggest("pyhton", 2); len(c) == 0 || c[0].Word != "python" || c[0].Distance != 1 {
		t.Errorf("pyhton: %v", c) // transposition = 1 edit
	}
	if c := sp.Suggest("parsr", 2); c[0].Word != "parser" { // parser (distance 1, freq 50) beats parsing (distance 2)
		t.Errorf("parsr: %v", c)
	}
	if c := sp.Suggest("python", 2); c[0].Word != "python" || c[0].Distance != 0 {
		t.Errorf("exact word: %v", c)
	}
	if c := sp.Suggest("zzzzzz", 2); len(c) != 0 {
		t.Errorf("nothing near: %v", c)
	}
	fixed, changed := sp.CorrectQuery("the pyhton compilr", 2)
	if !changed || fixed != "the python compiler" {
		t.Errorf("CorrectQuery: %q %v", fixed, changed)
	}
	if got, changed := sp.CorrectQuery("the python", 2); changed || got != "the python" {
		t.Errorf("no change expected: %q %v", got, changed)
	}
	// Unknown word with no neighbour is left alone.
	if got, _ := sp.CorrectQuery("python qqqqqqq", 2); got != "python qqqqqqq" {
		t.Errorf("%q", got)
	}
	long := strings.Repeat("a", 40)
	if sp.Suggest(long, 2) != nil {
		t.Error("very long words are not corrected")
	}
}

func TestCompleterMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	var entries []Entry
	for i := 0; i < 2000; i++ {
		entries = append(entries, Entry{Text: randWord(rng, "abcAB ", 1, 6), Weight: float64(rng.Intn(20))}) // many weight ties
	}
	c := NewCompleter(entries)
	best := map[string]Entry{}
	for _, e := range entries {
		k := strings.ToLower(strings.TrimSpace(e.Text))
		if k != "" && (best[k].Text == "" || e.Weight > best[k].Weight) {
			best[k] = e
		}
	}
	for q := 0; q < 300; q++ {
		prefix := randWord(rng, "abcAB", 0, 3)
		n := 1 + rng.Intn(12)
		var want []Entry
		for k, e := range best {
			if strings.HasPrefix(k, strings.ToLower(prefix)) {
				want = append(want, e)
			}
		}
		sort.Slice(want, func(i, j int) bool { return better(want[i], want[j]) })
		if len(want) > n {
			want = want[:n]
		}
		got := c.Complete(prefix, n)
		if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Fatalf("Complete(%q,%d):\n got  %v\n want %v", prefix, n, got, want)
		}
	}
	if len(c.Complete("a", 0)) != 0 {
		t.Error("n=0")
	}
}

func TestCompleterBasics(t *testing.T) {
	c := NewCompleter([]Entry{{"Python tutorial", 5}, {"python", 9}, {"pytorch", 7}, {"Rust", 1}, {" ", 100}, {"PYTHON", 3}})
	got := c.Complete("PY", 10)
	want := []string{"python", "pytorch", "Python tutorial"}
	var texts []string
	for _, e := range got {
		texts = append(texts, e.Text)
	}
	if !reflect.DeepEqual(texts, want) {
		t.Errorf("%v, want %v", texts, want)
	}
	if fmt.Sprint(c.Len()) != "4" {
		t.Errorf("len %d (blank dropped, duplicates merged)", c.Len())
	}
}
