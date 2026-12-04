package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// normalizeExpiresAt validates and normalizes an optional expiration timestamp
// into UTC RFC3339Nano (accepting full RFC3339 or YYYY-MM-DD date) (#52).
func normalizeExpiresAt(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return t.UTC().Add(24*time.Hour - time.Nanosecond).Format(time.RFC3339Nano), nil
		}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", fmt.Errorf("%w: invalid expires_at %q (expected RFC3339 timestamp or YYYY-MM-DD): %v", memory.ErrInvalidInput, raw, err)
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}

func validateRecordItem(item memory.RecordItem) error {
	if item.Op != "" {
		op := strings.ToLower(strings.TrimSpace(item.Op))
		switch op {
		case "override", "pin", "unpin", "archive", "restore":
		default:
			return fmt.Errorf("%w: unsupported op %q (expected override, pin, unpin, archive, or restore)", memory.ErrInvalidInput, item.Op)
		}
		targetID := item.TargetID
		if targetID == "" && op == "override" {
			targetID = item.OverrideTargetID
		}
		if strings.TrimSpace(targetID) == "" {
			return fmt.Errorf("%w: target_id is required for op %q", memory.ErrInvalidInput, op)
		}
		return nil
	}
	if _, err := normalizeExpiresAt(item.ExpiresAt); err != nil {
		return err
	}
	decision := strings.ToUpper(strings.TrimSpace(item.Decision))
	switch decision {
	case "":
		mode := strings.ToLower(strings.TrimSpace(item.Mode))
		if mode == "force" {
			if strings.TrimSpace(item.Scope) == "" || strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Summary) == "" {
				return fmt.Errorf("%w: scope, title, and summary are required for ADD", memory.ErrInvalidInput)
			}
		} else if strings.TrimSpace(item.Scope) == "" || strings.TrimSpace(item.Title) == "" {
			return fmt.Errorf("%w: scope and title are required for record", memory.ErrInvalidInput)
		}
	case "ADD":
		if strings.TrimSpace(item.Scope) == "" || strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Summary) == "" {
			return fmt.Errorf("%w: scope, title, and summary are required for ADD", memory.ErrInvalidInput)
		}
	case "REINFORCE":
		if strings.TrimSpace(item.TargetID) == "" {
			return fmt.Errorf("%w: target_id is required for REINFORCE", memory.ErrInvalidInput)
		}
	case "SUPERSEDE":
		if strings.TrimSpace(item.TargetID) == "" {
			return fmt.Errorf("%w: target_id is required for SUPERSEDE", memory.ErrInvalidInput)
		}
		if strings.TrimSpace(item.Summary) == "" {
			return fmt.Errorf("%w: summary is required for SUPERSEDE", memory.ErrInvalidInput)
		}
	case "NOOP":
	default:
		return fmt.Errorf("%w: invalid decision %q (expected ADD, REINFORCE, SUPERSEDE, or NOOP)", memory.ErrInvalidInput, item.Decision)
	}
	return nil
}

// Record implements memory.Engine.Record: 4-way memory admission, state
// mutations (override/pin/unpin/archive/restore), and atomic batch writes (#53).
func (e *CoreEngine) Record(ctx context.Context, req memory.RecordRequest) (memory.RecordResponse, error) {
	if len(req.Batch) > 0 {
		// #53: Pre-validate all items up front and execute the entire batch in
		// one SQLite transaction so a failure mid-batch rolls back cleanly.
		for i, item := range req.Batch {
			if err := validateRecordItem(item); err != nil {
				return memory.RecordResponse{}, fmt.Errorf("batch item %d: %w", i, err)
			}
		}
		tx, err := e.handles.RW.BeginTx(ctx, nil)
		if err != nil {
			return memory.RecordResponse{}, err
		}
		defer func() { _ = tx.Rollback() }()

		results := make([]memory.RecordResult, 0, len(req.Batch))
		for i, item := range req.Batch {
			res, err := e.recordOneTx(ctx, tx, item)
			if err != nil {
				return memory.RecordResponse{}, fmt.Errorf("batch item %d: %w", i, err)
			}
			results = append(results, memory.RecordResult{
				Status:     res.Status,
				Action:     res.Action,
				MemoryID:   res.MemoryID,
				Memory:     res.Memory,
				Candidates: res.Candidates,
				Meta:       res.Meta,
			})
		}
		if err := tx.Commit(); err != nil {
			return memory.RecordResponse{}, err
		}
		for i := range results {
			if results[i].MemoryID != "" && results[i].Memory == nil {
				results[i].Memory, _ = e.getMemoryByID(ctx, results[i].MemoryID)
			}
		}
		return memory.RecordResponse{
			Status:  "batch_complete",
			Results: results,
			Meta:    e.attachConfigMeta(nil),
		}, nil
	}

	if err := validateRecordItem(req.RecordItem); err != nil {
		return memory.RecordResponse{}, err
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := e.recordOneTx(ctx, tx, req.RecordItem)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return memory.RecordResponse{}, err
	}
	if res.MemoryID != "" && res.Memory == nil {
		res.Memory, _ = e.getMemoryByID(ctx, res.MemoryID)
	}
	res.Meta = e.attachConfigMeta(res.Meta)
	return res, nil
}

