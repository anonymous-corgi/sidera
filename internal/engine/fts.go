package engine

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// High-frequency Chinese functional particles / interrogatives used to segment
// natural-language CJK runs into meaningful content spans before n-gramming.
var cjkStopRunes = map[rune]bool{
	'的': true, '了': true, '吗': true, '呢': true, '啊': true, '吧': true,
	'之': true, '在': true, '是': true, '怎': true, '么': true, '什': true,
	'如': true, '何': true, '个': true, '哪': true, '里': true, '这': true,
	'那': true, '把': true, '被': true, '给': true, '让': true, '用': true,
	'和': true, '与': true, '或': true, '及': true, '为': true, '于': true,
	'到': true, '从': true, '对': true, '就': true, '也': true, '都': true,
	'还': true, '很': true, '着': true, '过': true, '有': true, '我': true,
	'你': true, '他': true, '它': true, '们': true, '现': true, '放': true,
}

var explicitVerTokenRe = regexp.MustCompile(`(?i)\b(v\d+|master|draft|old|archive)\b`)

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

// splitCJKSubruns breaks a contiguous CJK run on common particles (e.g.
// "咖啡豆的偏好" -> ["咖啡豆", "偏好"]; "个人文件怎么命名" -> ["人文件", "命名"]).
// Falls back to the original run if every rune is a stop rune.
func splitCJKSubruns(cjkToken string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range cjkToken {
		if cjkStopRunes[r] {
			flush()
			continue
		}
		cur = append(cur, r)
	}
	flush()
	if len(out) == 0 && cjkToken != "" {
		return []string{cjkToken}
	}
	return out
}

// buildUnicode61Query converts arbitrary user text into a safe FTS5 unicode61
// MATCH expression where each word token is quoted and joined with OR.
func buildUnicode61Query(q string) string {
	tokens := extractSearchTokens(q)
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{})
	quoted := make([]string, 0, len(tokens))
	add := func(t string) {
		if t == "" {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		quoted = append(quoted, quoteFTSToken(t))
	}
	for _, tok := range tokens {
		add(tok)
		if containsCJK(tok) {
			for _, sub := range splitCJKSubruns(tok) {
				add(sub)
			}
		}
	}
	return strings.Join(quoted, " OR ")
}

