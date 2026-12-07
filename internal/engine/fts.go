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

var (
	explicitVerTokenRe = regexp.MustCompile(`(?i)\b(v\d+|master|draft|old|archive)\b`)
	pathQueryRe        = regexp.MustCompile(`(?i)(?:\./|/)?(?:[a-z0-9._-]+/)*[a-z0-9][a-z0-9._-]*\.(?:md|mdx|txt|rst|yaml|yml|toml|json)`)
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

// stripFilenameExtensions replaces filename tokens like "deploy.md" with their
// stem ("deploy") for FTS/coverage tokenization (#147b), so the bare extension
// ("md", "yaml") does not match every file of that type in the corpus.
func stripFilenameExtensions(q string) string {
	return filenameTokenRe.ReplaceAllStringFunc(q, func(tok string) string {
		ext := filepath.Ext(tok)
		stem := strings.TrimSuffix(tok, ext)
		if stem == "" {
			return tok
		}
		return stem
	})
}

func isRootIDChar(b byte) bool {
	return isFilenameBoundaryChar(b) || b == '.'
}

// extractFilenameQueries returns deduplicated lowercase filename or path tokens
// without root-ID context (wrapper around extractFilenameQueriesForRoots).
func extractFilenameQueries(q string) []string {
	return extractFilenameQueriesForRoots(q, nil)
}

// extractFilenameQueriesForRoots returns deduplicated lowercase filename or path
// tokens with extensions (e.g. "deploy.md", "roles/oncall/role.md", "/abs/docs/deploy.md",
// or registered "<root_id>:<rel_path>") present in q, skipping URLs (e.g.
// "https://.../docs/deploy.md") and partial tokens embedded inside larger
// identifiers (#147b, #156, #164, #167, #170, #182).
//
// Only a "<prefix>:" whose lowercased prefix matches a registered root_id in
// registeredRootIDs (allowing dots inside root IDs, e.g. "my.kb:notes/alpha.md")
// is kept as a root-scoped target key; any other label such as "path:docs/x.md",
// "file:docs/x.md", "see:docs/x.md", "Note:docs/x.md", "file:/abs/x.md", or a
// root directory basename drops "<prefix>:" and matches the path as usual (#182).
func extractFilenameQueriesForRoots(q string, registeredRootIDs map[string]bool) []string {
	locs := pathQueryRe.FindAllStringIndex(q, -1)
	if len(locs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(locs))
	out := make([]string, 0, len(locs))
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		// #167: Skip URLs (scheme://...) and tokens glued to preceding host/port/ident chars.
		if start >= 3 && q[start-3:start] == "://" {
			continue
		}
		if start > 0 && (isFilenameBoundaryChar(q[start-1]) || q[start-1] == '@') {
			continue
		}
		if end < len(q) && (isFilenameBoundaryChar(q[end]) || q[end] == '/') {
			continue
		}
		if end+1 < len(q) && q[end] == '.' && isFilenameBoundaryChar(q[end+1]) {
			continue
		}
		// #170 + #182: Check optional "<ident>:" prefix right before the path token.
		// Keep "<root_id>:<rel_path>" ONLY when <ident> is a registered root_id
		// (dots included) and the path is relative; skip URL host:port / user@host:
		// forms; drop non-root prose labels like path:, file:, see:, Note:.
		tokStart := start
		if start > 0 && q[start-1] == ':' {
			p := start - 1
			for p > 0 && isRootIDChar(q[p-1]) {
				p--
			}
			if p < start-1 {
				if p > 0 && (q[p-1] == '@' || q[p-1] == ':' || q[p-1] == '/') {
					continue
				}
				prefix := strings.ToLower(q[p : start-1])
				if !strings.HasPrefix(q[start:end], "/") && registeredRootIDs[prefix] {
					tokStart = p
				}
			}
		}
		lm := strings.ToLower(strings.TrimSpace(q[tokStart:end]))
		if lm != "" && !seen[lm] {
			seen[lm] = true
			out = append(out, lm)
		}
	}
	return out
}