func (e *CoreEngine) recordOneTx(ctx context.Context, tx *sql.Tx, item memory.RecordItem) (memory.RecordResponse, error) {
	if item.Op != "" {
		return e.recordStateOpTx(ctx, tx, item)
	}

	decision := strings.ToUpper(strings.TrimSpace(item.Decision))
	mode := strings.ToLower(strings.TrimSpace(item.Mode))
	if mode == "" {
		mode = "auto_check"
	}

	if decision == "" {
		if mode == "force" {
			decision = "ADD"
		} else {
			if strings.TrimSpace(item.Scope) == "" || strings.TrimSpace(item.Title) == "" {
				return memory.RecordResponse{}, fmt.Errorf("%w: scope and title are required for record", memory.ErrInvalidInput)
			}
			// #86: Deduplicate against the active batch transaction so two near-identical
			// auto_check items inside one batch catch each other instead of both adding.
			candidates, err := e.findSimilarMemoriesTx(ctx, tx, item.Scope, item.Title, item.Summary)
			if err != nil {
				return memory.RecordResponse{}, err
			}
			if len(candidates) > 0 {
				return memory.RecordResponse{
					Status:     "needs_decision",
					Candidates: candidates,
					Meta: map[string]any{
						"hint": "Similar active memories exist in this scope. Re-call Record with decision=ADD|REINFORCE|SUPERSEDE|NOOP and target_id if applicable.",
					},
				}, nil
			}
			decision = "ADD"
		}
	}

	switch decision {
	case "ADD":
		return e.recordAddTx(ctx, tx, item)
	case "REINFORCE":
		return e.recordReinforceTx(ctx, tx, item)
	case "SUPERSEDE":
		return e.recordSupersedeTx(ctx, tx, item)
	case "NOOP":
		if err := e.logAudit(ctx, tx, "memory.noop", "memory", item.TargetID, item.Actor, nil, map[string]any{
			"scope":  item.Scope,
			"title":  item.Title,
			"reason": item.Reason,
		}); err != nil {
			return memory.RecordResponse{}, err
		}
		return memory.RecordResponse{Status: "noop", Action: "NOOP"}, nil
	default:
		return memory.RecordResponse{}, fmt.Errorf("invalid decision %q (expected ADD, REINFORCE, SUPERSEDE, or NOOP)", item.Decision)
	}
}