// buildTrigramQuery builds a safe FTS5 trigram MATCH expression.
// Non-CJK tokens with >=3 runes are emitted verbatim; CJK runs >3 runes are
// decomposed into overlapping 3-grams over particle-split subruns (Opus P1 #8)
// so queries like "咖啡豆的偏好" match "咖啡选豆偏好画像".
func buildTrigramQuery(q string) string {
	tokens := extractSearchTokens(q)
	seen := make(map[string]struct{})
	var quoted []string
	add := func(t string) {
		if utf8.RuneCountInString(t) < 3 {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		quoted = append(quoted, quoteFTSToken(t))
	}

	for _, tok := range tokens {
		if !containsCJK(tok) {
			add(tok)
			continue
		}
		for _, sub := range splitCJKSubruns(tok) {
			runes := []rune(sub)
			if len(runes) == 3 {
				add(sub)
			} else if len(runes) > 3 {
				limit := len(runes) - 2
				if limit > 12 {
					limit = 12
				}
				for i := 0; i < limit; i++ {
					add(string(runes[i : i+3]))
				}
			}
		}
	}
	if len(quoted) == 0 {
		return ""
	}
	return strings.Join(quoted, " OR ")
}

// extractShortTerms returns CJK 1–2 rune terms AND overlapping 2-grams from
// longer CJK subruns (Opus P1 #8) for safe parameterized LIKE matching.
func extractShortTerms(q string) []string {
	tokens := extractSearchTokens(q)
	seen := make(map[string]struct{})
	var out []string
	add := func(t string) {
		if t == "" {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, tok := range tokens {
		if !containsCJK(tok) {
			continue
		}
		for _, sub := range splitCJKSubruns(tok) {
			runes := []rune(sub)
			if len(runes) == 1 {
				// #121: Keep non-stop single-rune CJK content chars even in mixed
				// multi-token queries (e.g. "Go 锁") so they stay on the LIKE path.
				if !cjkStopRunes[runes[0]] {
					add(sub)
				}
			} else if len(runes) == 2 {
				add(sub)
			} else {
				limit := len(runes) - 1
				if limit > 12 {
					limit = 12
				}
				for i := 0; i < limit; i++ {
					add(string(runes[i : i+2]))
				}
			}
		}
	}
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

// effectiveQueryUnits decomposes a mixed Latin/CJK query into canonical match
// units (Latin tokens + CJK 2-grams / short CJK terms) for N1 query coverage.
func effectiveQueryUnits(q string) []string {
	tokens := extractSearchTokens(q)
	seen := make(map[string]struct{})
	var units []string
	add := func(u string) {
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		units = append(units, u)
	}
	for _, tok := range tokens {
		if !containsCJK(tok) {
			add(tok)
			continue
		}
		for _, sub := range splitCJKSubruns(tok) {
			runes := []rune(sub)
			if len(runes) <= 2 {
				add(sub)
				continue
			}
			// Emit overlapping 2-grams so partial Chinese phrasing gets graded coverage.
			for i := 0; i < len(runes)-1 && len(units) < 24; i++ {
				add(string(runes[i : i+2]))
			}
		}
	}
	if len(units) > 24 {
		units = units[:24]
	}
	return units
}

// computeQueryCoverage computes matched_units / len(units) against lowercased
// indexed text (Opus N1).
func computeQueryCoverage(units []string, indexedLower string) float64 {
	if len(units) == 0 {
		return 1.0
	}
	matched := 0
	for _, u := range units {
		if strings.Contains(indexedLower, u) {
			matched++
		}
	}
	return float64(matched) / float64(len(units))
}

// queryTokenGroup groups the match units belonging to a single top-level query
// token so a multi-character CJK phrase (producing N overlapping 2-grams) has
// normalized total weight comparable to a single Latin token or 2-char CJK word.
type queryTokenGroup struct {
	IsCJK bool
	Units []string
}

func decomposeQueryGroups(q string) []queryTokenGroup {
	tokens := extractSearchTokens(q)
	var groups []queryTokenGroup
	for _, tok := range tokens {
		if !containsCJK(tok) {
			groups = append(groups, queryTokenGroup{IsCJK: false, Units: []string{tok}})
			continue
		}
		for _, sub := range splitCJKSubruns(tok) {
			runes := []rune(sub)
			if len(runes) <= 2 {
				groups = append(groups, queryTokenGroup{IsCJK: true, Units: []string{sub}})
				continue
			}
			var grams []string
			seen := make(map[string]bool)
			for i := 0; i < len(runes)-1 && len(grams) < 12; i++ {
				g := string(runes[i : i+2])
				if !seen[g] {
					seen[g] = true
					grams = append(grams, g)
				}
			}
			if len(grams) > 0 {
				groups = append(groups, queryTokenGroup{IsCJK: true, Units: grams})
			}
		}
	}
	return groups
}

// matchQueryUnit checks whether unit u matches a document: Latin tokens use
// exact token-set membership (so "addy" never false-matches "caddy"); CJK units
// use substring matching on lowercased text.
func matchQueryUnit(u string, isCJK bool, docLower string, docLatinTokens map[string]struct{}) bool {
	if !isCJK {
		if _, ok := docLatinTokens[u]; ok {
			return true
		}
		return false
	}
	return strings.Contains(docLower, u)
}

func extractLatinTokenSet(text string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, tok := range extractSearchTokens(text) {
		if !containsCJK(tok) {
			set[tok] = struct{}{}
		}
	}
	return set
}

// computeGroupWeightedCoverage computes per-token-normalized IDF coverage:
// each queryTokenGroup contributes weight equal to the mean positive IDF of its
// valid units (never multiplying weight by the number of overlapping CJK bigrams).
func computeGroupWeightedCoverage(
	groups []queryTokenGroup,
	unitIDF map[string]float64,
	docLower string,
	docLatin map[string]struct{},
) float64 {
	if len(groups) == 0 {
		return 1.0
	}
	var matchedW, totalW float64
	for _, g := range groups {
		var valid []string
		var idfSum float64
		for _, u := range g.Units {
			if w := unitIDF[u]; w > 0 {
				valid = append(valid, u)
				idfSum += w
			}
		}
		if len(valid) == 0 {
			continue
		}
		// Normalize group total weight to the mean IDF of its valid units so a
		// 4-char CJK phrase (3 bigrams) weighs ~1 token, not 3x a Latin word.
		groupWeight := idfSum / float64(len(valid))
		totalW += groupWeight
		var matchedUnitIDF float64
		for _, u := range valid {
			if matchQueryUnit(u, g.IsCJK, docLower, docLatin) {
				matchedUnitIDF += unitIDF[u]
			}
		}
		if idfSum > 0 {
			matchedW += groupWeight * (matchedUnitIDF / idfSum)
		}
	}
	if totalW <= 0 {
		return 0.0
	}
	return matchedW / totalW
}

// containsBoundedFilename reports whether needle (a lowercase filename with
// extension, e.g. "plan-v1.md") appears in haystack bounded on both sides by
// non-filename characters (so "plan.md" never matches inside "backup-plan.md").
func containsBoundedFilename(haystack, needle string) bool {
	if needle == "" || len(needle) > len(haystack) {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isFilenameBoundaryChar(haystack[start-1])
		rightOK := end == len(haystack) || !isFilenameBoundaryChar(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// queryExplicitlyTargetsDoc reports whether query explicitly asks for this
// specific versioned/draft document (Opus N3, hardened by #117): returns true
// ONLY on an explicit relative path, exact bounded filename with extension, or
// an explicit non-master version/status marker (v1, v2, draft, old, archive).
func queryExplicitlyTargetsDoc(query, relPath, title string) bool {
	ql := strings.ToLower(strings.TrimSpace(query))
	if ql == "" {
		return false
	}
	normRel := strings.ToLower(cleanRelPath(relPath))
	if normRel != "" && strings.Contains(ql, normRel) {
		return true
	}
	base := strings.ToLower(filepath.Base(normRel))
	if strings.Contains(base, ".") && containsBoundedFilename(ql, base) {
		return true
	}
	info := computeVersionFamily(relPath)
	if info.ExplicitVersion != "" && info.ExplicitVersion != "master" {
		for _, m := range explicitVerTokenRe.FindAllStringSubmatch(ql, -1) {
			if len(m) >= 2 && strings.EqualFold(m[1], info.ExplicitVersion) {
				return true
			}
		}
	}
	return false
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
		return true, 1.25
	}
	if strings.HasPrefix(candidateScope, filterScope+":") || strings.HasPrefix(candidateScope, filterScope+"/") {
		return true, 1.10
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
	return scope == prefix || strings.HasPrefix(scope, prefix+":") || strings.HasPrefix(scope, prefix+"/")
}
