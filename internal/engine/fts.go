package engine

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// containsCJK reports whether s contains Han, Hiragana, Katakana, or Hangul runes.
func containsCJK(s string) bool {
	for _, r := range s {
		if isCJKRune(r) {
			return true
		}
	}
	return false
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// buildUnicode61Query converts arbitrary user text into a safe FTS5 unicode61
// MATCH expression where each word token is quoted and joined with OR.
func buildUnicode61Query(q string) string {
	tokens := extractSearchTokens(q)
	if len(tokens) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		quoted = append(quoted, quoteFTSToken(tok))
	}
	return strings.Join(quoted, " OR ")
}

// buildTrigramQuery builds a safe FTS5 trigram MATCH expression using segments
// with at least 3 runes (SQLite trigram's minimum token length).
func buildTrigramQuery(q string) string {
	tokens := extractSearchTokens(q)
	quoted := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if utf8.RuneCountInString(tok) >= 3 {
			quoted = append(quoted, quoteFTSToken(tok))
		}
	}
	if len(quoted) == 0 {
		return ""
	}
	return strings.Join(quoted, " OR ")
}

// extractShortTerms returns terms shorter than 3 runes (especially 1-2 char CJK
// words) that FTS5 trigram cannot match directly, for safe parameterized LIKE fallback.
func extractShortTerms(q string) []string {
	tokens := extractSearchTokens(q)
	var out []string
	for _, tok := range tokens {
		n := utf8.RuneCountInString(tok)
		if n >= 1 && n < 3 && containsCJK(tok) {
			out = append(out, tok)
		}
	}
	return out
}

// extractSearchTokens splits a query into clean alphanumeric / CJK segments,
// stripping FTS5 operator syntax characters.
func extractSearchTokens(q string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := strings.TrimSpace(cur.String())
			if tok != "" {
				tokens = append(tokens, tok)
			}
			cur.Reset()
		}
	}
	var prevCJK bool
	for _, r := range q {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			curCJK := isCJKRune(r)
			if cur.Len() > 0 && curCJK != prevCJK {
				flush()
			}
			cur.WriteRune(unicode.ToLower(r))
			prevCJK = curCJK
		} else {
			flush()
		}
	}
	flush()

	// Deduplicate preserving order.
	seen := make(map[string]struct{}, len(tokens))
	dedup := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		dedup = append(dedup, t)
	}
	return dedup
}

func quoteFTSToken(tok string) string {
	return `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
}

// tokenSet returns normalized tokens (including CJK bigrams/unigrams) for Jaccard similarity.
func tokenSet(text string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, tok := range extractSearchTokens(text) {
		if containsCJK(tok) {
			runes := []rune(tok)
			if len(runes) == 1 {
				set[string(runes)] = struct{}{}
			} else {
				for i := 0; i < len(runes)-1; i++ {
					set[string(runes[i:i+2])] = struct{}{}
				}
			}
		} else {
			set[tok] = struct{}{}
		}
	}
	return set
}

func jaccardSimilarity(a, b string) float64 {
	sa := tokenSet(a)
	sb := tokenSet(b)
	if len(sa) == 0 || len(sb) == 0 {
		return 0
	}
	inter := 0
	for k := range sa {
		if _, ok := sb[k]; ok {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func scopeMatches(candidateScope, filterScope string) (matched bool, boost float64) {
	if filterScope == "" {
		return true, 1.0
	}
	if candidateScope == filterScope {
		return true, 1.5
	}
	if strings.HasPrefix(candidateScope, filterScope+":") || strings.HasPrefix(candidateScope, filterScope+"/") {
		return true, 1.15
	}
	if candidateScope == "global" {
		return true, 1.0
	}
	return false, 0
}

func scopePrefixMatch(scope, prefix string) bool {
	if prefix == "" {
		return true
	}
	return scope == prefix || strings.HasPrefix(scope, prefix+":") || strings.HasPrefix(scope, prefix+"/") || strings.HasPrefix(scope, prefix)
}