func (e *CoreEngine) findSimilarMemoriesTx(ctx context.Context, tx *sql.Tx, scope, title, summary string) ([]memory.MemoryCard, error) {
	normTitle := strings.ToLower(strings.TrimSpace(title))
	needle := title + " " + summary
	var matches []memory.MemoryCard
	seen := make(map[string]bool)

	// 1. Scan active/candidate memories in this exact scope inside tx (sees both
	//    committed rows and items added earlier in the same batch transaction, #86).
	rows, err := tx.QueryContext(ctx, `
		SELECT `+memorySelectCols+`
		FROM memories m
		WHERE m.scope = ? AND m.status IN ('active', 'candidate')
		ORDER BY m.created_at DESC, m.id DESC
		LIMIT 500`, scope)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		c, serr := scanMemoryRow(rows, false)
		if serr != nil {
			rows.Close()
			return nil, serr
		}
		sameTitle := strings.ToLower(strings.TrimSpace(c.Title)) == normTitle
		sim := jaccardSimilarity(needle, c.Title+" "+c.Summary)
		if sameTitle || sim >= 0.45 {
			c.Score = math.Max(sim, 0.5)
			matches = append(matches, c)
			seen[c.ID] = true
			if len(matches) >= 3 {
				break
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matches) >= 3 {
		return matches, nil
	}

	// 2. Supplement with FTS/trigram recall for large scopes (>500 rows),
	//    confirming each hit is still active/candidate in tx.
	query := strings.TrimSpace(needle)
	res, err := e.recallMemories(ctx, memory.RecallRequest{
		Scope: scope,
		Query: query,
		Limit: 10,
	}, 10)
	if err != nil {
		return matches, nil
	}
	for _, c := range res {
		if c.Scope != scope || seen[c.ID] {
			continue
		}
		cur, cerr := e.getMemoryByIDTx(ctx, tx, c.ID)
		if cerr != nil || cur == nil || (cur.Status != "active" && cur.Status != "candidate") {
			continue
		}
		sameTitle := strings.ToLower(strings.TrimSpace(c.Title)) == normTitle
		sim := jaccardSimilarity(needle, c.Title+" "+c.Summary)
		if sameTitle || sim >= 0.45 {
			c.Score = math.Max(sim, c.Score)
			matches = append(matches, c)
			seen[c.ID] = true
			if len(matches) >= 3 {
				break
			}
		}
	}
	return matches, nil
}

func (e *CoreEngine) recordAddTx(ctx context.Context, tx *sql.Tx, item memory.RecordItem) (memory.RecordResponse, error) {
	if strings.TrimSpace(item.Scope) == "" {
		return memory.RecordResponse{}, fmt.Errorf("scope is required for ADD")
	}
	if strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Summary) == "" {
		return memory.RecordResponse{}, fmt.Errorf("title and summary are required for ADD")
	}
	expiresNorm, err := normalizeExpiresAt(item.ExpiresAt)
	if err != nil {
		return memory.RecordResponse{}, err
	}

	memType := item.MemoryType
	if memType == "" {
		memType = "episodic"
	}
	status := item.Status
	if status == "" {
		status = "active"
	}
	conf := 0.7
	if item.Confidence != nil {
		conf = clampConfidence(*item.Confidence)
	}
	pinnedInt := 0
	if item.Pinned != nil && *item.Pinned {
		pinnedInt = 1
	}

	nowStr := e.nowRFC3339()
	id := e.newID("mem")
	tagsJSON := marshalJSONString(item.Tags, "[]")
	entitiesJSON := marshalJSONString(item.Entities, "[]")
	payloadJSON := marshalJSONString(item.Payload, "{}")

	var sourceIDArg any
	if item.SourceID != "" {
		sourceIDArg = item.SourceID
	}
	var expiresArg any
	if expiresNorm != "" {
		expiresArg = expiresNorm
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO memories (
			id, scope, source_id, memory_type, title, summary,
			tags_json, entities_json, payload_jsonb, status, pinned,
			confidence, hit_count, override_count, valid_from, source_ref,
			created_at, updated_at, last_used_at, expires_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, jsonb(?), ?, ?,
			?, 1, 0, ?, ?,
			?, ?, ?, ?
		)`,
		id, item.Scope, sourceIDArg, memType, item.Title, item.Summary,
		tagsJSON, entitiesJSON, payloadJSON, status, pinnedInt,
		conf, nowStr, item.SourceRef,
		nowStr, nowStr, nowStr, expiresArg,
	)
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("insert memory: %w", err)
	}

	if item.OverrideTargetID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories SET override_count = override_count + 1, updated_at = ? WHERE id = ?`,
			nowStr, item.OverrideTargetID,
		); err != nil {
			return memory.RecordResponse{}, fmt.Errorf("increment override_count: %w", err)
		}
	}

	if err := e.logAudit(ctx, tx, "memory.add", "memory", id, item.Actor, nil, map[string]any{
		"scope":       item.Scope,
		"memory_type": memType,
		"title":       item.Title,
		"status":      status,
		"pinned":      pinnedInt == 1,
	}); err != nil {
		return memory.RecordResponse{}, err
	}

	return memory.RecordResponse{
		Status:   "applied",
		Action:   "ADD",
		MemoryID: id,
	}, nil
}

