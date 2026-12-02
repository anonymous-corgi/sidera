package engine

import (
	"context"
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

// Recall implements memory.Engine.Recall with unified search across memories,
// indexed host targets (skills/rules/knowledge), and registered external sources.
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
		targets, err := e.recallTargets(ctx, req.Scope, req.Query, limit)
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
		// #73: Batch last_referenced_at touch into a single SQL statement.
		if len(sources) > 0 {
			nowStr := e.nowRFC3339()
			ph := strings.TrimRight(strings.Repeat("?,", len(sources)), ",")
			uArgs := make([]any, 0, len(sources)+1)
			uArgs = append(uArgs, nowStr)
			for _, s := range sources {
				uArgs = append(uArgs, s.SourceID)
			}
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE source_registry SET last_referenced_at = ? WHERE source_id IN (`+ph+`)`, uArgs...)
		}
	}

	resp.Total = len(resp.Memories) + len(resp.Targets) + len(resp.Sources)
	return resp, nil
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

	// Build shared status/expiry/scope SQL predicates so FTS5 queries apply
	// them BEFORE LIMIT 100 (#51) and expired memories are filtered out (#52).
	var filterWhere []string
	var filterArgs []any

	if req.AsOf != "" {
		// #70: Normalize as_of to UTC RFC3339Nano so non-Z offsets (e.g. -08:00)
		// compare accurately against stored UTC timestamps.
		asOfUTC, err := normalizeRFC3339UTC(req.AsOf, "")
		if err != nil {
			return nil, fmt.Errorf("invalid as_of timestamp: %w", err)
		}
		// Bi-temporal point-in-time query ignores current superseded/archived status
		// and checks reality validity interval [valid_from, valid_until) and expires_at.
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

	// Candidate BM25 scores keyed by memory ID.
	bm25Scores := make(map[string]float64)
	hasQuery := strings.TrimSpace(req.Query) != ""

	if hasQuery {
		if err := e.searchMemoriesFTS(ctx, req.Query, filterWhere, filterArgs, bm25Scores); err != nil {
			return nil, err
		}
		if len(bm25Scores) == 0 {
			return nil, nil
		}
	}

	// Load full rows for matched IDs (or all filtered rows if no query).
	where := make([]string, 0, len(filterWhere)+1)
	args := make([]any, 0, len(filterArgs)+len(bm25Scores))
	if hasQuery {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(bm25Scores)), ",")
		where = append(where, "m.id IN ("+placeholders+")")
		for id := range bm25Scores {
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

	type scored struct {
		card       memory.MemoryCard
		rawBM25    float64
		scopeBoost float64
	}
	var candidates []scored
	minBM25, maxBM25 := math.MaxFloat64, -math.MaxFloat64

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
		raw := 1.0
		if hasQuery {
			raw = bm25Scores[m.ID]
			if raw < minBM25 {
				minBM25 = raw
			}
			if raw > maxBM25 {
				maxBM25 = raw
			}
		}
		candidates = append(candidates, scored{card: m, rawBM25: raw, scopeBoost: boost})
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
		normBM25 := 1.0
		if hasQuery {
			if maxBM25 > minBM25 {
				normBM25 = 0.2 + 0.8*(c.rawBM25-minBM25)/(maxBM25-minBM25)
			} else {
				normBM25 = 1.0
			}
		}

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

		c.card.Score = (0.7*normBM25 + 0.3*c.scopeBoost) * c.card.Confidence * hitFactor * decay * overridePenalty
		out = append(out, c.card)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (e *CoreEngine) searchMemoriesFTS(ctx context.Context, query string, filterWhere []string, filterArgs []any, scores map[string]float64) error {
	extraSQL := ""
	if len(filterWhere) > 0 {
		extraSQL = " AND " + strings.Join(filterWhere, " AND ")
	}

	// 1. Primary unicode61 FTS5 query (filtered BEFORE LIMIT 100, #51).
	if ftsQ := buildUnicode61Query(query); ftsQ != "" {
		qArgs := make([]any, 0, 1+len(filterArgs))
		qArgs = append(qArgs, ftsQ)
		qArgs = append(qArgs, filterArgs...)
		rows, err := e.handles.RO.QueryContext(ctx, `
			SELECT m.id, -bm25(memories_fts) AS score
			FROM memories_fts
			JOIN memories m ON m.rowid = memories_fts.rowid
			WHERE memories_fts MATCH ?`+extraSQL+`
			ORDER BY bm25(memories_fts)
			LIMIT 100`, qArgs...)
		if err != nil {
			return fmt.Errorf("memories_fts query: %w", err)
		}
		for rows.Next() {
			var id string
			var s float64
			if err := rows.Scan(&id, &s); err == nil {
				if prev, ok := scores[id]; !ok || s > prev {
					scores[id] = s
				}
			}
		}
		rows.Close()
	}

	// 2. CJK / substring trigram FTS5 query (if enabled).
	if e.cfg.Search.EnableTrigram {
		if triQ := buildTrigramQuery(query); triQ != "" {
			qArgs := make([]any, 0, 1+len(filterArgs))
			qArgs = append(qArgs, triQ)
			qArgs = append(qArgs, filterArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT m.id, -bm25(memories_fts_trigram) AS score
				FROM memories_fts_trigram
				JOIN memories m ON m.rowid = memories_fts_trigram.rowid
				WHERE memories_fts_trigram MATCH ?`+extraSQL+`
				ORDER BY bm25(memories_fts_trigram)
				LIMIT 100`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						if prev, ok := scores[id]; !ok || s > prev {
							scores[id] = s
						}
					}
				}
				rows.Close()
			}
		}
	}

	// 3. Short CJK (1-2 rune) parameterized LIKE fallback.
	for _, term := range extractShortTerms(query) {
		like := "%" + term + "%"
		qArgs := make([]any, 0, 4+len(filterArgs))
		qArgs = append(qArgs, like, like, like, like)
		qArgs = append(qArgs, filterArgs...)
		rows, err := e.handles.RO.QueryContext(ctx, `
			SELECT m.id FROM memories m
			WHERE (m.title LIKE ? OR m.summary LIKE ? OR m.tags_json LIKE ? OR m.entities_json LIKE ?)`+extraSQL+`
			LIMIT 100`, qArgs...)
		if err == nil {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err == nil {
					if _, ok := scores[id]; !ok {
						scores[id] = 0.5
					}
				}
			}
			rows.Close()
		}
	}
	return nil
}

