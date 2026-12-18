package index

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SQLite FTS5 bm25 column weights matching schemaSQL column order:
// targets_fts: (title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
const targetsBM25Weights = "10.0, 8.0, 4.5, 4.0, 3.0, 1.5, 0.5, 3.0, 1.0"

func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func scopeSQLFilter(col, scope string) (string, []any) {
	if scope == "" {
		return "", nil
	}
	esc := escapeSQLLike(scope)
	return fmt.Sprintf("(%s = ? OR %s = 'global' OR %s LIKE ? ESCAPE '\\' OR %s LIKE ? ESCAPE '\\')", col, col, col, col),
		[]any{scope, esc + ":%", esc + "/%"}
}

func normalizeIndexScores(raw map[string]float64) map[string]float64 {
	if len(raw) == 0 {
		return nil
	}
	maxV := 0.0
	for _, v := range raw {
		if v > maxV {
			maxV = v
		}
	}
	out := make(map[string]float64, len(raw))
	for k, v := range raw {
		if maxV <= 1e-9 || len(raw) == 1 {
			out[k] = 1.0
		} else {
			out[k] = clampFloat(v/maxV, 0.05, 1.0)
		}
	}
	return out
}

func targetHasAnyTag(targetTags, wantLower []string) bool {
	if len(wantLower) == 0 {
		return true
	}
	want := make(map[string]bool, len(wantLower))
	for _, w := range wantLower {
		want[w] = true
	}
	for _, tg := range targetTags {
		if want[strings.ToLower(strings.TrimSpace(tg))] {
			return true
		}
	}
	return false
}

// Recall searches indexed targets using dual FTS5 (unicode61 + trigram), short-term
// LIKE, exact filename/root:path lookup, and deterministic relevance + prior ranking.
func (idx *Index) Recall(ctx context.Context, req RecallRequest) (RecallResponse, error) {
	return idx.recall(ctx, req, false)
}

// RecallNonBlocking searches the committed snapshot without blocking on an active scan lock.
func (idx *Index) RecallNonBlocking(ctx context.Context, req RecallRequest) (RecallResponse, error) {
	return idx.recall(ctx, req, true)
}

func (idx *Index) recall(ctx context.Context, req RecallRequest, nonBlocking bool) (RecallResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultRecallLimit
	}
	var resp RecallResponse
	if strings.TrimSpace(req.Query) != "" && len(extractSearchTokens(req.Query)) == 0 {
		resp.Meta = map[string]any{
			"query_ignored": "query contained no searchable alphanumeric or CJK tokens",
		}
		return resp, nil
	}
	indexing, err := idx.ensureRootsIndexed(ctx, nonBlocking)
	if err != nil {
		return resp, err
	}
	targets, err := idx.recallTargets(ctx, req, limit)
	if err != nil {
		return resp, err
	}
	resp.Targets = targets
	resp.Total = len(targets)
	if indexing {
		resp.Meta = indexingInProgressMeta()
	}
	return resp, nil
}