func (e *CoreEngine) recordReinforceTx(ctx context.Context, tx *sql.Tx, item memory.RecordItem) (memory.RecordResponse, error) {
	if item.TargetID == "" {
		return memory.RecordResponse{}, fmt.Errorf("target_id is required for REINFORCE")
	}

	nowStr := e.nowRFC3339()
	candidatePromoteHits := e.cfg.Lifecycle.CandidatePromoteHits
	if candidatePromoteHits <= 0 {
		candidatePromoteHits = 2
	}

	// #49: Atomic SQL increment guarded by status IN ('active', 'candidate') so
	// concurrent reinforces never lose increments and archived/superseded rows fail.
	var res sql.Result
	var err error
	if item.Confidence != nil {
		res, err = tx.ExecContext(ctx, `
			UPDATE memories
			SET hit_count = hit_count + 1,
			    confidence = ?,
			    status = CASE WHEN status = 'candidate' AND hit_count + 1 >= ? THEN 'active' ELSE status END,
			    last_used_at = ?, updated_at = ?
			WHERE id = ? AND status IN ('active', 'candidate')`,
			clampConfidence(*item.Confidence), candidatePromoteHits, nowStr, nowStr, item.TargetID,
		)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE memories
			SET hit_count = hit_count + 1,
			    confidence = MIN(1.0, confidence + 0.05),
			    status = CASE WHEN status = 'candidate' AND hit_count + 1 >= ? THEN 'active' ELSE status END,
			    last_used_at = ?, updated_at = ?
			WHERE id = ? AND status IN ('active', 'candidate')`,
			candidatePromoteHits, nowStr, nowStr, item.TargetID,
		)
	}
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("reinforce memory: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var curStatus string
		if qerr := tx.QueryRowContext(ctx, `SELECT status FROM memories WHERE id = ?`, item.TargetID).Scan(&curStatus); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return memory.RecordResponse{}, fmt.Errorf("%w: memory %q not found", memory.ErrNotFound, item.TargetID)
			}
			return memory.RecordResponse{}, qerr
		}
		return memory.RecordResponse{}, fmt.Errorf("%w: cannot reinforce memory %q with status %q (expected active or candidate)", memory.ErrConflict, item.TargetID, curStatus)
	}

	var newHits int
	var newConf float64
	var newStatus string
	_ = tx.QueryRowContext(ctx, `SELECT hit_count, confidence, status FROM memories WHERE id = ?`, item.TargetID).Scan(&newHits, &newConf, &newStatus)

	if err := e.logAudit(ctx, tx, "memory.reinforce", "memory", item.TargetID, item.Actor,
		nil,
		map[string]any{"hit_count": newHits, "confidence": newConf, "status": newStatus},
	); err != nil {
		return memory.RecordResponse{}, err
	}

	return memory.RecordResponse{
		Status:   "applied",
		Action:   "REINFORCE",
		MemoryID: item.TargetID,
	}, nil
}

func (e *CoreEngine) recordSupersedeTx(ctx context.Context, tx *sql.Tx, item memory.RecordItem) (memory.RecordResponse, error) {
	// #125: Collect primary TargetID plus any extra SupersedeIDs so duplicate
	// pairs can be merged & superseded atomically in a single transaction.
	var supersedeIDs []string
	seenID := make(map[string]bool)
	addID := func(id string) {
		s := strings.TrimSpace(id)
		if s == "" || seenID[s] {
			return
		}
		seenID[s] = true
		supersedeIDs = append(supersedeIDs, s)
	}
	addID(item.TargetID)
	for _, id := range item.SupersedeIDs {
		addID(id)
	}
	if len(supersedeIDs) == 0 {
		return memory.RecordResponse{}, fmt.Errorf("%w: target_id (or supersede_ids) is required for SUPERSEDE", memory.ErrInvalidInput)
	}
	primaryID := supersedeIDs[0]
	if item.Summary == "" {
		return memory.RecordResponse{}, fmt.Errorf("%w: summary is required for SUPERSEDE", memory.ErrInvalidInput)
	}
	expiresNorm, err := normalizeExpiresAt(item.ExpiresAt)
	if err != nil {
		return memory.RecordResponse{}, err
	}

	oldMem, err := e.getMemoryByIDTx(ctx, tx, primaryID)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if oldMem == nil {
		return memory.RecordResponse{}, fmt.Errorf("%w: memory %q not found", memory.ErrNotFound, primaryID)
	}
	if oldMem.Status != "active" && oldMem.Status != "candidate" {
		return memory.RecordResponse{}, fmt.Errorf("%w: cannot SUPERSEDE memory %q with status %q (superseded_by=%q)", memory.ErrConflict, primaryID, oldMem.Status, oldMem.SupersededBy)
	}
	// Validate every extra ID in supersedeIDs before inserting replacement,
	// tracking whether any merged memory was pinned (#151).
	anyPinned := oldMem.Pinned
	for _, extraID := range supersedeIDs[1:] {
		m, merr := e.getMemoryByIDTx(ctx, tx, extraID)
		if merr != nil {
			return memory.RecordResponse{}, merr
		}
		if m == nil {
			return memory.RecordResponse{}, fmt.Errorf("%w: memory %q in supersede_ids not found", memory.ErrNotFound, extraID)
		}
		if m.Status != "active" && m.Status != "candidate" {
			return memory.RecordResponse{}, fmt.Errorf("%w: cannot SUPERSEDE memory %q with status %q (superseded_by=%q)", memory.ErrConflict, extraID, m.Status, m.SupersededBy)
		}
		if m.Pinned {
			anyPinned = true
		}
	}

	scope := item.Scope
	if scope == "" {
		scope = oldMem.Scope
	}
	memType := item.MemoryType
	if memType == "" {
		memType = oldMem.MemoryType
	}
	title := item.Title
	if title == "" {
		title = oldMem.Title
	}
	summary := item.Summary

	conf := oldMem.Confidence
	if item.Confidence != nil {
		conf = clampConfidence(*item.Confidence)
	}
	pinnedInt := 0
	if item.Pinned != nil {
		if *item.Pinned {
			pinnedInt = 1
		}
	} else if anyPinned {
		pinnedInt = 1
	}

	tags := item.Tags
	if len(tags) == 0 {
		tags = oldMem.Tags
	}
	entities := item.Entities
	if len(entities) == 0 {
		entities = oldMem.Entities
	}
	payload := item.Payload
	if payload == nil {
		payload = oldMem.Payload
	}
	sourceID := item.SourceID
	if sourceID == "" {
		sourceID = oldMem.SourceID
	}

	nowStr := e.nowRFC3339()
	newID := e.newID("mem")

	var sourceIDArg any
	if sourceID != "" {
		sourceIDArg = sourceID
	}
	var expiresArg any
	if expiresNorm != "" {
		expiresArg = expiresNorm
	}

	// Insert new replacement row first so superseded_by FK is satisfied.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO memories (
			id, scope, source_id, memory_type, title, summary,
			tags_json, entities_json, payload_jsonb, status, pinned,
			confidence, hit_count, override_count, valid_from, source_ref,
			created_at, updated_at, last_used_at, expires_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, jsonb(?), 'active', ?,
			?, 1, 0, ?, ?,
			?, ?, ?, ?
		)`,
		newID, scope, sourceIDArg, memType, title, summary,
		marshalJSONString(tags, "[]"), marshalJSONString(entities, "[]"), marshalJSONString(payload, "{}"), pinnedInt,
		conf, nowStr, item.SourceRef,
		nowStr, nowStr, nowStr, expiresArg,
	)
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("insert superseding memory: %w", err)
	}

	// #50 + #125: Mark primary target and all extra SupersedeIDs as superseded
	// inside the same tx, guarding each with status IN ('active', 'candidate').
	overrideBumped := false
	for _, sid := range supersedeIDs {
		bumpOverride := 0
		if item.OverrideTargetID == sid {
			bumpOverride = 1
			overrideBumped = true
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE memories
			SET status = 'superseded', valid_until = ?, superseded_by = ?, override_count = override_count + ?, updated_at = ?
			WHERE id = ? AND status IN ('active', 'candidate')`,
			nowStr, newID, bumpOverride, nowStr, sid,
		)
		if err != nil {
			return memory.RecordResponse{}, fmt.Errorf("mark superseded memory %q: %w", sid, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var curStatus, curSup string
			_ = tx.QueryRowContext(ctx, `SELECT status, COALESCE(superseded_by, '') FROM memories WHERE id = ?`, sid).Scan(&curStatus, &curSup)
			return memory.RecordResponse{}, fmt.Errorf("%w: memory %q is already %q (superseded_by=%q)", memory.ErrConflict, sid, curStatus, curSup)
		}
	}

	if item.OverrideTargetID != "" && !overrideBumped {
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories SET override_count = override_count + 1, updated_at = ? WHERE id = ?`,
			nowStr, item.OverrideTargetID,
		); err != nil {
			return memory.RecordResponse{}, err
		}
	}

	if err := e.logAudit(ctx, tx, "memory.supersede", "memory", primaryID, item.Actor,
		map[string]any{"status": oldMem.Status, "title": oldMem.Title, "superseded_ids": supersedeIDs},
		map[string]any{"status": "superseded", "superseded_by": newID, "reason": item.Reason},
	); err != nil {
		return memory.RecordResponse{}, err
	}

	return memory.RecordResponse{
		Status:   "applied",
		Action:   "SUPERSEDE",
		MemoryID: newID,
		Meta: map[string]any{
			"superseded_id":  primaryID,
			"superseded_ids": supersedeIDs,
		},
	}, nil
}