func (e *CoreEngine) recallTargets(ctx context.Context, scope, query string, limit int) ([]memory.TargetSummary, error) {
	hasQuery := strings.TrimSpace(query) != ""
	scores := make(map[string]float64)
	scClause, scArgs := scopeSQLFilter("t.scope", scope)
	extraScope := ""
	if scClause != "" {
		extraScope = " AND " + scClause
	}

	if hasQuery {
		if ftsQ := buildUnicode61Query(query); ftsQ != "" {
			qArgs := append([]any{ftsQ}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT t.target_id, -bm25(targets_fts) AS score
				FROM targets_fts
				JOIN knowledge_targets t ON t.rowid = targets_fts.rowid
				WHERE targets_fts MATCH ? AND t.status = 'active'`+extraScope+`
				LIMIT 50`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						scores[id] = max(scores[id], s)
					}
				}
				rows.Close()
			}
		}
		if e.cfg.Search.EnableTrigram {
			if triQ := buildTrigramQuery(query); triQ != "" {
				qArgs := append([]any{triQ}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT t.target_id, -bm25(targets_fts_trigram) AS score
					FROM targets_fts_trigram
					JOIN knowledge_targets t ON t.rowid = targets_fts_trigram.rowid
					WHERE targets_fts_trigram MATCH ? AND t.status = 'active'`+extraScope+`
					LIMIT 50`, qArgs...)
				if err == nil {
					for rows.Next() {
						var id string
						var s float64
						if err := rows.Scan(&id, &s); err == nil {
							scores[id] = max(scores[id], s)
						}
					}
					rows.Close()
				}
			}
		}
		for _, term := range extractShortTerms(query) {
			like := "%" + term + "%"
			qArgs := append([]any{like, like, like, like}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT t.target_id FROM knowledge_targets t
				WHERE t.status = 'active' AND (t.title LIKE ? OR t.summary LIKE ? OR t.tags_json LIKE ? OR t.rel_path LIKE ?)`+extraScope+`
				LIMIT 50`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err == nil {
						if _, ok := scores[id]; !ok {
							scores[id] = 0.5
						}
					}
				}
				rows.Close()
			}
		}
		if len(scores) == 0 {
			return nil, nil
		}
	}

	sqlQuery := `
		SELECT t.target_id, t.root_id, t.rel_path, r.abs_path, t.role, t.scope, t.title, t.summary,
		       t.tags_json, t.content_hash, t.promotion_policy, t.status, t.last_indexed_at, t.updated_at
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active'`
	var args []any
	if hasQuery {
		ph := strings.TrimRight(strings.Repeat("?,", len(scores)), ",")
		sqlQuery += ` AND t.target_id IN (` + ph + `)`
		for id := range scores {
			args = append(args, id)
		}
	}

	rows, err := e.handles.RO.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.TargetSummary
	for rows.Next() {
		var t memory.TargetSummary
		var rootAbs, tagsJSON string
		if err := rows.Scan(
			&t.TargetID, &t.RootID, &t.RelPath, &rootAbs, &t.Role, &t.Scope, &t.Title, &t.Summary,
			&tagsJSON, &t.ContentHash, &t.PromotionPolicy, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		ok, boost := scopeMatches(t.Scope, scope)
		if !ok {
			continue
		}
		t.AbsPath = filepath.Join(rootAbs, t.RelPath)
		t.Tags = unmarshalStringSlice(tagsJSON)
		if hasQuery {
			t.Score = (1.0 + math.Max(0, scores[t.TargetID])) * boost
		} else {
			t.Score = boost
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (e *CoreEngine) recallSources(ctx context.Context, scope, query string, limit int) ([]memory.SourceEntry, error) {
	hasQuery := strings.TrimSpace(query) != ""
	scores := make(map[string]float64)
	scClause, scArgs := scopeSQLFilter("s.scope", scope)
	extraScope := ""
	if scClause != "" {
		extraScope = " AND " + scClause
	}

	if hasQuery {
		if ftsQ := buildUnicode61Query(query); ftsQ != "" {
			qArgs := append([]any{ftsQ}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT s.source_id, -bm25(sources_fts) AS score
				FROM sources_fts
				JOIN source_registry s ON s.rowid = sources_fts.rowid
				WHERE sources_fts MATCH ? AND s.status = 'active'`+extraScope+`
				LIMIT 50`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					var s float64
					if err := rows.Scan(&id, &s); err == nil {
						scores[id] = max(scores[id], s)
					}
				}
				rows.Close()
			}
		}
		if e.cfg.Search.EnableTrigram {
			if triQ := buildTrigramQuery(query); triQ != "" {
				qArgs := append([]any{triQ}, scArgs...)
				rows, err := e.handles.RO.QueryContext(ctx, `
					SELECT s.source_id, -bm25(sources_fts_trigram) AS score
					FROM sources_fts_trigram
					JOIN source_registry s ON s.rowid = sources_fts_trigram.rowid
					WHERE sources_fts_trigram MATCH ? AND s.status = 'active'`+extraScope+`
					LIMIT 50`, qArgs...)
				if err == nil {
					for rows.Next() {
						var id string
						var s float64
						if err := rows.Scan(&id, &s); err == nil {
							scores[id] = max(scores[id], s)
						}
					}
					rows.Close()
				}
			}
		}
		for _, term := range extractShortTerms(query) {
			like := "%" + term + "%"
			qArgs := append([]any{like, like, like, like, like}, scArgs...)
			rows, err := e.handles.RO.QueryContext(ctx, `
				SELECT s.source_id FROM source_registry s
				WHERE s.status = 'active' AND (s.source_id LIKE ? OR s.description LIKE ? OR s.when_to_use LIKE ? OR s.field_spec_json LIKE ? OR s.location LIKE ?)`+extraScope+`
				LIMIT 50`, qArgs...)
			if err == nil {
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err == nil {
						if _, ok := scores[id]; !ok {
							scores[id] = 0.5
						}
					}
				}
				rows.Close()
			}
		}
		if len(scores) == 0 {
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
		ph := strings.TrimRight(strings.Repeat("?,", len(scores)), ",")
		sqlQuery += ` AND source_id IN (` + ph + `)`
		for id := range scores {
			args = append(args, id)
		}
	}

	rows, err := e.handles.RO.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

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
			s.Score = (1.0 + math.Max(0, scores[s.SourceID])) * boost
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
		return out[i].UpdatedAt > out[j].UpdatedAt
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
