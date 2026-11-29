package engine

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Record implements memory.Engine.Record: 4-way memory admission, state
// mutations (override/pin/unpin/archive/restore), and batch writes.
func (e *CoreEngine) Record(ctx context.Context, req memory.RecordRequest) (memory.RecordResponse, error) {
	if len(req.Batch) > 0 {
		results := make([]memory.RecordResult, 0, len(req.Batch))
		for i, item := range req.Batch {
			res, err := e.recordOne(ctx, item)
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
		return memory.RecordResponse{
			Status:  "batch_complete",
			Results: results,
		}, nil
	}
	return e.recordOne(ctx, req.RecordItem)
}

func (e *CoreEngine) recordOne(ctx context.Context, item memory.RecordItem) (memory.RecordResponse, error) {
	if item.Op != "" {
		return e.recordStateOp(ctx, item)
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
				return memory.RecordResponse{}, fmt.Errorf("scope and title are required for record")
			}
			candidates, err := e.findSimilarMemories(ctx, item.Scope, item.Title, item.Summary)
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
		return e.recordAdd(ctx, item)
	case "REINFORCE":
		return e.recordReinforce(ctx, item)
	case "SUPERSEDE":
		return e.recordSupersede(ctx, item)
	case "NOOP":
		_ = e.logAudit(ctx, e.handles.RW, "memory.noop", "memory", item.TargetID, item.Actor, nil, map[string]any{
			"scope":  item.Scope,
			"title":  item.Title,
			"reason": item.Reason,
		})
		return memory.RecordResponse{Status: "noop", Action: "NOOP"}, nil
	default:
		return memory.RecordResponse{}, fmt.Errorf("invalid decision %q (expected ADD, REINFORCE, SUPERSEDE, or NOOP)", item.Decision)
	}
}

func (e *CoreEngine) findSimilarMemories(ctx context.Context, scope, title, summary string) ([]memory.MemoryCard, error) {
	query := strings.TrimSpace(title + " " + summary)
	res, err := e.recallMemories(ctx, memory.RecallRequest{
		Scope: scope,
		Query: query,
		Limit: 10,
	}, 10)
	if err != nil {
		return nil, err
	}

	normTitle := strings.ToLower(strings.TrimSpace(title))
	var matches []memory.MemoryCard
	for _, c := range res {
		if c.Scope != scope {
			continue
		}
		sameTitle := strings.ToLower(strings.TrimSpace(c.Title)) == normTitle
		sim := jaccardSimilarity(title+" "+summary, c.Title+" "+c.Summary)
		if sameTitle || sim >= 0.45 {
			c.Score = math.Max(sim, c.Score)
			matches = append(matches, c)
			if len(matches) >= 3 {
				break
			}
		}
	}
	return matches, nil
}

