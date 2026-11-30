package engine

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Resolve implements memory.Engine.Resolve: the governance execution gate
// supporting (1) Human operator, (2) Guardian background agent session within
// policy bounds, (3) Deterministic quorum settlement (mode="settle_quorum"),
// and (4) One-step snapshot rollback (decision="revert").
func (e *CoreEngine) Resolve(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "settle_quorum" {
		return e.resolveSettleQuorum(ctx, req)
	}
	if mode != "" && mode != "single" {
		return memory.ResolveResponse{}, fmt.Errorf("unsupported resolve mode %q (expected single or settle_quorum)", req.Mode)
	}

	if strings.TrimSpace(req.ProposalID) == "" {
		return memory.ResolveResponse{}, fmt.Errorf("proposal_id is required")
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	switch decision {
	case "revert":
		return e.resolveRevert(ctx, req)
	case "approve", "reject":
		// handled below
	default:
		return memory.ResolveResponse{}, fmt.Errorf("invalid decision %q (expected approve, reject, or revert)", req.Decision)
	}

	prop, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if prop.Status != "pending" && prop.Status != "contested" {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q is already %q", prop.ProposalID, prop.Status)
	}

	actor := req.Actor
	if actor == "" {
		actor = "guardian"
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
			map[string]any{"status": prop.Status},
			map[string]any{"status": "rejected", "reason": req.Reason},
		)
		updated, _ := e.getProposalByID(ctx, prop.ProposalID)
		_, _ = e.writeProposalMarkdown(updated)
		return memory.ResolveResponse{
			Status:   "rejected",
			Proposal: &updated,
		}, nil
	}

	// Decision == "approve"
	switch prop.Kind {
	case "promote_to_target", "file_patch":
		return e.resolvePromoteOrPatch(ctx, prop, req, actor, nowStr)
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

func (e *CoreEngine) resolvePromoteOrPatch(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	rootID, relPath, ok := splitTargetRef(prop)
	if !ok {
		return memory.ResolveResponse{}, fmt.Errorf("target_ref must be '<root_id>:<rel_path>', got %q", prop.TargetRef)
	}

	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if root.AccessMode == "scan_only" {
		return memory.ResolveResponse{}, fmt.Errorf("refusing to write into scan_only root %q (%s); configure a write_target or read_write root", root.RootID, root.AbsPath)
	}

	confined, err := confinedPath(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	shouldWrite := req.ApplyWrite || root.PromotionPolicy == "auto"
	if !shouldWrite {
		tx, err := e.handles.RW.BeginTx(ctx, nil)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals SET status = 'approved', resolved_at = ?, resolved_by = ?, resolution_note = ?
			WHERE proposal_id = ?`,
			nowStr, actor, req.Reason, prop.ProposalID,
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
		if err := e.logAudit(ctx, tx, "proposal.approve", "proposal", prop.ProposalID, actor,
			map[string]any{"status": prop.Status},
			map[string]any{"status": "approved", "promoted_memories": affected},
		); err != nil {
			return memory.ResolveResponse{}, err
		}
		if err := tx.Commit(); err != nil {
			return memory.ResolveResponse{}, err
		}
		updated, _ := e.getProposalByID(ctx, prop.ProposalID)
		_, _ = e.writeProposalMarkdown(updated)
		return memory.ResolveResponse{
			Status:      "approved",
			Proposal:    &updated,
			AffectedIDs: affected,
		}, nil
	}

	// Read pre-write bytes for snapshot.
	curBytes, rerr := os.ReadFile(confined)
	existed := rerr == nil
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return memory.ResolveResponse{}, fmt.Errorf("read target file: %w", rerr)
	}

	var newBytes []byte
	var isDelete bool

	if rawPatch, hasPatch := stringField(prop.Payload, "patch"); hasPatch && strings.TrimSpace(rawPatch) != "" {
		pd, perr := ParseUnifiedDiff(rawPatch)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("parse unified diff: %w", perr)
		}
		nb, del, _, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
		if aerr != nil {
			return memory.ResolveResponse{}, aerr
		}
		newBytes = nb
		isDelete = del
	} else if prop.ChangeKind == "delete" {
		isDelete = true
	} else if content, hasContent := stringField(prop.Payload, "content"); hasContent {
		newBytes = []byte(content)
	} else if appendText, hasAppend := stringField(prop.Payload, "append_text"); hasAppend {
		sep := ""
		if len(curBytes) > 0 && !strings.HasSuffix(string(curBytes), "\n") {
			sep = "\n"
		}
		newBytes = []byte(string(curBytes) + sep + appendText)
	} else {
		return memory.ResolveResponse{}, fmt.Errorf("proposal payload contains no patch, content, or append_text")
	}

	snapID, err := e.applyPatchWithSnapshot(ctx, root, prop, relPath, confined, curBytes, existed, newBytes, isDelete, actor)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: prop.EvidenceIDs,
	}, nil
}

// applyPatchWithSnapshot captures a pre-write snapshot (both in SQLite and
// mirrored in proposal_store/snapshots/ when configured), writes/deletes the
// confined target atomically, updates proposal & promoted memories, and logs audit.
func (e *CoreEngine) applyPatchWithSnapshot(
	ctx context.Context,
	root memory.RootEntry,
	prop memory.Proposal,
	relPath, confined string,
	preBytes []byte,
	existed bool,
	newBytes []byte,
	isDelete bool,
	actor string,
) (string, error) {
	nowStr := e.nowRFC3339()
	snapID := e.newID("snap")
	if preBytes == nil {
		preBytes = []byte{}
	}
	preSHA := ""
	if existed {
		preSHA = sha256Hex(preBytes)
	}
	postSHA := ""
	if !isDelete {
		postSHA = sha256Hex(newBytes)
	}

	// 1. Write snapshot mirror first so revert is possible even if DB is later rebuilt.
	_, _ = e.writeSnapshotMirror(fileSnapshotDisk{
		SnapshotID:    snapID,
		ProposalID:    prop.ProposalID,
		RootID:        root.RootID,
		RelPath:       relPath,
		Existed:       existed,
		PreSHA:        preSHA,
		PostSHA:       postSHA,
		PreContentB64: base64.StdEncoding.EncodeToString(preBytes),
		CreatedAt:     nowStr,
	})

	// 2. Apply filesystem change atomically.
	if isDelete {
		if err := os.Remove(confined); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove target file: %w", err)
		}
	} else {
		if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
			return "", fmt.Errorf("create target parent dir: %w", err)
		}
		if err := atomicWriteFile(confined, newBytes, 0o644); err != nil {
			return "", fmt.Errorf("atomic write target file: %w", err)
		}
	}

	// 3. Persist snapshot + proposal state + evidence promotion + audit inside one tx.
	existedInt := 0
	if existed {
		existedInt = 1
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		snapID, prop.ProposalID, root.RootID, relPath, existedInt, preSHA, postSHA, preBytes, nowStr,
	); err != nil {
		return "", fmt.Errorf("insert file_snapshot: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', snapshot_id = ?, resolved_at = ?, resolved_by = ?
		WHERE proposal_id = ?`,
		snapID, nowStr, actor, prop.ProposalID,
	); err != nil {
		return "", err
	}

	for _, memID := range prop.EvidenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
			return "", err
		}
	}

	if err := e.logAudit(ctx, tx, "proposal.apply", "proposal", prop.ProposalID, actor,
		map[string]any{"status": prop.Status, "pre_sha": preSHA, "existed": existed},
		map[string]any{"status": "applied", "snapshot_id": snapID, "post_sha": postSHA, "deleted": isDelete, "written_path": confined},
	); err != nil {
		return "", err
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}

	// 4. Sync proposal Markdown status and re-index target hash.
	if updated, err := e.getProposalByID(ctx, prop.ProposalID); err == nil {
		_, _ = e.writeProposalMarkdown(updated)
	}
	if isDelete {
		_, _ = e.discoverMarkMissing(ctx, memory.DiscoverRequest{
			Mode:    "mark_missing",
			RootID:  root.RootID,
			RelPath: relPath,
			Actor:   actor,
		})
	} else {
		_, _ = e.discoverUpsertTarget(ctx, memory.DiscoverRequest{
			Mode:    "upsert_target",
			RootID:  root.RootID,
			RelPath: relPath,
			Scope:   prop.Scope,
			Actor:   actor,
		})
	}
	return snapID, nil
}

// resolveRevert performs one-step rollback of an applied proposal using its
// pre-write snapshot (from SQLite file_snapshots or proposal_store/snapshots/).
func (e *CoreEngine) resolveRevert(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	actor := req.Actor
	if actor == "" {
		actor = "human"
	}

	var snapID, rootID, relPath, preSHA string
	var existed bool
	var preContent []byte

	var existedInt int
	err := e.handles.RO.QueryRowContext(ctx, `
		SELECT snapshot_id, root_id, rel_path, existed, pre_sha, pre_content
		FROM file_snapshots
		WHERE proposal_id = ?
		ORDER BY created_at DESC LIMIT 1`, req.ProposalID).Scan(
		&snapID, &rootID, &relPath, &existedInt, &preSHA, &preContent,
	)
	if err == nil {
		existed = existedInt == 1
	} else if errors.Is(err, sql.ErrNoRows) {
		// Fall back to proposal_store/snapshots/<proposal_id>.json if DB was rebuilt.
		mirror, merr := e.loadSnapshotMirror(req.ProposalID)
		if merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("load snapshot mirror: %w", merr)
		}
		if mirror == nil {
			return memory.ResolveResponse{}, fmt.Errorf("no pre-write snapshot found for proposal %q", req.ProposalID)
		}
		snapID = mirror.SnapshotID
		rootID = mirror.RootID
		relPath = mirror.RelPath
		existed = mirror.Existed
		preSHA = mirror.PreSHA
		preContent, _ = base64.StdEncoding.DecodeString(mirror.PreContentB64)
	} else {
		return memory.ResolveResponse{}, err
	}

	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if root.AccessMode == "scan_only" {
		return memory.ResolveResponse{}, fmt.Errorf("refusing to revert inside scan_only root %q", root.RootID)
	}
	confined, err := confinedPath(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	if existed {
		if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
			return memory.ResolveResponse{}, err
		}
		if err := atomicWriteFile(confined, preContent, 0o644); err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("restore snapshot bytes: %w", err)
		}
	} else {
		if err := os.Remove(confined); err != nil && !errors.Is(err, os.ErrNotExist) {
			return memory.ResolveResponse{}, fmt.Errorf("remove added file on revert: %w", err)
		}
	}

	nowStr := e.nowRFC3339()
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'reverted', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		nowStr, actor, req.Reason, req.ProposalID,
	)
	if err := e.logAudit(ctx, tx, "proposal.revert", "proposal", req.ProposalID, actor,
		map[string]any{"snapshot_id": snapID},
		map[string]any{"status": "reverted", "restored_existed": existed, "restored_sha": preSHA, "reason": req.Reason},
	); err != nil {
		return memory.ResolveResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	if existed {
		_, _ = e.discoverUpsertTarget(ctx, memory.DiscoverRequest{
			Mode:    "upsert_target",
			RootID:  root.RootID,
			RelPath: relPath,
			Actor:   actor,
		})
	} else {
		_, _ = e.discoverMarkMissing(ctx, memory.DiscoverRequest{
			Mode:    "mark_missing",
			RootID:  root.RootID,
			RelPath: relPath,
			Actor:   actor,
		})
	}

	var updatedPtr *memory.Proposal
	if updated, err := e.getProposalByID(ctx, req.ProposalID); err == nil {
		_, _ = e.writeProposalMarkdown(updated)
		updatedPtr = &updated
	}
	return memory.ResolveResponse{
		Status:      "reverted",
		Proposal:    updatedPtr,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: []string{req.ProposalID},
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
		map[string]any{"status": prop.Status},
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
