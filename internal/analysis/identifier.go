package analysis

import (
	"strings"
	"unicode"
)

// splitParts breaks a raw token into its parts.
//
// Parts are the alphanumeric segments between joiners. If camel is set, each
// segment is also split at camelCase boundaries:
//
//	readFile    -> read, File
//	HTTPServer  -> HTTP, Server      (an upper-case run ends before Upper+lower)
//	BRCA1, IL6R -> unchanged         (digits never create a boundary)
//
// Apostrophes are removed first: "patient's" -> "patient", "don't" -> "dont".
// The returned parts keep their original case; the caller lowercases.
func splitParts(raw string, camel bool) []string {
	raw = strings.ReplaceAll(raw, "’", "'")
	raw = strings.TrimSuffix(raw, "'s")
	raw = strings.ReplaceAll(raw, "'", "")

	var parts []string
	var seg []rune
	flush := func() {
		if len(seg) == 0 {
			return
		}
		if camel {
			parts = append(parts, camelSplit(seg)...)
		} else {
			parts = append(parts, string(seg))
		}
		seg = seg[:0]
	}
	for _, r := range raw {
		if isAlnum(r) {
			seg = append(seg, r)
		} else {
			flush()
		}
	}
	flush()
	return parts
}

// camelSplit splits one alphanumeric segment at camelCase boundaries.
func camelSplit(seg []rune) []string {
	var out []string
	start := 0
	for i := 1; i < len(seg); i++ {
		prev, cur := seg[i-1], seg[i]
		boundary := unicode.IsLower(prev) && unicode.IsUpper(cur)
		if !boundary && unicode.IsUpper(prev) && unicode.IsUpper(cur) &&
			i+1 < len(seg) && unicode.IsLower(seg[i+1]) {
			boundary = true
		}
		if boundary {
			out = append(out, string(seg[start:i]))
			start = i
		}
	}
	return append(out, string(seg[start:]))
}

// normalizedFull returns the raw token with apostrophes removed, lowercased:
// the "full identifier" form, e.g. "os.path.join" or "t-cell".
func normalizedFull(raw string) string {
	raw = strings.ReplaceAll(raw, "’", "'")
	raw = strings.TrimSuffix(raw, "'s")
	raw = strings.ReplaceAll(raw, "'", "")
	return strings.ToLower(raw)
}