func (e *CoreEngine) recordAdd(ctx context.Context, item memory.RecordItem) (memory.RecordResponse, error) {
	if strings.TrimSpace(item.Scope) == "" {
		return memory.RecordResponse{}, fmt.Errorf("scope is required for ADD")
	}
	if strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Summary) == "" {
		return memory.RecordResponse{}, fmt.Errorf("title and summary are required for ADD")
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
	if item.ExpiresAt != "" {
		expiresArg = item.ExpiresAt
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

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

	if err := tx.Commit(); err != nil {
		return memory.RecordResponse{}, err
	}

	card, _ := e.getMemoryByID(ctx, id)
	return memory.RecordResponse{
		Status:   "applied",
		Action:   "ADD",
		MemoryID: id,
		Memory:   card,
	}, nil
}

func (e *CoreEngine) recordReinforce(ctx context.Context, item memory.RecordItem) (memory.RecordResponse, error) {
	if item.TargetID == "" {
		return memory.RecordResponse{}, fmt.Errorf("target_id is required for REINFORCE")
	}
	before, err := e.getMemoryByID(ctx, item.TargetID)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if before == nil {
		return memory.RecordResponse{}, fmt.Errorf("memory %q not found", item.TargetID)
	}

	nowStr := e.nowRFC3339()
	newHits := before.HitCount + 1
	newConf := math.Min(1.0, before.Confidence+0.05)
	if item.Confidence != nil {
		newConf = clampConfidence(*item.Confidence)
	}
	newStatus := before.Status
	if newStatus == "candidate" && newHits >= 2 {
		newStatus = "active"
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		UPDATE memories
		SET hit_count = ?, confidence = ?, status = ?, last_used_at = ?, updated_at = ?
		WHERE id = ?`,
		newHits, newConf, newStatus, nowStr, nowStr, item.TargetID,
	)
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("reinforce memory: %w", err)
	}

	if err := e.logAudit(ctx, tx, "memory.reinforce", "memory", item.TargetID, item.Actor,
		map[string]any{"hit_count": before.HitCount, "confidence": before.Confidence, "status": before.Status},
		map[string]any{"hit_count": newHits, "confidence": newConf, "status": newStatus},
	); err != nil {
		return memory.RecordResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.RecordResponse{}, err
	}

	after, _ := e.getMemoryByID(ctx, item.TargetID)
	return memory.RecordResponse{
		Status:   "applied",
		Action:   "REINFORCE",
		MemoryID: item.TargetID,
		Memory:   after,
	}, nil
}

func (e *CoreEngine) recordSupersede(ctx context.Context, item memory.RecordItem) (memory.RecordResponse, error) {
	if item.TargetID == "" {
		return memory.RecordResponse{}, fmt.Errorf("target_id is required for SUPERSEDE")
	}
	oldMem, err := e.getMemoryByID(ctx, item.TargetID)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if oldMem == nil {
		return memory.RecordResponse{}, fmt.Errorf("memory %q not found", item.TargetID)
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
	if summary == "" {
		return memory.RecordResponse{}, fmt.Errorf("summary is required for SUPERSEDE")
	}

	conf := oldMem.Confidence
	if item.Confidence != nil {
		conf = clampConfidence(*item.Confidence)
	}
	pinnedInt := 0
	if item.Pinned != nil {
		if *item.Pinned {
			pinnedInt = 1
		}
	} else if oldMem.Pinned {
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
	if item.ExpiresAt != "" {
		expiresArg = item.ExpiresAt
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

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

	bumpOverride := 0
	if item.OverrideTargetID == item.TargetID {
		bumpOverride = 1
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE memories
		SET status = 'superseded', valid_until = ?, superseded_by = ?, override_count = override_count + ?, updated_at = ?
		WHERE id = ?`,
		nowStr, newID, bumpOverride, nowStr, item.TargetID,
	)
	if err != nil {
		return memory.RecordResponse{}, fmt.Errorf("mark superseded memory: %w", err)
	}

	if item.OverrideTargetID != "" && item.OverrideTargetID != item.TargetID {
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories SET override_count = override_count + 1, updated_at = ? WHERE id = ?`,
			nowStr, item.OverrideTargetID,
		); err != nil {
			return memory.RecordResponse{}, err
		}
	}

	if err := e.logAudit(ctx, tx, "memory.supersede", "memory", item.TargetID, item.Actor,
		map[string]any{"status": oldMem.Status, "title": oldMem.Title},
		map[string]any{"status": "superseded", "superseded_by": newID, "reason": item.Reason},
	); err != nil {
		return memory.RecordResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.RecordResponse{}, err
	}

	card, _ := e.getMemoryByID(ctx, newID)
	return memory.RecordResponse{
		Status:   "applied",
		Action:   "SUPERSEDE",
		MemoryID: newID,
		Memory:   card,
		Meta: map[string]any{
			"superseded_id": item.TargetID,
		},
	}, nil
}

func (e *CoreEngine) recordStateOp(ctx context.Context, item memory.RecordItem) (memory.RecordResponse, error) {
	op := strings.ToLower(strings.TrimSpace(item.Op))
	targetID := item.TargetID
	if targetID == "" && op == "override" {
		targetID = item.OverrideTargetID
	}
	if targetID == "" {
		return memory.RecordResponse{}, fmt.Errorf("target_id is required for op %q", op)
	}

	before, err := e.getMemoryByID(ctx, targetID)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	if before == nil {
		return memory.RecordResponse{}, fmt.Errorf("memory %q not found", targetID)
	}

	nowStr := e.nowRFC3339()
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.RecordResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	switch op {
	case "override":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET override_count = override_count + 1, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "pin":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET pinned = 1, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "unpin":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET pinned = 0, updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "archive":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET status = 'archived', updated_at = ? WHERE id = ?`, nowStr, targetID)
	case "restore":
		_, err = tx.ExecContext(ctx, `UPDATE memories SET status = 'active', last_used_at = ?, updated_at = ? WHERE id = ?`, nowStr, nowStr, targetID)
	default:
		return memory.RecordResponse{}, fmt.Errorf("unsupported op %q (expected override, pin, unpin, archive, or restore)", op)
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

	if err := tx.Commit(); err != nil {
		return memory.RecordResponse{}, err
	}

	after, _ := e.getMemoryByID(ctx, targetID)
	return memory.RecordResponse{
		Status:   "applied",
		Action:   strings.ToUpper(op),
		MemoryID: targetID,
		Memory:   after,
	}, nil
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
