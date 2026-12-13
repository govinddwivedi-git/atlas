package analysis

// stopWords is Lucene's classic English stop list (33 words). It is short on
// purpose: long lists remove words that matter in technical text ("not",
// "but" carry meaning in claims; "no" is in the list and is the one to watch).
// The set is applied before stemming, to the lowercased surface form.
var stopWords = func() map[string]struct{} {
	words := []string{
		"a", "an", "and", "are", "as", "at", "be", "but", "by",
		"for", "if", "in", "into", "is", "it",
		"no", "not", "of", "on", "or", "such",
		"that", "the", "their", "then", "there", "these", "they", "this", "to",
		"was", "will", "with",
	}
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[w] = struct{}{}
	}
	return m
}()

// IsStopWord reports whether w (already lowercase) is removed by the analyzer.
func IsStopWord(w string) bool {
	_, ok := stopWords[w]
	return ok
}