// buildUnicode61Query converts arbitrary user text into a safe FTS5 unicode61
// MATCH expression where each word token is quoted and joined with OR.
func buildUnicode61Query(q string) string {
	tokens := extractSearchTokens(stripFilenameExtensions(q))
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
			if utf8.RuneCountInString(tok) >= 3 {
				for _, sub := range splitCJKSubruns(tok) {
					if utf8.RuneCountInString(sub) >= 2 {
						add(sub)
					}
				}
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
	tokens := extractSearchTokens(stripFilenameExtensions(q))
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
// #121 + #147: Keep standalone 1-rune non-stop CJK tokens (e.g. "Go 锁") on the
// LIKE path, but NEVER cut a 2-rune CJK word like "用法" down to a lone noisy
// rune ("法") — keep the intact 2-rune word instead.
func extractShortTerms(q string) []string {
	tokens := extractSearchTokens(stripFilenameExtensions(q))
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
		tokRunes := []rune(tok)
		if len(tokRunes) == 1 {
			if !cjkStopRunes[tokRunes[0]] {
				add(tok)
			}
			continue
		}
		if len(tokRunes) == 2 {
			add(tok)
			continue
		}
		subs := splitCJKSubruns(tok)
		hasMulti := false
		for _, sub := range subs {
			if utf8.RuneCountInString(sub) >= 2 {
				hasMulti = true
				break
			}
		}
		for _, sub := range subs {
			runes := []rune(sub)
			if len(runes) < 2 {
				// #157: When stop-rune splitting leaves only 1-rune non-stop subrun(s)
				// and no >=2-rune subrun (e.g. "锁怎么用" -> ["锁"]), keep the rune as a LIKE term.
				if !hasMulti && len(runes) == 1 && !cjkStopRunes[runes[0]] {
					add(sub)
				}
				continue
			}
			if len(runes) == 2 {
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
	tokens := extractSearchTokens(stripFilenameExtensions(q))
	var groups []queryTokenGroup
	for _, tok := range tokens {
		if !containsCJK(tok) {
			if strings.Contains(tok, "_") {
				units := []string{tok}
				seen := map[string]bool{tok: true}
				for _, part := range strings.Split(tok, "_") {
					if part != "" && !seen[part] {
						seen[part] = true
						units = append(units, part)
					}
				}
				groups = append(groups, queryTokenGroup{IsCJK: false, Units: units})
			} else {
				groups = append(groups, queryTokenGroup{IsCJK: false, Units: []string{tok}})
			}
			continue
		}
		tokRunes := []rune(tok)
		if len(tokRunes) <= 2 {
			groups = append(groups, queryTokenGroup{IsCJK: true, Units: []string{tok}})
			continue
		}
		subs := splitCJKSubruns(tok)
		hasMulti := false
		for _, sub := range subs {
			if utf8.RuneCountInString(sub) >= 2 {
				hasMulti = true
				break
			}
		}
		for _, sub := range subs {
			runes := []rune(sub)
			if len(runes) == 1 && hasMulti {
				continue
			}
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

// extractLatinTokenSet extracts Latin/digit tokens from text matching unicode61
// tokenization (#145): splits snake_case identifiers on '_' AND keeps the joined
// form so both "busy timeout" and "busy_timeout" get full coverage.
func extractLatinTokenSet(text string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, tok := range extractSearchTokens(text) {
		if !containsCJK(tok) {
			set[tok] = struct{}{}
			if strings.Contains(tok, "_") {
				for _, part := range strings.Split(tok, "_") {
					if part != "" {
						set[part] = struct{}{}
					}
				}
			}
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

// matchQueryPathToken tests whether a single lowercase path/filename token extracted
// from a query explicitly names this target, returning the matched relative/absolute
// length (>0 on match) so callers can keep only the longest match (#156, #164, #167, #170):
//   - Target key ("<root_id>:<rel_path>"): matches ONLY when root_id and rel_path both match.
//   - Absolute path (starts with "/"): matches ONLY when tok == target abs_path.
//   - Relative path with "/": matches ONLY exact rel_path (with optional "./"),
//     "<rootDirBase>/<rel_path>", or "<root_id>/<rel_path>".
//   - Bare basename (no "/" after stripping "./"): matches ONLY when uniqueBase is true.
func matchQueryPathToken(tok, rootID, rootAbs, relPath, absPath string, uniqueBase bool) int {
	tok = strings.ToLower(strings.TrimSpace(tok))
	if tok == "" {
		return 0
	}
	if idx := strings.IndexByte(tok, ':'); idx > 0 {
		tokRoot := tok[:idx]
		tokRel := strings.TrimPrefix(tok[idx+1:], "./")
		normRel := strings.ToLower(cleanRelPath(relPath))
		rid := strings.ToLower(strings.TrimSpace(rootID))
		if rid != "" && normRel != "" && tokRoot == rid && tokRel == normRel {
			return len(rid) + 1 + len(normRel)
		}
		return 0
	}
	if strings.HasPrefix(tok, "/") {
		normAbs := strings.ToLower(filepath.ToSlash(filepath.Clean(absPath)))
		if normAbs != "" && tok == normAbs {
			return len(normAbs)
		}
		return 0
	}
	cleanTok := strings.TrimPrefix(tok, "./")
	normRel := strings.ToLower(cleanRelPath(relPath))
	if normRel == "" {
		return 0
	}
	if strings.Contains(cleanTok, "/") {
		if cleanTok == normRel {
			return len(normRel)
		}
		if rootDirBase := strings.ToLower(filepath.Base(filepath.Clean(rootAbs))); rootDirBase != "" && rootDirBase != "." && rootDirBase != "/" {
			if cleanTok == rootDirBase+"/"+normRel {
				return len(normRel)
			}
		}
		if rid := strings.ToLower(strings.TrimSpace(rootID)); rid != "" && cleanTok == rid+"/"+normRel {
			return len(normRel)
		}
		return 0
	}
	base := strings.ToLower(filepath.Base(normRel))
	if uniqueBase && strings.Contains(base, ".") && cleanTok == base {
		return len(base)
	}
	return 0
}

// queryExplicitlyTargetsVersion reports whether query explicitly mentions this
// document's non-master version/status marker (v1, v2, draft, old, archive).
func queryExplicitlyTargetsVersion(query, relPath string) bool {
	ql := strings.ToLower(strings.TrimSpace(query))
	if ql == "" {
		return false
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
