package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

const memorySelectCols = `
	m.id, m.scope, COALESCE(m.source_id, ''), m.memory_type, m.title, m.summary,
	m.tags_json, m.entities_json, json(m.payload_jsonb), m.status, m.pinned,
	m.confidence, m.hit_count, m.override_count,
	m.valid_from, COALESCE(m.valid_until, ''), COALESCE(m.superseded_by, ''), m.source_ref,
	m.created_at, m.updated_at, m.last_used_at, COALESCE(m.expires_at, '')`

const (
	// SQLite FTS5 bm25 column weights matching migrations.go column order.
	// targets_fts: (title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
	targetsBM25Weights = "10.0, 8.0, 4.5, 4.0, 3.0, 1.5, 0.5, 3.0, 1.0"
	// memories_fts: (title, summary, tags_json, entities_json)
	memoriesBM25Weights = "5.0, 1.5, 3.0, 2.5"
	// sources_fts: (source_id, description, when_to_use, field_spec_json, location)
	sourcesBM25Weights = "4.0, 2.0, 3.0, 1.5, 1.0"
)

// Recall implements memory.Engine.Recall with unified search across memories,
// indexed host targets (skills/rules/domains/knowledge), and registered external sources.
func (e *CoreEngine) Recall(ctx context.Context, req memory.RecallRequest) (memory.RecallResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = e.cfg.Search.DefaultRecallLimit
	}

	// Determine which layers to search.
	layers := req.Include
	if len(layers) == 0 {
		if len(req.IDs) > 0 || req.AsOf != "" || req.SourceID != "" {
			layers = []string{"memories"}
		} else {
			layers = []string{"memories", "targets", "sources"}
		}
	}
	want := func(name string) bool {
		return slices.Contains(layers, name)
	}

	var resp memory.RecallResponse

	// #71: A non-empty query made solely of symbols/emoji produces zero searchable
	// tokens. Return empty results with an explicit meta.query_ignored hint instead
	// of returning the entire DB or silently looking like an ordinary miss.
	if strings.TrimSpace(req.Query) != "" && len(extractSearchTokens(req.Query)) == 0 {
		resp.Meta = map[string]any{
			"query_ignored": "query contained no searchable alphanumeric or CJK tokens",
		}
		return resp, nil
	}

	if want("memories") {
		mems, err := e.recallMemories(ctx, req, limit)
		if err != nil {
			return resp, err
		}
		resp.Memories = mems
	}

	if want("targets") && len(req.IDs) == 0 && req.AsOf == "" {
		targets, err := e.recallTargets(ctx, req, limit)
		if err != nil {
			return resp, err
		}
		resp.Targets = targets
	}

	if want("sources") && len(req.IDs) == 0 && req.AsOf == "" {
		sources, err := e.recallSources(ctx, req.Scope, req.Query, limit)
		if err != nil {
			return resp, err
		}
		resp.Sources = sources
		// #73 + #119: Batch last_referenced_at touch into a single SQL statement with
		// a short 200ms drop-on-busy timeout, and skip completely when SkipTelemetry=true.
		if len(sources) > 0 && !req.SkipTelemetry && !isExcludedTelemetryActor(req.Actor) {
			tctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			nowStr := e.nowRFC3339()
			ph := strings.TrimRight(strings.Repeat("?,", len(sources)), ",")
			uArgs := make([]any, 0, len(sources)+1)
			uArgs = append(uArgs, nowStr)
			for _, s := range sources {
				uArgs = append(uArgs, s.SourceID)
			}
			_, _ = e.handles.RW.ExecContext(tctx, `UPDATE source_registry SET last_referenced_at = ? WHERE source_id IN (`+ph+`)`, uArgs...)
			cancel()
		}
	}

	resp.Total = len(resp.Memories) + len(resp.Targets) + len(resp.Sources)

	// #127: If the DB was just upgraded from pre-v4 and targets haven't been
	// presaturated yet, attach an explicit warning and skip telemetry so worker
	// queries during the rebuild window do not pollute zero_hit_queries.
	needsPresat := e.needsPresaturate(ctx)
	if needsPresat {
		if resp.Meta == nil {
			resp.Meta = make(map[string]any)
		}
		resp.Meta["needs_presaturate"] = true
		resp.Meta["warning"] = "knowledge_targets was cleared during schema upgrade; run 'sidera discover' to presaturate indexed targets"
	}

	// Best-effort search telemetry logging (Opus N4: never fails Recall).
	if !needsPresat && strings.TrimSpace(req.Query) != "" && !req.SkipTelemetry && !isExcludedTelemetryActor(req.Actor) {
		e.recordRecallTelemetryBestEffort(ctx, req, layers, resp)
	}

	return resp, nil
}