func (idx *Index) recallTargets(ctx context.Context, req RecallRequest, limit int) ([]Target, error) {
	hasQuery := strings.TrimSpace(req.Query) != ""

	var filterClauses []string
	var filterArgs []any

	if scClause, scArgs := scopeSQLFilter("t.scope", req.Scope); scClause != "" {
		filterClauses = append(filterClauses, scClause)
		filterArgs = append(filterArgs, scArgs...)
	}
	if !req.IncludeArchived {
		filterClauses = append(filterClauses, "t.canonical_status != 'archived'")
	}
	rootFilter := strings.TrimSpace(req.Root)
	if rootFilter != "" {
		filterClauses = append(filterClauses, "t.root_id = ?")
		filterArgs = append(filterArgs, rootFilter)
	}
	roleFilter := strings.ToLower(strings.TrimSpace(req.Role))
	if roleFilter != "" {
		filterClauses = append(filterClauses, "LOWER(t.role) = ?")
		filterArgs = append(filterArgs, roleFilter)
	}
	var cleanTags []string
	for _, tg := range req.Tags {
		if s := strings.ToLower(strings.TrimSpace(tg)); s != "" {
			cleanTags = append(cleanTags, s)
		}
	}
	if len(cleanTags) > 0 {
		ph := strings.TrimRight(strings.Repeat("?,", len(cleanTags)), ",")
		filterClauses = append(filterClauses, "EXISTS (SELECT 1 FROM json_each(t.tags_json) WHERE lower(value) IN ("+ph+"))")
		for _, tg := range cleanTags {
			filterArgs = append(filterArgs, tg)
		}
	}

	extraFilter := ""
	if len(filterClauses) > 0 {
		extraFilter = " AND " + strings.Join(filterClauses, " AND ")
	}

	var unicodeRaw, trigramRaw map[string]float64
	var likeMatchedTerms map[string][]string
	var shortTerms []string
	var baseRelScores map[string]float64
	var matchedExactTargets map[string]bool

	if hasQuery {
		unicodeRaw = make(map[string]float64)
		trigramRaw = make(map[string]float64)
		likeMatchedTerms = make(map[string][]string)
		matchedExactTargets = make(map[string]bool)

		if ftsQ := buildUnicode61Query(req.Query); ftsQ != "" {
			qArgs := append([]any{ftsQ}, filterArgs...)
			rows, err := idx.ro.QueryContext(ctx, `
				SELECT t.target_id, -bm25(targets_fts, `+targetsBM25Weights+`) AS score
				FROM targets_fts
				JOIN knowledge_targets t ON t.rowid = targets_fts.rowid
				JOIN knowledge_roots r ON r.root_id = t.root_id
				WHERE targets_fts MATCH ? AND t.status = 'active' AND r.status = 'active'`+extraFilter+`
				ORDER BY bm25(targets_fts, `+targetsBM25Weights+`) ASC
				LIMIT 200`, qArgs...)
			if err != nil {
				return nil, fmt.Errorf("targets_fts query: %w", err)
			}
			for rows.Next() {
				var id string
				var s float64
				if err := rows.Scan(&id, &s); err == nil {
					if prev, ok := unicodeRaw[id]; !ok || s > prev {
						unicodeRaw[id] = s
					}
				}
			}
			rerr := rows.Err()
			rows.Close()
			if rerr != nil {
				return nil, rerr
			}
		}

		if triQ := buildTrigramQuery(req.Query); triQ != "" {
			qArgs := append([]any{triQ}, filterArgs...)
			rows, err := idx.ro.QueryContext(ctx, `
				SELECT t.target_id, -bm25(targets_fts_trigram, `+targetsBM25Weights+`) AS score
				FROM targets_fts_trigram
				JOIN knowledge_targets t ON t.rowid = targets_fts_trigram.rowid
				JOIN knowledge_roots r ON r.root_id = t.root_id
				WHERE targets_fts_trigram MATCH ? AND t.status = 'active' AND r.status = 'active'`+extraFilter+`
				ORDER BY bm25(targets_fts_trigram, `+targetsBM25Weights+`) ASC
				LIMIT 200`, qArgs...)
			if err != nil {
				return nil, fmt.Errorf("targets_fts_trigram query: %w", err)
			}
			for rows.Next() {
				var id string
				var s float64
				if err := rows.Scan(&id, &s); err == nil {
					if prev, ok := trigramRaw[id]; !ok || s > prev {
						trigramRaw[id] = s
					}
				}
			}
			rerr := rows.Err()
			rows.Close()
			if rerr != nil {
				return nil, rerr
			}
		}

		shortTerms = extractShortTerms(req.Query)
		for _, term := range shortTerms {
			like := "%" + escapeSQLLike(term) + "%"
			qArgs := append([]any{like, like, like, like, like, like, like}, filterArgs...)
			rows, err := idx.ro.QueryContext(ctx, `
				SELECT t.target_id FROM knowledge_targets t
				JOIN knowledge_roots r ON r.root_id = t.root_id
				WHERE t.status = 'active' AND r.status = 'active' AND (
					t.title LIKE ? ESCAPE '\' OR t.aliases_json LIKE ? ESCAPE '\' OR t.tags_json LIKE ? ESCAPE '\'
					OR t.headings_text LIKE ? ESCAPE '\' OR t.enriched_summary LIKE ? ESCAPE '\'
					OR t.summary LIKE ? ESCAPE '\' OR t.body_excerpt LIKE ? ESCAPE '\'
				)`+extraFilter+`
				LIMIT 200`, qArgs...)
			if err != nil {
				return nil, fmt.Errorf("targets short-term query: %w", err)
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err == nil {
					likeMatchedTerms[id] = append(likeMatchedTerms[id], term)
				}
			}
			rerr := rows.Err()
			rows.Close()
			if rerr != nil {
				return nil, rerr
			}
		}

		allCandIDs := make(map[string]struct{})
		for id := range unicodeRaw {
			allCandIDs[id] = struct{}{}
		}
		for id := range trigramRaw {
			allCandIDs[id] = struct{}{}
		}
		for id := range likeMatchedTerms {
			allCandIDs[id] = struct{}{}
		}

		registeredRootIDs := make(map[string]bool)
		rRows, rerr := idx.ro.QueryContext(ctx, `SELECT LOWER(root_id) FROM knowledge_roots WHERE status = 'active'`)
		if rerr != nil {
			return nil, rerr
		}
		for rRows.Next() {
			var rid string
			if rRows.Scan(&rid) == nil && rid != "" {
				registeredRootIDs[rid] = true
			}
		}
		rRows.Close()
		if err := rRows.Err(); err != nil {
			return nil, err
		}

		type pathCand struct {
			id       string
			matchLen int
		}
		matchUnprefixed := func(tok, restrictRoot string) ([]pathCand, int, error) {
			cleanTok := strings.TrimPrefix(tok, "./")
			var out []pathCand
			maxL := 0
			rootClause := ""
			var rootArgs []any
			if restrictRoot != "" {
				rootClause = " AND LOWER(t.root_id) = ?"
				rootArgs = []any{restrictRoot}
			}
			if strings.Contains(cleanTok, "/") {
				i := strings.IndexByte(cleanTok, '/')
				firstSeg, rest := cleanTok[:i], cleanTok[i+1:]
				qArgs := append([]any{cleanTok, rest, firstSeg, "%/" + escapeSQLLike(firstSeg)}, rootArgs...)
				qArgs = append(qArgs, filterArgs...)
				rows, err := idx.ro.QueryContext(ctx, `
					SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
					FROM knowledge_targets t
					JOIN knowledge_roots r ON r.root_id = t.root_id
					WHERE t.status = 'active' AND r.status = 'active' AND (
						LOWER(t.rel_path) = ?
						OR (LOWER(t.rel_path) = ? AND (LOWER(t.root_id) = ? OR LOWER(r.abs_path) LIKE ? ESCAPE '\'))
					)`+rootClause+extraFilter+`
					LIMIT 50`, qArgs...)
				if err != nil {
					return nil, 0, err
				}
				for rows.Next() {
					var id, rid, rAbs, rRel string
					if rows.Scan(&id, &rid, &rAbs, &rRel) == nil {
						if ml := matchQueryPathToken(cleanTok, rid, rAbs, rRel, filepath.Join(rAbs, rRel), false); ml > 0 {
							out = append(out, pathCand{id: id, matchLen: ml})
							if ml > maxL {
								maxL = ml
							}
						}
					}
				}
				rerr := rows.Err()
				rows.Close()
				return out, maxL, rerr
			}

			likeSuffix := "%/" + escapeSQLLike(cleanTok)
			countSQL := `SELECT COUNT(*) FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id = t.root_id WHERE t.status = 'active' AND r.status = 'active' AND (LOWER(t.rel_path) = ? OR LOWER(t.rel_path) LIKE ? ESCAPE '\')`
			countArgs := []any{cleanTok, likeSuffix}
			if restrictRoot != "" {
				countSQL += ` AND LOWER(t.root_id) = ?`
				countArgs = append(countArgs, restrictRoot)
			}
			var cnt int
			if err := idx.ro.QueryRowContext(ctx, countSQL, countArgs...).Scan(&cnt); err != nil {
				return nil, 0, err
			}
			if cnt == 1 {
				qArgs := append([]any{cleanTok, likeSuffix}, rootArgs...)
				qArgs = append(qArgs, filterArgs...)
				rows, err := idx.ro.QueryContext(ctx, `
					SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
					FROM knowledge_targets t
					JOIN knowledge_roots r ON r.root_id = t.root_id
					WHERE t.status = 'active' AND r.status = 'active' AND (LOWER(t.rel_path) = ? OR LOWER(t.rel_path) LIKE ? ESCAPE '\')`+rootClause+extraFilter+`
					LIMIT 5`, qArgs...)
				if err != nil {
					return nil, 0, err
				}
				for rows.Next() {
					var id, rid, rAbs, rRel string
					if rows.Scan(&id, &rid, &rAbs, &rRel) == nil {
						if ml := matchQueryPathToken(cleanTok, rid, rAbs, rRel, filepath.Join(rAbs, rRel), true); ml > 0 {
							out = append(out, pathCand{id: id, matchLen: ml})
							if ml > maxL {
								maxL = ml
							}
						}
					}
				}
				rerr := rows.Err()
				rows.Close()
				return out, maxL, rerr
			}
			return out, maxL, nil
		}

		for _, fn := range extractFilenameQueriesForRoots(req.Query, registeredRootIDs) {
			var matched []pathCand
			maxLen := 0
			var merr error

			if i := strings.IndexByte(fn, ':'); i > 0 {
				tokRoot := fn[:i]
				tokRel := strings.TrimPrefix(fn[i+1:], "./")
				matched, maxLen, merr = matchUnprefixed(tokRel, tokRoot)
				if merr != nil {
					return nil, merr
				}
				if len(matched) == 0 {
					matched, maxLen, merr = matchUnprefixed(tokRel, "")
					if merr != nil {
						return nil, merr
					}
				}
			} else if strings.HasPrefix(fn, "/") {
				qArgs := append([]any{fn}, filterArgs...)
				rows, err := idx.ro.QueryContext(ctx, `
					SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
					FROM knowledge_targets t
					JOIN knowledge_roots r ON r.root_id = t.root_id
					WHERE t.status = 'active' AND r.status = 'active' AND LOWER(r.abs_path || '/' || t.rel_path) = ?`+extraFilter+`
					LIMIT 10`, qArgs...)
				if err != nil {
					return nil, err
				}
				for rows.Next() {
					var id, rid, rAbs, rRel string
					if rows.Scan(&id, &rid, &rAbs, &rRel) == nil {
						if ml := matchQueryPathToken(fn, rid, rAbs, rRel, filepath.Join(rAbs, rRel), false); ml > 0 {
							matched = append(matched, pathCand{id: id, matchLen: ml})
							if ml > maxLen {
								maxLen = ml
							}
						}
					}
				}
				rerr := rows.Err()
				rows.Close()
				if rerr != nil {
					return nil, rerr
				}
			} else {
				matched, maxLen, merr = matchUnprefixed(fn, "")
				if merr != nil {
					return nil, merr
				}
			}

			for _, mc := range matched {
				if mc.matchLen == maxLen {
					allCandIDs[mc.id] = struct{}{}
					matchedExactTargets[mc.id] = true
				}
			}
		}
		if len(allCandIDs) == 0 {
			return nil, nil
		}
		baseRelScores = make(map[string]float64, len(allCandIDs))
		for id := range allCandIDs {
			baseRelScores[id] = 0
		}
	}

	var totalActiveTargets int
	_ = idx.ro.QueryRowContext(ctx, `
		SELECT count(*) FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active'`).Scan(&totalActiveTargets)

	sqlQuery := `
		SELECT ` + targetSelectCols + `, t.enriched_summary, t.headings_text, t.body_excerpt
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active'` + extraFilter
	args := append([]any{}, filterArgs...)
	if hasQuery {
		ph := strings.TrimRight(strings.Repeat("?,", len(baseRelScores)), ",")
		sqlQuery += ` AND t.target_id IN (` + ph + `)`
		for id := range baseRelScores {
			args = append(args, id)
		}
	}

	// Load active root paths BEFORE opening target rows so we never nest RO-pool queries.
	rootAbsByID := idx.activeRootAbsMap(ctx)
	rows, err := idx.ro.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}

	queryGroups := decomposeQueryGroups(req.Query)
	type scoredTarget struct {
		target       Target
		indexedLower string
		titleLower   string
		indexedLatin map[string]struct{}
		titleLatin   map[string]struct{}
		baseRel      float64
		coverage     float64
		relevance    float64
		scopeBoost   float64
		explicit     bool
		exactFile    bool
	}
	var cands []scoredTarget

	for rows.Next() {
		var t Target
		var rootAbs, tagsJSON, aliasesJSON, enrichedSummary, headingsText, bodyExcerpt string
		if err := rows.Scan(
			&t.TargetID, &t.targetKey, &t.RootID, &t.relPath, &rootAbs,
			&t.FamilyKey, &t.parentSkillKey, &t.Role, &t.Scope, &t.Title, &t.Summary,
			&tagsJSON, &aliasesJSON, &t.KnowledgeKind, &t.Volatility, &t.CanonicalStatus, &t.supersededByKey,
			&t.AuthorityWeight, &t.VerifiedAt, &t.ContentHash, &t.ContentChangedAt,
			&t.InlinkCount, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
			&enrichedSummary, &headingsText, &bodyExcerpt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		ok, boost := scopeMatches(t.Scope, req.Scope)
		if !ok {
			continue
		}
		t.Path = filepath.Join(rootAbs, filepath.FromSlash(t.relPath))
		t.ParentSkillPath = keyToAbsPath(t.parentSkillKey, t.RootID, rootAbs, rootAbsByID)
		t.Tags = unmarshalStringSlice(tagsJSON)
		t.Aliases = unmarshalStringSlice(aliasesJSON)

		indexedLower := ""
		titleLower := ""
		var indexedLatin, titleLatin map[string]struct{}
		explicit := false
		exactFile := false
		if hasQuery {
			indexedLower = strings.ToLower(strings.Join([]string{
				t.Title, aliasesJSON, tagsJSON, headingsText, enrichedSummary, t.Summary, bodyExcerpt, t.relPath,
			}, " "))
			titleLower = strings.ToLower(strings.Join([]string{t.Title, aliasesJSON, tagsJSON, t.relPath}, " "))
			indexedLatin = extractLatinTokenSet(indexedLower)
			titleLatin = extractLatinTokenSet(titleLower)
			exactFile = matchedExactTargets[t.TargetID]
			explicit = exactFile || queryExplicitlyTargetsVersion(req.Query, t.relPath)
		}
		cands = append(cands, scoredTarget{
			target:       t,
			indexedLower: indexedLower,
			titleLower:   titleLower,
			indexedLatin: indexedLatin,
			titleLatin:   titleLatin,
			scopeBoost:   boost,
			explicit:     explicit,
			exactFile:    exactFile,
		})
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return nil, rerr
	}
	if len(cands) == 0 {
		return nil, nil
	}

	unitIDF := make(map[string]float64)
	if hasQuery {
		corpusN := float64(max(totalActiveTargets, len(cands)))
		df := make(map[string]int)
		isCJKUnit := make(map[string]bool)
		isMultiGram := make(map[string]bool)

		for _, g := range queryGroups {
			for _, u := range g.Units {
				isCJKUnit[u] = g.IsCJK
				if g.IsCJK && len(g.Units) > 1 {
					isMultiGram[u] = true
				}
			}
		}
		for _, st := range shortTerms {
			if _, ok := isCJKUnit[st]; !ok {
				isCJKUnit[st] = true
			}
		}

		for _, c := range cands {
			for u, cjk := range isCJKUnit {
				if matchQueryUnit(u, cjk, c.indexedLower, c.indexedLatin) {
					df[u]++
				}
			}
		}
		for u := range isCJKUnit {
			if df[u] == 0 && isMultiGram[u] {
				unitIDF[u] = 0
				continue
			}
			unitIDF[u] = math.Log(1.0 + corpusN/(1.0+float64(df[u])))
		}

		uNorm := normalizeIndexScores(unicodeRaw)
		tNorm := normalizeIndexScores(trigramRaw)
		var totalShortIDF float64
		for _, st := range shortTerms {
			totalShortIDF += unitIDF[st]
		}
		for i := range cands {
			id := cands[i].target.TargetID
			cov := computeGroupWeightedCoverage(queryGroups, unitIDF, cands[i].indexedLower, cands[i].indexedLatin)
			titleCov := computeGroupWeightedCoverage(queryGroups, unitIDF, cands[i].titleLower, cands[i].titleLatin)

			uScore := uNorm[id]
			tScore := tNorm[id]
			if uScore == 0 && tScore > 0 && cov < 0.5 {
				tScore *= 0.70
			}
			br := math.Max(uScore, tScore)
			if totalShortIDF > 0 {
				if matched := likeMatchedTerms[id]; len(matched) > 0 {
					var mIDF float64
					for _, st := range matched {
						mIDF += unitIDF[st]
					}
					frac := math.Min(1.0, mIDF/totalShortIDF)
					ls := 0.20 + 0.70*frac
					if ls > br {
						br = ls
					}
				}
			}
			cands[i].baseRel = br
			cands[i].coverage = cov
			cands[i].relevance = br * (0.20 + 0.55*cov + 0.25*titleCov)
			if cands[i].exactFile {
				if cands[i].baseRel < 0.95 {
					cands[i].baseRel = 0.95
				}
				if cands[i].coverage < 1.0 {
					cands[i].coverage = 1.0
				}
				if cands[i].relevance < 1.0 {
					cands[i].relevance = 1.0
				}
				cands[i].relevance *= 2.5
			}
		}
	} else {
		for i := range cands {
			cands[i].baseRel = 1.0
			cands[i].coverage = 1.0
			cands[i].relevance = 1.0
		}
	}

	now := idx.now()
	computeTargetDemotion := func(t Target, explicit bool) float64 {
		d := 1.0
		if !explicit {
			switch t.CanonicalStatus {
			case "superseded":
				d *= 0.25
			case "superseded_heuristic":
				d *= 0.50
			}
		}
		return d
	}

	scoredMap := make(map[string]Target, len(cands))
	explicitMap := make(map[string]bool, len(cands))

	for _, c := range cands {
		t := c.target
		rolePrior := targetRolePrior(t.Role, t.KnowledgeKind)
		canonPrior := 1.0
		switch t.CanonicalStatus {
		case "canonical":
			canonPrior = 1.25
		case "draft":
			if !c.explicit {
				canonPrior = 0.70
			}
		}

		authW := clampAuthorityWeight(t.AuthorityWeight)
		inlinkBoost := 1.0
		if t.Role != "rule" {
			inlinkBoost = 1.0 + 0.15*math.Min(1.0, math.Log1p(float64(t.InlinkCount))/math.Log1p(5.0))
		}

		freshness := 1.0
		if t.Volatility == "stateful" && t.Role != "rule" {
			anchor := t.ContentChangedAt
			if t.VerifiedAt > anchor {
				anchor = t.VerifiedAt
			}
			if ts, err := time.Parse(time.RFC3339, anchor); err == nil {
				days := now.Sub(ts).Hours() / 24.0
				if days > 0 {
					freshness = 0.75 + 0.25*math.Exp(-0.005*days)
				}
			}
		}

		priorLog := math.Log(rolePrior) + math.Log(canonPrior) + math.Log(authW) +
			math.Log(inlinkBoost) + math.Log(freshness)
		priorClamped := clampFloat(math.Exp(priorLog), 0.55, 1.85)
		priorGated := false
		if hasQuery && priorClamped > 1.0 && c.coverage < 0.5 {
			priorClamped = 1.0
			priorGated = true
		}

		demotion := computeTargetDemotion(t, c.explicit)
		finalScore := c.relevance * c.scopeBoost * priorClamped * demotion
		t.Score = finalScore
		if req.Explain {
			t.ScoreBreakdown = &ScoreBreakdown{
				BaseRel:         c.baseRel,
				Coverage:        c.coverage,
				Relevance:       c.relevance,
				ScopeBoost:      c.scopeBoost,
				RolePrior:       rolePrior,
				CanonicalPrior:  canonPrior,
				AuthorityWeight: authW,
				InlinkBoost:     inlinkBoost,
				FreshnessMult:   freshness,
				PriorClamped:    priorClamped,
				PriorGated:      priorGated,
				DemotionMult:    demotion,
				ExplicitVersion: c.explicit,
				FinalScore:      finalScore,
			}
		}
		scoredMap[t.targetKey] = t
		explicitMap[t.targetKey] = c.explicit
	}

	scoredKeys := make([]string, 0, len(scoredMap))
	for tk := range scoredMap {
		scoredKeys = append(scoredKeys, tk)
	}
	sort.Strings(scoredKeys)

	collapsed := make(map[string]bool)
	for _, tk := range scoredKeys {
		t := scoredMap[tk]
		if t.parentSkillKey == "" || explicitMap[tk] {
			continue
		}
		parent, hasParent := scoredMap[t.parentSkillKey]
		if !hasParent {
			loaded, err := idx.getTargetByKeyWithRoots(ctx, t.parentSkillKey, rootAbsByID)
			if err != nil {
				continue
			}
			if loaded.Status != "active" || (!req.IncludeArchived && loaded.CanonicalStatus == "archived") {
				collapsed[tk] = true
				continue
			}
			if ok, _ := scopeMatches(loaded.Scope, req.Scope); !ok {
				continue
			}
			if rootFilter != "" && loaded.RootID != rootFilter {
				continue
			}
			if roleFilter != "" && !strings.EqualFold(loaded.Role, roleFilter) {
				continue
			}
			if len(cleanTags) > 0 && !targetHasAnyTag(loaded.Tags, cleanTags) {
				continue
			}
			parentDem := computeTargetDemotion(loaded, false)
			lifted := t.Score * 0.95 * parentDem
			parent = loaded
			parent.Score = lifted
			if req.Explain {
				var cp ScoreBreakdown
				if t.ScoreBreakdown != nil {
					cp = *t.ScoreBreakdown
				}
				cp.DemotionMult = parentDem
				cp.SubassetLift = lifted
				cp.LiftedFromSubasset = true
				cp.FinalScore = lifted
				parent.ScoreBreakdown = &cp
			}
		} else {
			parentDem := computeTargetDemotion(parent, explicitMap[t.parentSkillKey])
			lifted := t.Score * 0.95 * parentDem
			if lifted > parent.Score {
				parent.Score = lifted
				if parent.ScoreBreakdown != nil {
					parent.ScoreBreakdown.SubassetLift = lifted
					parent.ScoreBreakdown.LiftedFromSubasset = true
					parent.ScoreBreakdown.FinalScore = lifted
				}
			}
		}
		parent.MatchedSubassets = append(parent.MatchedSubassets, t.Path)
		scoredMap[t.parentSkillKey] = parent
		collapsed[tk] = true
	}

	if !req.IncludeSuperseded {
		hasLiveSuccessorInSet := func(startKey string) bool {
			visited := map[string]bool{startKey: true}
			cur := scoredMap[startKey].supersededByKey
			for hop := 0; hop < 8 && cur != ""; hop++ {
				if visited[cur] {
					return false
				}
				visited[cur] = true
				succ, ok := scoredMap[cur]
				if !ok {
					return false
				}
				if !collapsed[cur] && succ.Status == "active" && succ.CanonicalStatus != "archived" && succ.CanonicalStatus != "superseded" {
					return true
				}
				cur = succ.supersededByKey
			}
			return false
		}
		var toHide []string
		for tk, t := range scoredMap {
			if collapsed[tk] || explicitMap[tk] || t.CanonicalStatus != "superseded" {
				continue
			}
			if hasLiveSuccessorInSet(tk) {
				toHide = append(toHide, tk)
			}
		}
		for _, tk := range toHide {
			collapsed[tk] = true
		}
	}

	for pass := 0; pass < 3; pass++ {
		changed := false
		for tk, t := range scoredMap {
			if collapsed[tk] || t.supersededByKey == "" || explicitMap[tk] {
				continue
			}
			if succ, ok := scoredMap[t.supersededByKey]; ok && !collapsed[t.supersededByKey] && succ.Score > 0 && t.Score >= succ.Score {
				t.Score = succ.Score * 0.99
				if t.ScoreBreakdown != nil {
					t.ScoreBreakdown.FinalScore = t.Score
					t.ScoreBreakdown.SupersededCapped = true
				}
				scoredMap[tk] = t
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	out := make([]Target, 0, len(scoredMap))
	for tk, t := range scoredMap {
		if collapsed[tk] {
			continue
		}
		if len(t.MatchedSubassets) > 1 {
			sort.Strings(t.MatchedSubassets)
		}
		out = append(out, t)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].targetKey < out[j].targetKey
	})
	if len(out) > limit {
		out = out[:limit]
	}
	idx.resolveTargetSuperseded(ctx, out, rootAbsByID)
	return out, nil
}

func targetRolePrior(role, knowledgeKind string) float64 {
	switch role {
	case "skill":
		return 1.18
	case "domain":
		return 1.15
	case "rule":
		return 1.12
	case "knowledge":
		if knowledgeKind == "fact_sheet" || knowledgeKind == "ledger" {
			return 1.08
		}
		return 1.00
	case "memory":
		return 0.95
	case "reference":
		return 0.78
	default:
		return 1.00
	}
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