func (e *CoreEngine) recordStateOpTx(ctx context.Context, tx *sql.Tx, item memory.RecordItem) (memory.RecordResponse, error) {
	op := strings.ToLower(strings.TrimSpace(item.Op))
	targetID := item.TargetID
	if targetID == "" && op == "override" {
		targetID = item.OverrideTargetID
	}
	if targetID == "" {
		return memory.RecordResponse{}, fmt.Errorf("%w: target_id is required for op %q", memory.ErrInvalidInput, op)
	}

	before, err := e.getMemoryByIDTx(ctx, tx, targetID)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if before == nil {
		return memory.RecordResponse{}, fmt.Errorf("%w: memory %q not found", memory.ErrNotFound, targetID)
	}

	nowStr := e.nowRFC3339()

	switch op {
	case "override":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET override_count = override_count + 1, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "pin":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET pinned = 1, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "unpin":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET pinned = 0, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "archive":
		var res sql.Result
		res, err = tx.ExecContext(ctx, `UPDATE memories SET status = 'archived', updated_at = ? WHERE id = ? AND status IN ('active', 'candidate')`, nowStr, targetID)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				return memory.RecordResponse{}, fmt.Errorf("%w: cannot archive memory %q with status %q", memory.ErrConflict, targetID, before.Status)
			}
		}
	case "restore":
		// #50: Only archived memories may be restored; superseded memories stay immutable.
		var res sql.Result
		res, err = tx.ExecContext(ctx, `UPDATE memories SET status = 'active', last_used_at = ?, updated_at = ? WHERE id = ? AND status = 'archived'`, nowStr, nowStr, targetID)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				return memory.RecordResponse{}, fmt.Errorf("%w: cannot restore memory %q from status %q (only archived memories can be restored)", memory.ErrConflict, targetID, before.Status)
			}
		}
	default:
		return memory.RecordResponse{}, fmt.Errorf("%w: unsupported op %q (expected override, pin, unpin, archive, or restore)", memory.ErrInvalidInput, op)
	}
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("apply op %q: %w", op, err)
	}

	if err := e.logAudit(ctx, tx, "memory."+op, "memory", targetID, item.Actor,
		map[string]any{"status": before.Status, "pinned": before.Pinned, "override_count": before.OverrideCount},
		map[string]any{"op": op, "reason": item.Reason},
	); err != nil {
		return memory.RecordResponse{}, err
	}

	return memory.RecordResponse{
		Status:   "applied",
		Action:   strings.ToUpper(op),
		MemoryID: targetID,
	}, nil
}

func (e *CoreEngine) getMemoryByIDTx(ctx context.Context, tx *sql.Tx, id string) (*memory.MemoryCard, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+memorySelectCols+` FROM memories m WHERE m.id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	card, err := scanMemoryRow(rows, true)
	if err != nil {
		return nil, err
	}
	return &card, nil
}

func (e *CoreEngine) getMemoryByID(ctx context.Context, id string) (*memory.MemoryCard, error) {
	rows, err := e.handles.RO.QueryContext(ctx, `SELECT `+memorySelectCols+` FROM memories m WHERE m.id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	card, err := scanMemoryRow(rows, true)
	if err != nil {
		return nil, err
	}
	return &card, nil
}

func clampConfidence(c float64) float64 {
	if c < 0 {
		return 0
	}
	if c > 1 {
		return 1
	}
	return c
}

var _ = sql.ErrNoRows