func (e *CoreEngine) needsPresaturate(ctx context.Context) bool {
	var val string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = 'needs_presaturate'`).Scan(&val); err != nil {
		return false
	}
	return val == "1" || strings.EqualFold(val, "true")
}

func isExcludedTelemetryActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	return isGuardianActor(a) || a == "eval" || strings.HasPrefix(a, "eval-") || strings.HasPrefix(a, "eval_")
}

func (e *CoreEngine) recordRecallTelemetryBestEffort(
	ctx context.Context,
	req memory.RecallRequest,
	layers []string,
	resp memory.RecallResponse,
) {
	qNorm := strings.ToLower(strings.TrimSpace(req.Query))
	qSum := sha256.Sum256([]byte(qNorm))
	qHash := hex.EncodeToString(qSum[:])[:16]
	now := e.now()
	nowStr := now.Format(time.RFC3339)
	dayUTC := now.Format("2006-01-02")
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "agent"
	}

	topTargetKeys := make([]string, 0, len(resp.Targets))
	topScore := 0.0
	for _, t := range resp.Targets {
		if t.TargetKey != "" {
			topTargetKeys = append(topTargetKeys, t.TargetKey)
		}
		if t.Score > topScore {
			topScore = t.Score
		}
	}
	topMemIDs := make([]string, 0, len(resp.Memories))
	for _, m := range resp.Memories {
		topMemIDs = append(topMemIDs, m.ID)
		if m.Score > topScore {
			topScore = m.Score
		}
	}

	// #119: Run all telemetry writes in ONE short transaction with a 200ms timeout
	// so Recall never stalls behind a slow writer (drops silently on busy/timeout).
	tctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	tx, err := e.handles.RW.BeginTx(tctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	logID := e.newID("qlog")
	if _, err := tx.ExecContext(tctx, `
		INSERT INTO recall_logs (
			log_id, query, query_hash, scope, layers_json,
			memory_hits, target_hits, source_hits,
			top_target_keys, top_memory_ids, top_score, actor, day_utc, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		logID, strings.TrimSpace(req.Query), qHash, req.Scope, marshalJSONString(layers, "[]"),
		len(resp.Memories), len(resp.Targets), len(resp.Sources),
		marshalJSONString(topTargetKeys, "[]"), marshalJSONString(topMemIDs, "[]"),
		topScore, actor, dayUTC, nowStr,
	); err != nil {
		return
	}

	// Dedupe target impressions per (target_key, actor, query_hash, day_utc).
	for _, tk := range topTargetKeys {
		res, err := tx.ExecContext(tctx, `
			INSERT OR IGNORE INTO recall_impressions (target_key, actor, query_hash, day_utc)
			VALUES (?, ?, ?, ?)`,
			tk, actor, qHash, dayUTC,
		)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			_, _ = tx.ExecContext(tctx, `
				INSERT INTO target_stats (target_key, impression_count, adoption_count, negative_count, last_recalled_at)
				VALUES (?, 1, 0, 0, ?)
				ON CONFLICT(target_key) DO UPDATE SET
					impression_count = target_stats.impression_count + 1,
					last_recalled_at = excluded.last_recalled_at`,
				tk, nowStr,
			)
		}
	}
	_ = tx.Commit()
}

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

// normalizeIndexScores proportionally scales raw positive BM25 scores for a
// single index by maxV, clamped to [0.05, 1.0] (#116). Unlike min-max scaling,
// adding an irrelevant low-score candidate cannot perturb scores among top hits.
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

func combineIndexSignals(unicodeRaw, trigramRaw map[string]float64, likeHits map[string]int, totalShort int) map[string]float64 {
	uNorm := normalizeIndexScores(unicodeRaw)
	tNorm := normalizeIndexScores(trigramRaw)
	out := make(map[string]float64)
	for id, s := range uNorm {
		out[id] = s
	}
	for id, s := range tNorm {
		if s > out[id] {
			out[id] = s
		}
	}
	if totalShort > 0 {
		for id, hits := range likeHits {
			frac := float64(hits) / float64(totalShort)
			if frac > 1.0 {
				frac = 1.0
			}
			// Cap LIKE-only base relevance below 0.80 so single generic 2-gram hits never inflate to 1.0.
			ls := 0.15 + 0.65*frac
			if ls > out[id] {
				out[id] = ls
			}
		}
	}
	return out
}

