package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Resolve implements memory.Engine.Resolve: the privileged human/admin gate
// that approves or rejects pending proposals.
func (e *CoreEngine) Resolve(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	if strings.TrimSpace(req.ProposalID) == "" {
		return memory.ResolveResponse{}, fmt.Errorf("proposal_id is required")
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "approve" && decision != "reject" {
		return memory.ResolveResponse{}, fmt.Errorf("invalid decision %q (expected approve or reject)", req.Decision)
	}

	prop, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if prop.Status != "pending" {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q is already %q", prop.ProposalID, prop.Status)
	}

	actor := req.Actor
	if actor == "" {
		actor = "human"
	}
	nowStr := e.nowRFC3339()

	if decision == "reject" {
		_, err := e.handles.RW.ExecContext(ctx, `
			UPDATE proposals SET status = 'rejected', resolved_at = ?, resolved_by = ?, resolution_note = ?
			WHERE proposal_id = ?`,
			nowStr, actor, req.Reason, prop.ProposalID,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		_ = e.logAudit(ctx, e.handles.RW, "proposal.reject", "proposal", prop.ProposalID, actor,
			map[string]any{"status": "pending"},
			map[string]any{"status": "rejected", "reason": req.Reason},
		)
		updated, _ := e.getProposalByID(ctx, prop.ProposalID)
		return memory.ResolveResponse{
			Status:   "rejected",
			Proposal: &updated,
		}, nil
	}

	// Decision == "approve"
	switch prop.Kind {
	case "promote_to_target":
		return e.resolvePromoteToTarget(ctx, prop, req, actor, nowStr)
	case "merge_memories":
		return e.resolveMergeMemories(ctx, prop, req, actor, nowStr)
	case "retire_source":
		return e.resolveRetireSource(ctx, prop, req, actor, nowStr)
	case "flag_suspect":
		return e.resolveFlagSuspect(ctx, prop, req, actor, nowStr)
	case "custom":
		return e.resolveSimpleApprove(ctx, prop, req, actor, nowStr, "approved")
	default:
		return memory.ResolveResponse{}, fmt.Errorf("unsupported proposal kind %q", prop.Kind)
	}
}

func (e *CoreEngine) resolvePromoteToTarget(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	parts := strings.SplitN(prop.TargetRef, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return memory.ResolveResponse{}, fmt.Errorf("promote_to_target target_ref must be '<root_id>:<rel_path>', got %q", prop.TargetRef)
	}
	rootID, relPath := parts[0], parts[1]

	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if root.AccessMode == "scan_only" {
		return memory.ResolveResponse{}, fmt.Errorf("refusing to promote into scan_only root %q (%s); configure a write_target or read_write root", root.RootID, root.AbsPath)
	}

	confined, err := confinedPath(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	finalStatus := "approved"
	var writtenPath string

	shouldWrite := req.ApplyWrite || root.PromotionPolicy == "auto"
	if shouldWrite {
		if err := os.MkdirAll(filepath.Dir(confined), 0o755); err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("create target parent dir: %w", err)
		}
		content, hasContent := stringField(prop.Payload, "content")
		appendText, hasAppend := stringField(prop.Payload, "append_text")
		if hasContent {
			if err := os.WriteFile(confined, []byte(content), 0o644); err != nil {
				return memory.ResolveResponse{}, fmt.Errorf("write target file: %w", err)
			}
			writtenPath = confined
			finalStatus = "applied"
		} else if hasAppend {
			existing, _ := os.ReadFile(confined)
			sep := ""
			if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
				sep = "\n"
			}
			next := string(existing) + sep + appendText
			if err := os.WriteFile(confined, []byte(next), 0o644); err != nil {
				return memory.ResolveResponse{}, fmt.Errorf("append target file: %w", err)
			}
			writtenPath = confined
			finalStatus = "applied"
		}
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		finalStatus, nowStr, actor, req.Reason, prop.ProposalID,
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	var affected []string
	for _, memID := range prop.EvidenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
			return memory.ResolveResponse{}, err
		}
		affected = append(affected, memID)
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_promote", "proposal", prop.ProposalID, actor,
		map[string]any{"status": "pending"},
		map[string]any{"status": finalStatus, "written_path": writtenPath, "promoted_memories": affected},
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	// Re-index written target so content_hash stays in sync.
	if writtenPath != "" {
		_, _ = e.discoverUpsertTarget(ctx, memory.DiscoverRequest{
			Mode:    "upsert_target",
			RootID:  root.RootID,
			RelPath: relPath,
			Scope:   prop.Scope,
			Actor:   actor,
		})
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      finalStatus,
		Proposal:    &updated,
		WrittenPath: writtenPath,
		AffectedIDs: affected,
	}, nil
}

func (e *CoreEngine) resolveMergeMemories(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	keepID, ok := stringField(prop.Payload, "keep_id")
	if !ok || keepID == "" {
		keepID = prop.TargetRef
	}
	var supersedeIDs []string
	if raw, ok := prop.Payload["supersede_ids"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok && s != "" && s != keepID {
				supersedeIDs = append(supersedeIDs, s)
			}
		}
	}
	if len(supersedeIDs) == 0 {
		for _, id := range prop.EvidenceIDs {
			if id != keepID {
				supersedeIDs = append(supersedeIDs, id)
			}
		}
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if newSummary, ok := stringField(prop.Payload, "merged_summary"); ok && newSummary != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET summary = ?, updated_at = ? WHERE id = ?`, newSummary, nowStr, keepID); err != nil {
			return memory.ResolveResponse{}, err
		}
	}

	for _, sid := range supersedeIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories SET status = 'superseded', valid_until = ?, superseded_by = ?, updated_at = ?
			WHERE id = ?`,
			nowStr, keepID, nowStr, sid,
		); err != nil {
			return memory.ResolveResponse{}, err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		nowStr, actor, req.Reason, prop.ProposalID,
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_merge", "proposal", prop.ProposalID, actor,
		map[string]any{"status": "pending"},
		map[string]any{"status": "applied", "keep_id": keepID, "superseded_ids": supersedeIDs},
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: supersedeIDs,
	}, nil
}

func (e *CoreEngine) resolveRetireSource(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE source_registry SET status = 'retired', updated_at = ? WHERE source_id = ?`, nowStr, prop.TargetRef)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("source %q not found", prop.TargetRef)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		nowStr, actor, req.Reason, prop.ProposalID,
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_retire_source", "source", prop.TargetRef, actor, nil, map[string]any{"status": "retired"}); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: []string{prop.TargetRef},
	}, nil
}

func (e *CoreEngine) resolveFlagSuspect(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var affected []string
	if archive, ok := prop.Payload["archive"].(bool); ok && archive {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'archived', updated_at = ? WHERE id = ?`, nowStr, prop.TargetRef); err != nil {
			return memory.ResolveResponse{}, err
		}
		affected = append(affected, prop.TargetRef)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		nowStr, actor, req.Reason, prop.ProposalID,
	); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_suspect", "proposal", prop.ProposalID, actor, nil, map[string]any{"affected": affected}); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: affected,
	}, nil
}

func (e *CoreEngine) resolveSimpleApprove(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr, status string,
) (memory.ResolveResponse, error) {
	_, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals SET status = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		status, nowStr, actor, req.Reason, prop.ProposalID,
	)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	_ = e.logAudit(ctx, e.handles.RW, "proposal.approve", "proposal", prop.ProposalID, actor, nil, map[string]any{"status": status, "reason": req.Reason})
	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{Status: status, Proposal: &updated}, nil
}

func stringField(m map[string]any, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	v, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}
