package analysis

import "unicode"

// A raw token is a maximal run of letters and digits, optionally joined by
// joiner characters that sit between two alphanumerics:
//
//	.  _  -  /  ::   and an apostrophe (between letters)
//
// So "os.path.join", "net/http", "snake_case", "std::vector", "t-cell" and
// "patient's" are each one raw token. A joiner at the start or end of a run
// is not part of the token ("end." gives "end"). Everything else separates
// tokens. Splitting a raw token into parts happens in identifier.go.

func isAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func isApostrophe(r rune) bool { return r == '\'' || r == '’' }

// joinerLen reports how many runes of rs starting at i form a joiner that is
// followed by an alphanumeric (0 if none). Apostrophes only join letters.
func joinerLen(rs []rune, i int) int {
	if i >= len(rs) {
		return 0
	}
	switch r := rs[i]; {
	case r == '.' || r == '_' || r == '-' || r == '/':
		if i+1 < len(rs) && isAlnum(rs[i+1]) {
			return 1
		}
	case r == ':':
		if i+2 < len(rs) && rs[i+1] == ':' && isAlnum(rs[i+2]) {
			return 2
		}
	case isApostrophe(r):
		if i > 0 && unicode.IsLetter(rs[i-1]) && i+1 < len(rs) && unicode.IsLetter(rs[i+1]) {
			return 1
		}
	}
	return 0
}

// rawTokens returns the raw tokens of text in order.
func rawTokens(text string) []string {
	rs := []rune(text)
	var out []string
	for i := 0; i < len(rs); {
		if !isAlnum(rs[i]) {
			i++
			continue
		}
		start := i
		for i < len(rs) {
			if isAlnum(rs[i]) {
				i++
			} else if n := joinerLen(rs, i); n > 0 {
				i += n
			} else {
				break
			}
		}
		out = append(out, string(rs[start:i]))
	}
	return out
}