func (e *CoreEngine) recallMemories(ctx context.Context, req memory.RecallRequest, limit int) ([]memory.MemoryCard, error) {
	// L2 Direct fetch by IDs.
	if len(req.IDs) > 0 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(req.IDs)), ",")
		args := make([]any, 0, len(req.IDs))
		for _, id := range req.IDs {
			args = append(args, id)
		}
		rows, err := e.handles.RO.QueryContext(ctx,
			`SELECT `+memorySelectCols+` FROM memories m WHERE m.id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []memory.MemoryCard
		for rows.Next() {
			m, err := scanMemoryRow(rows, true)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, rows.Err()
	}

	nowStr := e.nowRFC3339()

	var filterWhere []string
	var filterArgs []any

	if req.AsOf != "" {
		asOfUTC, err := normalizeRFC3339UTC(req.AsOf, "")
		if err != nil {
			return nil, fmt.Errorf("invalid as_of timestamp: %w", err)
		}
		filterWhere = append(filterWhere, "m.valid_from <= ? AND (m.valid_until IS NULL OR m.valid_until > ?) AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)")
		filterArgs = append(filterArgs, asOfUTC, asOfUTC, asOfUTC)
	} else if req.IncludeArchived {
		filterWhere = append(filterWhere, "m.status IN ('active', 'candidate', 'archived') AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)")
		filterArgs = append(filterArgs, nowStr)
	} else {
		filterWhere = append(filterWhere, "m.status IN ('active', 'candidate') AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)")
		filterArgs = append(filterArgs, nowStr)
	}

	if req.SourceID != "" {
		filterWhere = append(filterWhere, "m.source_id = ?")
		filterArgs = append(filterArgs, req.SourceID)
	}

	if len(req.MemoryTypes) > 0 {
		ph := strings.TrimRight(strings.Repeat("?,", len(req.MemoryTypes)), ",")
		filterWhere = append(filterWhere, "m.memory_type IN ("+ph+")")
		for _, mt := range req.MemoryTypes {
			filterArgs = append(filterArgs, mt)
		}
	}

	if scClause, scArgs := scopeSQLFilter("m.scope", req.Scope); scClause != "" {
		filterWhere = append(filterWhere, scClause)
		filterArgs = append(filterArgs, scArgs...)
	}

	// #87 / #122: Push tag filter into SQL BEFORE FTS LIMIT 200 so rare tags are
	// never crowded out by untagged higher-BM25 memories.
	if len(req.Tags) > 0 {
		var cleanTags []string
		for _, tg := range req.Tags {
			if s := strings.ToLower(strings.TrimSpace(tg)); s != "" {
				cleanTags = append(cleanTags, s)
			}
		}
		if len(cleanTags) > 0 {
			ph := strings.TrimRight(strings.Repeat("?,", len(cleanTags)), ",")
			filterWhere = append(filterWhere, "EXISTS (SELECT 1 FROM json_each(m.tags_json) WHERE lower(value) IN ("+ph+"))")
			for _, tg := range cleanTags {
				filterArgs = append(filterArgs, tg)
			}
		}
	}

	hasQuery := strings.TrimSpace(req.Query) != ""
	var baseRelScores map[string]float64

	if hasQuery {
		var err error
		baseRelScores, err = e.searchMemoriesFTS(ctx, req.Query, filterWhere, filterArgs)
		if err != nil {
			return nil, err
		}
		if len(baseRelScores) == 0 {
			return nil, nil
		}
	}

	where := make([]string, 0, len(filterWhere)+1)
	args := make([]any, 0, len(filterArgs)+len(baseRelScores))
	if hasQuery {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(baseRelScores)), ",")
		where = append(where, "m.id IN ("+placeholders+")")
		for id := range baseRelScores {
			args = append(args, id)
		}
	}
	where = append(where, filterWhere...)
	args = append(args, filterArgs...)

	sqlQuery := `SELECT ` + memorySelectCols + ` FROM memories m WHERE ` + strings.Join(where, " AND ")
	rows, err := e.handles.RO.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	queryUnits := effectiveQueryUnits(req.Query)
	type scoredMem struct {
		card       memory.MemoryCard
		baseRel    float64
		coverage   float64
		relevance  float64
		scopeBoost float64
	}
	var candidates []scoredMem
	maxRel := 0.0

	for rows.Next() {
		m, err := scanMemoryRow(rows, req.IncludePayload)
		if err != nil {
			return nil, err
		}
		ok, boost := scopeMatches(m.Scope, req.Scope)
		if !ok {
			continue
		}
		if len(req.Tags) > 0 && !hasAnyTag(m.Tags, req.Tags) {
			continue
		}
		baseRel := 1.0
		cov := 1.0
		if hasQuery {
			baseRel = baseRelScores[m.ID]
			indexedLower := strings.ToLower(m.Title + " " + m.Summary + " " + strings.Join(m.Tags, " ") + " " + strings.Join(m.Entities, " "))
			cov = computeQueryCoverage(queryUnits, indexedLower)
		}
		rel := baseRel * (0.5 + 0.5*cov)
		if rel > maxRel {
			maxRel = rel
		}
		candidates = append(candidates, scoredMem{
			card:       m,
			baseRel:    baseRel,
			coverage:   cov,
			relevance:  rel,
			scopeBoost: boost,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	now := e.now()
	lambda := e.cfg.Lifecycle.DecayLambda

	out := make([]memory.MemoryCard, 0, len(candidates))
	for _, c := range candidates {
		days := 0.0
		if t, err := time.Parse(time.RFC3339, c.card.LastUsedAt); err == nil {
			d := now.Sub(t).Hours() / 24.0
			if d > 0 {
				days = d
			}
		}
		decay := 1.0
		if !c.card.Pinned {
			decay = math.Exp(-lambda * days)
		}
		hitFactor := math.Log(1.0 + float64(max(c.card.HitCount, 1)))
		overridePenalty := 1.0 / (1.0 + 0.5*float64(c.card.OverrideCount))

		typeMult := 1.0
		switch c.card.MemoryType {
		case "procedural_candidate":
			typeMult = 1.12
		case "semantic":
			typeMult = 1.05
		case "episodic":
			typeMult = 0.92
		}
		statusMult := 1.0
		if c.card.Status == "candidate" {
			statusMult = 0.78
		}
		pinMult := 1.0
		if c.card.Pinned {
			pinMult = 1.20
		}

		priorLog := math.Log(typeMult) + math.Log(statusMult) + math.Log(pinMult)
		priorClamped := clampFloat(math.Exp(priorLog), 0.55, 1.85)
		priorGated := false
		if hasQuery && priorClamped > 1.0 && c.coverage < 0.5 {
			priorClamped = 1.0
			priorGated = true
		}

		finalScore := c.relevance * c.scopeBoost * priorClamped * c.card.Confidence * hitFactor * decay * overridePenalty
		c.card.Score = finalScore
		if req.Explain {
			c.card.ScoreBreakdown = &memory.ScoreBreakdown{
				BaseRel:       c.baseRel,
				Coverage:      c.coverage,
				Relevance:     c.relevance,
				ScopeBoost:    c.scopeBoost,
				RolePrior:     typeMult,
				StatusMult:    statusMult,
				PinMult:       pinMult,
				Confidence:    c.card.Confidence,
				HitFactor:     hitFactor,
				FreshnessMult: decay,
				PriorClamped:  priorClamped,
				PriorGated:    priorGated,
				DemotionMult:  overridePenalty,
				FinalScore:    finalScore,
			}
		}
		out = append(out, c.card)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (e *CoreEngine) searchMemoriesFTS(ctx context.Context, query string, filterWhere []string, filterArgs []any) (map[string]float64, error) {
	extraSQL := ""
	if len(filterWhere) > 0 {
		extraSQL = " AND " + strings.Join(filterWhere, " AND ")
	}
	unicodeRaw := make(map[string]float64)
	trigramRaw := make(map[string]float64)
	likeHits := make(map[string]int)

	if ftsQ := buildUnicode61Query(query); ftsQ != "" {
		qArgs := make([]any, 0, 1+len(filterArgs))
		qArgs = append(qArgs, ftsQ)
		qArgs = append(qArgs, filterArgs...)
		rows, err := e.handles.RO.QueryContext(ctx, `
			SELECT m.id, -bm25(memories_fts, `+memoriesBM25Weights+`) AS score
			FROM memories_fts
			JOIN memories m ON m.rowid = memories_fts.rowid
			WHERE memories_fts MATCH ?`+extraSQL+`
			ORDER BY bm25(memories_fts, `+memoriesBM25Weights+`) ASC
			LIMIT 200`, qArgs...)
		if err != nil {
			return nil, fmt.Errorf("memories_fts query: %w", err)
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
		rows.Close()
	}

	if e.cfg.Search.EnableTrigram {
		if triQ := buildTrigramQuery(query); triQ != "" {
			qArgs := make([]any, 0, 1+len(filterArgs))
			qArgs = append(qArgs, triQ)
			qArgs = append(qArgs, filterArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT m.id, -bm25(memories_fts_trigram, `+memoriesBM25Weights+`) AS score
				FROM memories_fts_trigram
				JOIN memories m ON m.rowid = memories_fts_trigram.rowid
				WHERE memories_fts_trigram MATCH ?`+extraSQL+`
				ORDER BY bm25(memories_fts_trigram, `+memoriesBM25Weights+`) ASC
				LIMIT 200`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						if prev, ok := trigramRaw[id]; !ok || s > prev {
							trigramRaw[id] = s
						}
					}
				}
				rows.Close()
			}
		}
	}

	shortTerms := extractShortTerms(query)
	for _, term := range shortTerms {
		like := "%" + escapeSQLLike(term) + "%"
		qArgs := make([]any, 0, 4+len(filterArgs))
		qArgs = append(qArgs, like, like, like, like)
		qArgs = append(qArgs, filterArgs...)
		rows, err := e.handles.RO.QueryContext(ctx, `
			SELECT m.id FROM memories m
			WHERE (m.title LIKE ? ESCAPE '\' OR m.summary LIKE ? ESCAPE '\' OR m.tags_json LIKE ? ESCAPE '\' OR m.entities_json LIKE ? ESCAPE '\')`+extraSQL+`
			LIMIT 200`, qArgs...)
		if err == nil {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err == nil {
					likeHits[id]++
				}
			}
			rows.Close()
		}
	}

	return combineIndexSignals(unicodeRaw, trigramRaw, likeHits, len(shortTerms)), nil
}

