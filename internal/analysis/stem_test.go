package analysis

import "testing"

// Golden tests for the pinned kljensen/snowball version (v0.10.0, English).
// Section 1 are reference outputs from the Snowball project's published
// English sample vocabulary; section 2 are outputs observed when the library
// was first evaluated here. If upgrading the dependency changes any line,
// this test fails on purpose: stems feed the index, so a silent change would
// shift every score. Do not edit expectations without understanding why.
func TestStemGolden(t *testing.T) {
	golden := map[string]string{
		// 1. Snowball reference vocabulary.
		"consign": "consign", "consigned": "consign", "consigning": "consign", "consignment": "consign",
		"consist": "consist", "consistency": "consist", "consistent": "consist", "consistently": "consist",
		"generate": "generat", "generates": "generat", "generation": "generat", "generous": "generous",
		"general": "general", "generally": "general", "generic": "generic",
		"knack": "knack", "knackeries": "knackeri", "knaves": "knave", "kneaded": "knead", "kneading": "knead",
		"skies": "sky", "dying": "die", "lying": "lie", "tying": "tie",
		"idly": "idl", "gently": "gentl", "ugly": "ugli", "early": "earli", "only": "onli",
		"news": "news", "atlas": "atlas", "cosmos": "cosmos", "andes": "andes",

		// 2. Observed behavior, including known limitations.
		"running": "run", "runs": "run", "ran": "ran", // irregular past is not conflated
		"generalization": "general", "tokenization": "token", "indexing": "index",
		"cells": "cell", "studies": "studi", "study": "studi",
		"universe": "univers", "university": "univers", // over-stemming
		"mouse": "mous", "mice": "mice", // irregular plural is not conflated
		"goroutines": "goroutin", "readfile": "readfil", // stems need not be words
		"t": "t", "os": "os", // length <= 2 is returned unchanged
	}
	for in, want := range golden {
		if got := stem(in); got != want {
			t.Errorf("stem(%q) = %q, want %q", in, got, want)
		}
	}
}

// Our stop list is applied before the stemmer. With stemStopWords=true the
// library's own list must have no effect: a word it would normally leave
// alone is stemmed like any other word.
func TestStemmerIgnoresItsOwnStopList(t *testing.T) {
	if IsStopWord("very") {
		t.Fatal("test assumes 'very' is not in our stop list")
	}
	if got := stem("very"); got != "veri" {
		t.Fatalf(`stem("very") = %q, want "veri" (library stop list must be bypassed)`, got)
	}
}