func (e *CoreEngine) loadContestedTargetRefs(ctx context.Context) map[string]bool {
	contested := make(map[string]bool)
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT target_ref, target_path FROM proposals
		WHERE status = 'contested' OR (kind = 'flag_suspect' AND status IN ('pending', 'contested'))`)
	if err != nil {
		return contested
	}
	defer rows.Close()
	for rows.Next() {
		var ref, path string
		if err := rows.Scan(&ref, &path); err == nil {
			if ref != "" {
				contested[ref] = true
			}
			if path != "" {
				contested[cleanRelPath(path)] = true
			}
		}
	}
	return contested
}

func (e *CoreEngine) recallTargets(ctx context.Context, req memory.RecallRequest, limit int) ([]memory.TargetSummary, error) {
	hasQuery := strings.TrimSpace(req.Query) != ""
	scClause, scArgs := scopeSQLFilter("t.scope", req.Scope)
	extraFilter := ""
	if scClause != "" {
		extraFilter += " AND " + scClause
	}
	if !req.IncludeArchived {
		extraFilter += " AND t.canonical_status != 'archived'"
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
			qArgs := append([]any{ftsQ}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT t.target_id, -bm25(targets_fts, `+targetsBM25Weights+`) AS score
				FROM targets_fts
				JOIN knowledge_targets t ON t.rowid = targets_fts.rowid
				WHERE targets_fts MATCH ? AND t.status = 'active'`+extraFilter+`
				ORDER BY bm25(targets_fts, `+targetsBM25Weights+`) ASC
				LIMIT 200`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						if prev, ok := unicodeRaw[id]; !ok || s > prev {
							unicodeRaw[id] = s
						}
					}
				}
				rows.Close()
			}
		}

		if e.cfg.Search.EnableTrigram {
			if triQ := buildTrigramQuery(req.Query); triQ != "" {
				qArgs := append([]any{triQ}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT t.target_id, -bm25(targets_fts_trigram, `+targetsBM25Weights+`) AS score
					FROM targets_fts_trigram
					JOIN knowledge_targets t ON t.rowid = targets_fts_trigram.rowid
					WHERE targets_fts_trigram MATCH ? AND t.status = 'active'`+extraFilter+`
					ORDER BY bm25(targets_fts_trigram, `+targetsBM25Weights+`) ASC
					LIMIT 200`, qArgs...)
				if err == nil {
					for rows.Next() {
						var id string
						var s float64
						if err := rows.Scan(&id, &s); err == nil {
							if prev, ok := trigramRaw[id]; !ok || s > prev {
								trigramRaw[id] = s
							}
						}
					}
					rows.Close()
				}
			}
		}

		shortTerms = extractShortTerms(req.Query)
		for _, term := range shortTerms {
			like := "%" + escapeSQLLike(term) + "%"
			qArgs := append([]any{like, like, like, like, like, like, like}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT t.target_id FROM knowledge_targets t
				WHERE t.status = 'active' AND (
					t.title LIKE ? ESCAPE '\' OR t.aliases_json LIKE ? ESCAPE '\' OR t.tags_json LIKE ? ESCAPE '\'
					OR t.headings_text LIKE ? ESCAPE '\' OR t.enriched_summary LIKE ? ESCAPE '\'
					OR t.summary LIKE ? ESCAPE '\' OR t.body_excerpt LIKE ? ESCAPE '\'
				)`+extraFilter+`
				LIMIT 200`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err == nil {
						likeMatchedTerms[id] = append(likeMatchedTerms[id], term)
					}
				}
				rows.Close()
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
		// #147b + #156 + #164 + #167 + #170: Direct exact-path lookup with strict scoping:
		//   - Target key ("<root_id>:<rel_path>"): matches ONLY that root_id + exact rel_path.
		//   - Absolute query path ("/..."): matches ONLY target whose abs_path equals it.
		//   - Relative query path with "/": matches ONLY exact rel_path (optional "./")
		//     or "<rootDirBase|root_id>/<rel_path>", keeping ONLY the longest match.
		//   - Bare basename (optional "./"): matches ONLY when globally unique (COUNT(*) == 1).
		// #182: Load registered active root IDs so "<ident>:<path>" is scoped as a
		// target key ONLY when <ident> is a real registered root_id (dots allowed);
		// prose/tool labels like path:, file:, see:, Note: drop the prefix and match
		// the path normally.
		registeredRootIDs := make(map[string]bool)
		if rRows, rerr := e.handles.RO.QueryContext(ctx, `SELECT LOWER(root_id) FROM knowledge_roots WHERE status = 'active'`); rerr == nil {
			for rRows.Next() {
				var rid string
				if rRows.Scan(&rid) == nil && rid != "" {
					registeredRootIDs[rid] = true
				}
			}
			rRows.Close()
		}
		for _, fn := range extractFilenameQueriesForRoots(req.Query, registeredRootIDs) {
			type pathCand struct {
				id       string
				matchLen int
			}
			var matched []pathCand
			maxLen := 0

			if idx := strings.IndexByte(fn, ':'); idx > 0 {
				tokRoot := fn[:idx]
				tokRel := strings.TrimPrefix(fn[idx+1:], "./")
				qArgs := append([]any{tokRoot, tokRel}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
					FROM knowledge_targets t
					JOIN knowledge_roots r ON r.root_id = t.root_id
					WHERE t.status = 'active' AND LOWER(t.root_id) = ? AND LOWER(t.rel_path) = ?`+extraFilter+`
					LIMIT 10`, qArgs...)
				if err == nil {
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
					rows.Close()
				}
			} else if strings.HasPrefix(fn, "/") {
				qArgs := append([]any{fn}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
					FROM knowledge_targets t
					JOIN knowledge_roots r ON r.root_id = t.root_id
					WHERE t.status = 'active' AND LOWER(r.abs_path || '/' || t.rel_path) = ?`+extraFilter+`
					LIMIT 10`, qArgs...)
				if err == nil {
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
					rows.Close()
				}
			} else {
				cleanFN := strings.TrimPrefix(fn, "./")
				if strings.Contains(cleanFN, "/") {
					idx := strings.IndexByte(cleanFN, '/')
					firstSeg, rest := cleanFN[:idx], cleanFN[idx+1:]
					qArgs := append([]any{cleanFN, rest, firstSeg, "%/" + escapeSQLLike(firstSeg)}, scArgs...)
					rows, err := e.handles.RO.QueryContext(ctx, `
						SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
						FROM knowledge_targets t
						JOIN knowledge_roots r ON r.root_id = t.root_id
						WHERE t.status = 'active' AND (
							LOWER(t.rel_path) = ?
							OR (LOWER(t.rel_path) = ? AND (LOWER(t.root_id) = ? OR LOWER(r.abs_path) LIKE ? ESCAPE '\'))
						)`+extraFilter+`
						LIMIT 50`, qArgs...)
					if err == nil {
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
						rows.Close()
					}
				} else {
					likeSuffix := "%/" + escapeSQLLike(cleanFN)
					var cnt int
					if e.handles.RO.QueryRowContext(ctx, `
						SELECT COUNT(*) FROM knowledge_targets
						WHERE status = 'active' AND (LOWER(rel_path) = ? OR LOWER(rel_path) LIKE ? ESCAPE '\')`,
						cleanFN, likeSuffix).Scan(&cnt) == nil && cnt == 1 {
						qArgs := append([]any{cleanFN, likeSuffix}, scArgs...)
						rows, err := e.handles.RO.QueryContext(ctx, `
							SELECT t.target_id, t.root_id, r.abs_path, t.rel_path
							FROM knowledge_targets t
							JOIN knowledge_roots r ON r.root_id = t.root_id
							WHERE t.status = 'active' AND (LOWER(t.rel_path) = ? OR LOWER(t.rel_path) LIKE ? ESCAPE '\')`+extraFilter+`
							LIMIT 5`, qArgs...)
						if err == nil {
							for rows.Next() {
								var id, rid, rAbs, rRel string
								if rows.Scan(&id, &rid, &rAbs, &rRel) == nil {
									if ml := matchQueryPathToken(fn, rid, rAbs, rRel, filepath.Join(rAbs, rRel), true); ml > 0 {
										matched = append(matched, pathCand{id: id, matchLen: ml})
										if ml > maxLen {
											maxLen = ml
										}
									}
								}
							}
							rows.Close()
						}
					}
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
	_ = e.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets WHERE status = 'active'`).Scan(&totalActiveTargets)

	sqlQuery := `
		SELECT ` + targetSelectCols + `, t.headings_text, t.body_excerpt
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE t.status = 'active'`
	if !req.IncludeArchived {
		sqlQuery += ` AND t.canonical_status != 'archived'`
	}
	var args []any
	if hasQuery {
		ph := strings.TrimRight(strings.Repeat("?,", len(baseRelScores)), ",")
		sqlQuery += ` AND t.target_id IN (` + ph + `)`
		for id := range baseRelScores {
			args = append(args, id)
		}
	}

	rows, err := e.handles.RO.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	queryGroups := decomposeQueryGroups(req.Query)
	type scoredTarget struct {
		target       memory.TargetSummary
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
		var t memory.TargetSummary
		var rootAbs, tagsJSON, aliasesJSON, headingsText, bodyExcerpt string
		if err := rows.Scan(
			&t.TargetID, &t.TargetKey, &t.RootID, &t.RelPath, &rootAbs,
			&t.FamilyKey, &t.ParentSkillKey, &t.Role, &t.Scope, &t.Title, &t.Summary, &t.EnrichedSummary,
			&tagsJSON, &aliasesJSON, &t.KnowledgeKind, &t.Volatility, &t.CanonicalStatus, &t.SupersededBy,
			&t.AuthorityWeight, &t.VerifiedAt, &t.EnrichedHash, &t.ContentHash, &t.ContentChangedAt,
			&t.InlinkCount, &t.ImpressionCount, &t.AdoptionCount, &t.NegativeCount,
			&t.PromotionPolicy, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
			&headingsText, &bodyExcerpt,
		); err != nil {
			return nil, err
		}
		ok, boost := scopeMatches(t.Scope, req.Scope)
		if !ok {
			continue
		}
		t.AbsPath = filepath.Join(rootAbs, t.RelPath)
		t.Tags = unmarshalStringSlice(tagsJSON)
		t.Aliases = unmarshalStringSlice(aliasesJSON)

		indexedLower := ""
		titleLower := ""
		var indexedLatin, titleLatin map[string]struct{}
		explicit := false
		exactFile := false
		if hasQuery {
			indexedLower = strings.ToLower(strings.Join([]string{
				t.Title, aliasesJSON, tagsJSON, headingsText, t.EnrichedSummary, t.Summary, bodyExcerpt, t.RelPath,
			}, " "))
			titleLower = strings.ToLower(strings.Join([]string{t.Title, aliasesJSON, tagsJSON, t.RelPath}, " "))
			indexedLatin = extractLatinTokenSet(indexedLower)
			titleLatin = extractLatinTokenSet(titleLower)
			exactFile = matchedExactTargets[t.TargetID]
			explicit = exactFile || queryExplicitlyTargetsVersion(req.Query, t.RelPath)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, nil
	}

	// Compute per-unit corpus IDF weights so rare domain terms ("记账", "ntfy", "addy")
	// dominate ubiquitous generic terms ("规则", "文件", "检查"), with per-token group
	// normalization so a Chinese phrase does not outweigh an English keyword 3:1.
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
			// Synthetic overlapping CJK 2-grams from multi-char runs with df==0
			// (cross-word boundary artifacts like "类规") get weight 0.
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
			// Dampen trigram-only hits that lack coverage so a generic 3-gram fluke
			// cannot inflate to 1.0 over an exact rare-term match.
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
			// #147b: When query explicitly names this document's exact path or
			// filename (e.g. "deploy.md"), guarantee strong relevance so it ranks Top-1.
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

	contested := e.loadContestedTargetRefs(ctx)
	now := e.now()
	adoptionWeight := e.cfg.Search.AdoptionBoostWeight

	// #120: Load active (non-cleared) misleading feedback events and compute
	// exponential 90-day time decay per content_hash.
	type negEvent struct {
		contentHash string
		createdAt   string
	}
	negEventsByKey := make(map[string][]negEvent)
	hasAnyEventByKey := make(map[string]bool)
	if nRows, nerr := e.handles.RO.QueryContext(ctx, `
		SELECT target_key, content_hash, created_at, cleared_at
		FROM target_feedback_events
		WHERE signal = 'misleading'`); nerr == nil {
		for nRows.Next() {
			var tk, ch, ca, cl string
			if nRows.Scan(&tk, &ch, &ca, &cl) == nil {
				hasAnyEventByKey[tk] = true
				if cl == "" {
					negEventsByKey[tk] = append(negEventsByKey[tk], negEvent{contentHash: ch, createdAt: ca})
				}
			}
		}
		nRows.Close()
	}
	effectiveNegative := func(t memory.TargetSummary) float64 {
		if hasAnyEventByKey[t.TargetKey] {
			sum := 0.0
			for _, ev := range negEventsByKey[t.TargetKey] {
				if ev.contentHash != "" && t.ContentHash != "" && ev.contentHash != t.ContentHash {
					continue
				}
				w := 1.0
				if ts, err := time.Parse(time.RFC3339, ev.createdAt); err == nil {
					if days := now.Sub(ts).Hours() / 24.0; days > 0 {
						w = math.Exp(-days / 90.0)
					}
				}
				sum += w
			}
			return sum
		}
		// Legacy fallback for pre-v5 rows that only have target_stats.negative_count.
		if t.NegativeCount > 0 {
			return float64(t.NegativeCount)
		}
		return 0
	}
	computeTargetDemotion := func(t memory.TargetSummary, explicit bool) float64 {
		d := 1.0
		if !explicit {
			switch t.CanonicalStatus {
			case "superseded":
				d *= 0.25
			case "superseded_heuristic":
				d *= 0.50
			}
		}
		if effNeg := effectiveNegative(t); effNeg > 0 {
			d *= 1.0 / (1.0 + 0.4*effNeg)
		}
		if contested[t.TargetKey] || contested[cleanRelPath(t.RelPath)] {
			d *= 0.65
		}
		return d
	}

	scoredMap := make(map[string]memory.TargetSummary, len(cands))
	explicitMap := make(map[string]bool, len(cands))

	for _, c := range cands {
		t := c.target
		// #144: Score superseded targets normally (with ×0.25 demotion) and defer
		// hiding until after grouping so a superseded doc is hidden ONLY when its
		// live successor is actually present in the same result set!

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
		// Cap inlink boost for role=rule (already in system prompts & naturally
		// hub-linked everywhere, preventing charter/rule hub-doc bleed).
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

		adoptionMult := 1.0
		if adoptionWeight > 0 {
			ctr := (float64(t.AdoptionCount) + 1.0) / (float64(t.ImpressionCount) + 5.0)
			rawAdopt := 0.90 + 0.35*math.Min(1.0, ctr/0.5)
			adoptionMult = 1.0 + adoptionWeight*(rawAdopt-1.0)
		}

		// Sum positive/neutral priors in log space and clamp to [0.55, 1.85] (Opus P0 #2).
		priorLog := math.Log(rolePrior) + math.Log(canonPrior) + math.Log(authW) +
			math.Log(inlinkBoost) + math.Log(freshness) + math.Log(adoptionMult)
		priorClamped := clampFloat(math.Exp(priorLog), 0.55, 1.85)
		priorGated := false
		// Strict relevance gate (Opus P1): require IDF-weighted coverage >= 0.5
		// before ANY positive prior (> 1.0) applies, stopping hub-doc bleed.
		if hasQuery && priorClamped > 1.0 && c.coverage < 0.5 {
			priorClamped = 1.0
			priorGated = true
		}

		// Separate demotion multiplier (skipped for superseded when query explicitly targets it, Opus N3).
		demotion := computeTargetDemotion(t, c.explicit)

		finalScore := c.relevance * c.scopeBoost * priorClamped * demotion
		t.Score = finalScore
		if req.Explain {
			t.ScoreBreakdown = &memory.ScoreBreakdown{
				BaseRel:         c.baseRel,
				Coverage:        c.coverage,
				Relevance:       c.relevance,
				ScopeBoost:      c.scopeBoost,
				RolePrior:       rolePrior,
				CanonicalPrior:  canonPrior,
				AuthorityWeight: authW,
				InlinkBoost:     inlinkBoost,
				FreshnessMult:   freshness,
				AdoptionMult:    adoptionMult,
				PriorClamped:    priorClamped,
				PriorGated:      priorGated,
				DemotionMult:    demotion,
				ExplicitVersion: c.explicit,
				FinalScore:      finalScore,
			}
		}
		scoredMap[t.TargetKey] = t
		explicitMap[t.TargetKey] = c.explicit
	}

	// Skill sub-asset grouping (Opus P1 #12 + #118): collapse bundled sub-assets
	// under their parent SKILL.md unless the query explicitly names that sub-asset.
	// Enforce parent status/archived/superseded/scope filters AND apply parent's
	// own demotion multiplier when lifting!
	scoredKeys := make([]string, 0, len(scoredMap))
	for tk := range scoredMap {
		scoredKeys = append(scoredKeys, tk)
	}
	sort.Strings(scoredKeys)

	collapsed := make(map[string]bool)
	for _, tk := range scoredKeys {
		t := scoredMap[tk]
		if t.ParentSkillKey == "" || explicitMap[tk] {
			continue
		}
		parent, hasParent := scoredMap[t.ParentSkillKey]
		if !hasParent {
			loaded, err := e.getTargetByKey(ctx, t.ParentSkillKey)
			if err != nil {
				continue
			}
			// #146: Propagate inactive/archived parent filtering to bundled sub-assets
			// so sub-assets of an archived skill never come back on their own!
			if loaded.Status != "active" || (!req.IncludeArchived && loaded.CanonicalStatus == "archived") {
				collapsed[tk] = true
				continue
			}
			if ok, _ := scopeMatches(loaded.Scope, req.Scope); !ok {
				continue
			}
			// #146: For active or superseded parent skills, collapse the sub-asset into
			// the parent with the parent's own demotion (×0.25 if superseded); the
			// post-grouping #144/#116 passes then hide or cap it below its successor!
			parentDem := computeTargetDemotion(loaded, false)
			lifted := t.Score * 0.95 * parentDem
			parent = loaded
			parent.Score = lifted
			if req.Explain {
				var cp memory.ScoreBreakdown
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
			parentDem := computeTargetDemotion(parent, explicitMap[t.ParentSkillKey])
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
		parent.MatchedSubassets = append(parent.MatchedSubassets, t.RelPath)
		scoredMap[t.ParentSkillKey] = parent
		collapsed[tk] = true
	}

	// #122 + #144 + #146: Hide curated `superseded` targets by default ONLY when
	// a live (active, non-archived, non-superseded) successor is present in this
	// result set. When the successor is missing/archived/out-of-query, keep the
	// doc with its ×0.25 demotion and superseded_by pointer intact!
	if !req.IncludeSuperseded {
		hasLiveSuccessorInSet := func(startKey string) bool {
			visited := map[string]bool{startKey: true}
			cur := scoredMap[startKey].SupersededBy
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
				cur = succ.SupersededBy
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

	// #116: Post-scoring invariant — a superseded doc (when not explicitly queried)
	// must NEVER outrank its live successor when both are present in the result set!
	for pass := 0; pass < 3; pass++ {
		changed := false
		for tk, t := range scoredMap {
			if collapsed[tk] || t.SupersededBy == "" || explicitMap[tk] {
				continue
			}
			if succ, ok := scoredMap[t.SupersededBy]; ok && !collapsed[t.SupersededBy] && succ.Score > 0 && t.Score >= succ.Score {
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

	out := make([]memory.TargetSummary, 0, len(scoredMap))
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
		return out[i].TargetKey < out[j].TargetKey
	})
	if len(out) > limit {
		out = out[:limit]
	}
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

func (e *CoreEngine) recallSources(ctx context.Context, scope, query string, limit int) ([]memory.SourceEntry, error) {
	hasQuery := strings.TrimSpace(query) != ""
	scClause, scArgs := scopeSQLFilter("s.scope", scope)
	extraScope := ""
	if scClause != "" {
		extraScope = " AND " + scClause
	}

	var baseRelScores map[string]float64
	if hasQuery {
		unicodeRaw := make(map[string]float64)
		trigramRaw := make(map[string]float64)
		likeHits := make(map[string]int)

		if ftsQ := buildUnicode61Query(query); ftsQ != "" {
			qArgs := append([]any{ftsQ}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT s.source_id, -bm25(sources_fts, `+sourcesBM25Weights+`) AS score
				FROM sources_fts
				JOIN source_registry s ON s.rowid = sources_fts.rowid
				WHERE sources_fts MATCH ? AND s.status = 'active'`+extraScope+`
				ORDER BY bm25(sources_fts, `+sourcesBM25Weights+`) ASC
				LIMIT 200`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						if prev, ok := unicodeRaw[id]; !ok || s > prev {
							unicodeRaw[id] = s
						}
					}
				}
				rows.Close()
			}
		}
		if e.cfg.Search.EnableTrigram {
			if triQ := buildTrigramQuery(query); triQ != "" {
				qArgs := append([]any{triQ}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT s.source_id, -bm25(sources_fts_trigram, `+sourcesBM25Weights+`) AS score
					FROM sources_fts_trigram
					JOIN source_registry s ON s.rowid = sources_fts_trigram.rowid
					WHERE sources_fts_trigram MATCH ? AND s.status = 'active'`+extraScope+`
					ORDER BY bm25(sources_fts_trigram, `+sourcesBM25Weights+`) ASC
					LIMIT 200`, qArgs...)
				if err == nil {
					for rows.Next() {
						var id string
						var s float64
						if err := rows.Scan(&id, &s); err == nil {
							if prev, ok := trigramRaw[id]; !ok || s > prev {
								trigramRaw[id] = s
							}
						}
					}
					rows.Close()
				}
			}
		}
		shortTerms := extractShortTerms(query)
		for _, term := range shortTerms {
			like := "%" + escapeSQLLike(term) + "%"
			qArgs := append([]any{like, like, like, like, like}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT s.source_id FROM source_registry s
				WHERE s.status = 'active' AND (
					s.source_id LIKE ? ESCAPE '\' OR s.description LIKE ? ESCAPE '\'
					OR s.when_to_use LIKE ? ESCAPE '\' OR s.field_spec_json LIKE ? ESCAPE '\' OR s.location LIKE ? ESCAPE '\'
				)`+extraScope+`
				LIMIT 200`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err == nil {
						likeHits[id]++
					}
				}
				rows.Close()
			}
		}
		baseRelScores = combineIndexSignals(unicodeRaw, trigramRaw, likeHits, len(shortTerms))
		if len(baseRelScores) == 0 {
			return nil, nil
		}
	}

	sqlQuery := `
		SELECT source_id, scope, kind, provider, location, description, when_to_use,
		       field_spec_json, access_hint, meta_json, status, created_at, updated_at, COALESCE(last_referenced_at, '')
		FROM source_registry
		WHERE status = 'active'`
	var args []any
	if hasQuery {
		ph := strings.TrimRight(strings.Repeat("?,", len(baseRelScores)), ",")
		sqlQuery += ` AND source_id IN (` + ph + `)`
		for id := range baseRelScores {
			args = append(args, id)
		}
	}

	rows, err := e.handles.RO.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	queryUnits := effectiveQueryUnits(query)
	var out []memory.SourceEntry
	for rows.Next() {
		var s memory.SourceEntry
		var fieldJSON, metaJSON string
		if err := rows.Scan(
			&s.SourceID, &s.Scope, &s.Kind, &s.Provider, &s.Location, &s.Description, &s.WhenToUse,
			&fieldJSON, &s.AccessHint, &metaJSON, &s.Status, &s.CreatedAt, &s.UpdatedAt, &s.LastReferencedAt,
		); err != nil {
			return nil, err
		}
		ok, boost := scopeMatches(s.Scope, scope)
		if !ok {
			continue
		}
		s.FieldSpec = unmarshalMap(fieldJSON)
		s.Meta = unmarshalMap(metaJSON)
		if hasQuery {
			indexedLower := strings.ToLower(s.SourceID + " " + s.Description + " " + s.WhenToUse + " " + fieldJSON + " " + s.Location)
			cov := computeQueryCoverage(queryUnits, indexedLower)
			s.Score = baseRelScores[s.SourceID] * (0.5 + 0.5*cov) * boost
		} else {
			s.Score = boost
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].SourceID < out[j].SourceID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func hasAnyTag(memTags, wantTags []string) bool {
	for _, w := range wantTags {
		wl := strings.ToLower(strings.TrimSpace(w))
		for _, mt := range memTags {
			if strings.ToLower(strings.TrimSpace(mt)) == wl {
				return true
			}
		}
	}
	return false
}
