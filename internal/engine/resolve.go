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

// ErrMarkdownWriteBack indicates the live disk+DB commit succeeded, but
// persisting the updated proposal status to Markdown failed (#36).
var ErrMarkdownWriteBack = errors.New("markdown write-back failed after commit")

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

	// Serialize single-proposal state transitions against concurrent curator/revert/SUPERSEDE runs (#22).
	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ResolveResponse{}, fmt.Errorf("acquire resolve lock: %w", err)
	}
	defer func() { _ = unlock() }()

	// #31: Refresh this proposal from Markdown under the lock so approve/reject
	// never acts on a stale local DB revision when disk has a newer SUPERSEDE.
	if !req.SkipSync {
		if err := e.syncSingleProposalFromDisk(ctx, req.ProposalID); err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("sync proposal %q from markdown: %w", req.ProposalID, err)
		}
	}

	prop, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	allowApprovedApply := decision == "approve" && req.ApplyWrite &&
		(prop.Kind == "promote_to_target" || prop.Kind == "file_patch")
	if prop.Status != "pending" && prop.Status != "contested" && !(allowApprovedApply && prop.Status == "approved") {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q is already %q", prop.ProposalID, prop.Status)
	}
	if decision == "approve" {
		if malMsg, ok := stringField(prop.Payload, "_malformed_source"); ok && malMsg != "" {
			return memory.ResolveResponse{}, fmt.Errorf("refusing to approve proposal %q: malformed source (%s)", prop.ProposalID, malMsg)
		}
	}

	actor := req.Actor
	if actor == "" {
		actor = "guardian"
	}
	nowStr := e.nowRFC3339()

	// Opus B3: Code-enforced Tier 2 hard wall — a guardian actor is strictly
	// forbidden from passing allow_protected / --allow-protected.
	if decision == "approve" && req.AllowProtected && isGuardianActor(actor) {
		_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, actor,
			map[string]any{"status": prop.Status, "target_ref": prop.TargetRef},
			map[string]any{"reason": "guardian actor forbidden from allow_protected"},
		)
		return memory.ResolveResponse{}, fmt.Errorf("refusing allow_protected for guardian actor %q: Tier 2 protected/human_only paths require human approval", actor)
	}

	if decision == "reject" {
		res, err := e.handles.RW.ExecContext(ctx, `
			UPDATE proposals SET status = 'rejected', resolved_at = ?, resolved_by = ?, resolution_note = ?
			WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
			nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
		}
		_ = e.logAudit(ctx, e.handles.RW, "proposal.reject", "proposal", prop.ProposalID, actor,
			map[string]any{"status": prop.Status, "patch_rev": prop.PatchRev},
			map[string]any{"status": "rejected", "reason": req.Reason},
		)
		updated, err := e.getProposalByID(ctx, prop.ProposalID)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if _, merr := e.writeProposalMarkdown(updated); merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("write rejected status to proposal markdown: %w", merr)
		}
		return memory.ResolveResponse{
			Status:   "rejected",
			Proposal: &updated,
			Meta:     e.attachConfigMeta(nil),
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

	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	// P0-a + symlink defense: Hard-refuse writes to any path excluded by
	// root.ExcludePaths (lexical OR symlink-resolved), Sidera's own control plane,
	// or any symlink component on guardian roots.
	blockPolicy := isGuardianActor(actor) || !req.AllowProtected
	rejectSymlink := root.PromotionPolicy == "guardian"
	if xerr := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, blockPolicy, rejectSymlink); xerr != nil {
		_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_excluded", "proposal", prop.ProposalID, actor,
			map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "has_symlink": hasSymlink},
			map[string]any{"reason": xerr.Error()},
		)
		return memory.ResolveResponse{}, xerr
	}

	// Read current target bytes up front so quorum policy checks (including
	// hunkless delete line counting #29) and apply share a consistent view.
	curBytes, rerr := os.ReadFile(confined)
	existed := rerr == nil
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return memory.ResolveResponse{}, fmt.Errorf("read target file: %w", rerr)
	}

	rawPatch, hasPatch := stringField(prop.Payload, "patch")
	hasPatch = hasPatch && strings.TrimSpace(rawPatch) != ""
	var pd *ParsedDiff
	effectiveKind := strings.ToLower(strings.TrimSpace(prop.ChangeKind))

	if hasPatch {
		parsed, perr := ParseUnifiedDiff(rawPatch)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("parse unified diff: %w", perr)
		}
		if verr := ValidateDiffTargetPath(parsed, relPath); verr != nil {
			return memory.ResolveResponse{}, verr
		}
		ek, merr := EffectiveChangeKind(parsed, prop.ChangeKind)
		if merr != nil {
			return memory.ResolveResponse{}, merr
		}
		pd = parsed
		effectiveKind = ek
	} else if effectiveKind == "delete" {
		pd = &ParsedDiff{IsDelete: true}
	}

	// On guardian roots, prevent self-approval (Opus #13): an actor cannot approve
	// its own proposal, and a guardian actor cannot approve proposals authored by guardian*.
	if root.PromotionPolicy == "guardian" && prop.CreatedBy != "" {
		if strings.EqualFold(strings.TrimSpace(prop.CreatedBy), strings.TrimSpace(actor)) ||
			(isGuardianActor(prop.CreatedBy) && isGuardianActor(actor)) {
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_self_approval", "proposal", prop.ProposalID, actor,
				map[string]any{"created_by": prop.CreatedBy, "target_ref": prop.TargetRef},
				map[string]any{"reason": "self-approval forbidden on guardian root"},
			)
			return memory.ResolveResponse{}, fmt.Errorf("refusing self-approval on guardian root: actor %q cannot approve proposal %q authored by %q", actor, prop.ProposalID, prop.CreatedBy)
		}
	}

	// On quorum and guardian roots (or any root declaring a policy_file), enforce
	// declarative path_rules on BOTH lexical and symlink-resolved rel paths
	// (default-deny on guardian roots, P0-b), protected/human_only guard, lint, and base_sha.
	if root.PromotionPolicy == "quorum" || root.PromotionPolicy == "guardian" || root.PolicyFile != "" {
		pol, perr := LoadQuorumPolicy(root.AbsPath, root.PolicyFile)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("load policy for root %q: %w", root.RootID, perr)
		}
		defaultDeny := root.PromotionPolicy == "guardian"
		rule, rerr := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, effectiveKind, defaultDeny)
		if rerr != nil {
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_policy", "proposal", prop.ProposalID, actor,
				map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "risk_class": prop.RiskClass},
				map[string]any{"reason": rerr.Error()},
			)
			return memory.ResolveResponse{}, rerr
		}
		if (rule.Protected || rule.HumanOnly) && !req.AllowProtected {
			kindLabel := fmt.Sprintf("risk_class %q (human_only)", rule.RiskClass)
			if rule.Protected {
				kindLabel = fmt.Sprintf("protected path %q", relPath)
			}
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, actor,
				map[string]any{"target_ref": prop.TargetRef, "change_kind": effectiveKind},
				map[string]any{"reason": kindLabel},
			)
			return memory.ResolveResponse{}, fmt.Errorf("refusing to approve %s without explicit override (pass --allow-protected / allow_protected=true)", kindLabel)
		}
		if pd == nil && (root.PromotionPolicy == "quorum" || root.PromotionPolicy == "guardian") {
			return memory.ResolveResponse{}, fmt.Errorf("%s proposal %q has no unified diff patch", root.PromotionPolicy, prop.ProposalID)
		}
		if pd != nil && pd.IsDelete && strings.TrimSpace(prop.BaseSHA) == "" {
			return memory.ResolveResponse{}, fmt.Errorf("missing_base_sha: delete proposal requires base_sha")
		}
		if root.PromotionPolicy == "guardian" && existed && strings.TrimSpace(prop.BaseSHA) == "" {
			return memory.ResolveResponse{}, fmt.Errorf("missing_base_sha: modifying existing file %q on guardian root requires base_sha", relPath)
		}
		if pd != nil {
			lintPD := pd
			if pd.IsDelete && pd.RemovedLines == 0 && existed {
				lineCount := countFileLines(curBytes)
				cp := *pd
				cp.RemovedLines = lineCount
				if cp.DiffLines < lineCount {
					cp.DiffLines = lineCount
				}
				lintPD = &cp
			}
			if issues := LintPatchWithLimits(lintPD, rawPatch, rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines); len(issues) > 0 {
				return memory.ResolveResponse{}, fmt.Errorf("policy lint_failed: %s", strings.Join(issues, "; "))
			}
		}
	}

	shouldWrite := req.ApplyWrite || root.PromotionPolicy == "auto"
	if shouldWrite && root.PromotionPolicy == "guardian" && isGuardianActor(actor) && !e.cfg.Lifecycle.GuardianLiveApply {
		return memory.ResolveResponse{}, fmt.Errorf("guardian_live_apply is disabled in config; enable lifecycle.guardian_live_apply: true or omit --apply-write to approve without writing disk")
	}
	if !shouldWrite {
		tx, err := e.handles.RW.BeginTx(ctx, nil)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		defer func() { _ = tx.Rollback() }()

		res, err := tx.ExecContext(ctx, `
			UPDATE proposals SET status = 'approved', resolved_at = ?, resolved_by = ?, resolution_note = ?
			WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
			nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
		}
		var affected []string
		for _, memID := range prop.EvidenceIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
				return memory.ResolveResponse{}, err
			}
			affected = append(affected, memID)
		}
		if err := e.logAudit(ctx, tx, "proposal.approve", "proposal", prop.ProposalID, actor,
			map[string]any{"status": prop.Status, "patch_rev": prop.PatchRev},
			map[string]any{"status": "approved", "promoted_memories": affected, "allow_protected": req.AllowProtected},
		); err != nil {
			return memory.ResolveResponse{}, err
		}
		if err := tx.Commit(); err != nil {
			return memory.ResolveResponse{}, err
		}
		updated, err := e.getProposalByID(ctx, prop.ProposalID)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if _, merr := e.writeProposalMarkdown(updated); merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("write approved status to proposal markdown: %w", merr)
		}
		return memory.ResolveResponse{
			Status:      "approved",
			Proposal:    &updated,
			AffectedIDs: affected,
			Meta:        e.attachConfigMeta(nil),
		}, nil
	}

	var newBytes []byte
	var isDelete bool

	if pd != nil {
		nb, del, _, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
		if aerr != nil {
			return memory.ResolveResponse{}, aerr
		}
		newBytes = nb
		isDelete = del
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
		if errors.Is(err, ErrMarkdownWriteBack) {
			updated, _ := e.getProposalByID(ctx, prop.ProposalID)
			return memory.ResolveResponse{
				Status:      "applied_unsynced",
				Proposal:    &updated,
				WrittenPath: confined,
				SnapshotID:  snapID,
				AffectedIDs: prop.EvidenceIDs,
				Meta:        e.attachConfigMeta(map[string]any{"writeback_error": err.Error()}),
			}, nil
		}
		return memory.ResolveResponse{}, err
	}

	// Best-effort refresh of the modified/deleted target in the index so Recall reflects writes immediately.
	if isDelete {
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE root_id = ? AND rel_path = ?`, e.nowRFC3339(), root.RootID, cleanRelPath(relPath))
	} else if meta, hashHex, merr := extractFileMetadata(confined, cleanRelPath(relPath), root); merr == nil {
		ov, _ := e.loadCurationOverlay()
		rowInput := mergeTargetPrecedence(root, cleanRelPath(relPath), meta, hashHex, ov.Targets[makeTargetKey(root.RootID, relPath)], nil)
		_, _ = e.upsertTargetRow(ctx, root, rowInput)
		_, _ = e.recomputeLinksAndFamilies(ctx)
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: prop.EvidenceIDs,
		Meta:        e.attachConfigMeta(nil),
	}, nil
}

// applyPatchWithSnapshot captures a pre-write snapshot (both in SQLite and
// mirrored in proposal_store/snapshots/ when configured), writes/deletes the
// confined target atomically, updates proposal & promoted memories with a
// guarded status CAS, rolls back disk changes if the DB tx fails, and syncs
// the Markdown status back to disk.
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
	if isTerminalProposalStatus(prop.Status) {
		return "", fmt.Errorf("refusing to apply proposal %q already in terminal status %q", prop.ProposalID, prop.Status)
	}
	relPath = cleanRelPath(relPath)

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

	origMode := os.FileMode(0o644)
	if existed {
		if info, serr := os.Stat(confined); serr == nil && info.Mode().Perm() != 0 {
			origMode = info.Mode().Perm()
		}
	}

	// 1. Write immutable pre-apply snapshot mirror first (O_EXCL; never overwrites an existing mirror).
	mirrorPath, merr := e.writeSnapshotMirror(fileSnapshotDisk{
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
	if merr != nil {
		return "", fmt.Errorf("write snapshot mirror: %w", merr)
	}

	// #55: Preserve original file mode on rollback and ONLY remove mirrorPath
	// when restoring the target file actually succeeds so pre-apply bytes are never lost.
	rollbackDisk := func() {
		var restoreErr error
		if existed {
			if derr := fsutil.EnsureDir(filepath.Dir(confined), 0o755); derr != nil {
				restoreErr = derr
			} else {
				restoreErr = atomicWriteFile(confined, preBytes, origMode)
			}
		} else {
			if rerr := os.Remove(confined); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				restoreErr = rerr
			}
		}
		if restoreErr == nil && mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
	}

	// TOCTOU symlink + exclusion re-check right before writing/deleting disk.
	reConfined, reResolvedRel, reHasSymlink, reErr := confinedPathWithRel(root.AbsPath, relPath, true)
	if reErr != nil {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", reErr
	}
	if reConfined != confined {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", fmt.Errorf("refusing write: target path %q resolved differently before write (%q -> %q)", relPath, confined, reConfined)
	}
	if xerr := e.checkRootWriteExclusion(root, relPath, reResolvedRel, reConfined, reHasSymlink, isGuardianActor(actor), root.PromotionPolicy == "guardian"); xerr != nil {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", xerr
	}

	// #33: Re-check target file right before mutating disk so a concurrent external
	// edit (or accidental second writer) triggers needs_rebase instead of silent overwrite.
	latestBytes, lrerr := os.ReadFile(confined)
	latestExisted := lrerr == nil
	if lrerr != nil && !errors.Is(lrerr, os.ErrNotExist) {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", fmt.Errorf("re-read target file before write: %w", lrerr)
	}
	latestSHA := ""
	if latestExisted {
		latestSHA = sha256Hex(latestBytes)
	}
	if latestExisted != existed || latestSHA != preSHA {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", fmt.Errorf("%w: target file %q changed before write (expected pre_sha=%q, found %q)", ErrNeedsRebase, relPath, preSHA, latestSHA)
	}

	// 2. Apply filesystem change atomically.
	if isDelete {
		if err := os.Remove(confined); err != nil && !errors.Is(err, os.ErrNotExist) {
			if mirrorPath != "" {
				_ = os.Remove(mirrorPath)
			}
			return "", fmt.Errorf("remove target file: %w", err)
		}
	} else {
		if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
			if mirrorPath != "" {
				_ = os.Remove(mirrorPath)
			}
			return "", fmt.Errorf("create target parent dir: %w", err)
		}
		if err := atomicWriteFile(confined, newBytes, 0o644); err != nil {
			if mirrorPath != "" {
				_ = os.Remove(mirrorPath)
			}
			return "", fmt.Errorf("atomic write target file: %w", err)
		}
	}

	// 3. Persist snapshot + guarded proposal status CAS + evidence promotion + audit inside one tx.
	existedInt := 0
	if existed {
		existedInt = 1
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		rollbackDisk()
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		snapID, prop.ProposalID, root.RootID, relPath, existedInt, preSHA, postSHA, preBytes, nowStr,
	); err != nil {
		rollbackDisk()
		return "", fmt.Errorf("insert file_snapshot: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', snapshot_id = ?, resolved_at = ?, resolved_by = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested', 'approved')`,
		snapID, nowStr, actor, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		rollbackDisk()
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		rollbackDisk()
		return "", fmt.Errorf("proposal %q (rev %d) is no longer open or was superseded concurrently", prop.ProposalID, prop.PatchRev)
	}

	for _, memID := range prop.EvidenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
			rollbackDisk()
			return "", err
		}
	}

	if err := e.logAudit(ctx, tx, "proposal.apply", "proposal", prop.ProposalID, actor,
		map[string]any{"status": prop.Status, "pre_sha": preSHA, "existed": existed},
		map[string]any{"status": "applied", "snapshot_id": snapID, "post_sha": postSHA, "deleted": isDelete, "written_path": confined},
	); err != nil {
		rollbackDisk()
		return "", err
	}

	if err := tx.Commit(); err != nil {
		rollbackDisk()
		return "", err
	}

	// 4. Re-index target hash and persist proposal Markdown status (surfacing any write error).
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

	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return snapID, fmt.Errorf("%w: reload applied proposal %q: %v", ErrMarkdownWriteBack, prop.ProposalID, err)
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return snapID, fmt.Errorf("%w: %v", ErrMarkdownWriteBack, merr)
	}
	return snapID, nil
}

// resolveRevert performs safe one-step rollback of an applied proposal using
// its pre-write snapshot (from SQLite file_snapshots or proposal_store/snapshots/).
// Unless req.Force is set, it requires status=="applied" and current file SHA == post_sha,
// and always captures a pre-revert safety snapshot before overwriting the file.
func (e *CoreEngine) resolveRevert(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	actor := req.Actor
	if actor == "" {
		actor = "human"
	}

	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ResolveResponse{}, fmt.Errorf("acquire revert lock: %w", err)
	}
	defer func() { _ = unlock() }()

	// Sync Markdown proposal store first so reverting after a DB rebuild still
	// finds the proposal row and writes status='reverted' back to Markdown.
	if !req.SkipSync {
		if _, err := e.syncProposalsFromMarkdown(ctx, ""); err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("sync markdown proposals before revert: %w", err)
		}
	}

	prop, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, fmt.Errorf("load proposal %q for revert: %w", req.ProposalID, err)
	}
	if !req.Force && prop.Status != "applied" {
		return memory.ResolveResponse{}, fmt.Errorf("refusing to revert proposal %q with status %q (expected \"applied\"); human review required before overriding", prop.ProposalID, prop.Status)
	}

	var snapID, rootID, relPath, preSHA, postSHA string
	var existed bool
	var preContent []byte
	var existedInt int

	querySnap := func() error {
		if prop.SnapshotID != "" {
			err := e.handles.RO.QueryRowContext(ctx, `
				SELECT snapshot_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content
				FROM file_snapshots
				WHERE snapshot_id = ?`, prop.SnapshotID).Scan(
				&snapID, &rootID, &relPath, &existedInt, &preSHA, &postSHA, &preContent,
			)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		return e.handles.RO.QueryRowContext(ctx, `
			SELECT snapshot_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content
			FROM file_snapshots
			WHERE proposal_id = ?
			ORDER BY created_at ASC LIMIT 1`, req.ProposalID).Scan(
			&snapID, &rootID, &relPath, &existedInt, &preSHA, &postSHA, &preContent,
		)
	}

	err = querySnap()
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
		postSHA = mirror.PostSHA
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
	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}

	// P0-a + symlink defense: Hard-refuse writes to any path excluded by
	// root.ExcludePaths (lexical OR symlink-resolved), Sidera's own control plane,
	// or any symlink component on guardian roots.
	blockPolicy := isGuardianActor(actor) || !req.AllowProtected
	rejectSymlink := root.PromotionPolicy == "guardian"
	if xerr := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, blockPolicy, rejectSymlink); xerr != nil {
		_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_excluded", "proposal", prop.ProposalID, actor,
			map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "has_symlink": hasSymlink},
			map[string]any{"reason": xerr.Error()},
		)
		return memory.ResolveResponse{}, xerr
	}
	if hasSymlink && (root.PromotionPolicy == "quorum" || root.PolicyFile != "") {
		if pol, perr := LoadQuorumPolicy(root.AbsPath, root.PolicyFile); perr == nil {
			rule, rerr := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, "modify", root.PromotionPolicy == "guardian")
			if rerr != nil || ((rule.Protected || rule.HumanOnly) && !req.AllowProtected) {
				return memory.ResolveResponse{}, fmt.Errorf("refusing revert through symlink %q -> %q into protected/disallowed policy path", relPath, resolvedRel)
			}
		}
	}

	// Inspect current file state to verify post_sha and capture a pre-revert safety snapshot.
	curBytes, rerr := os.ReadFile(confined)
	curExisted := rerr == nil
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return memory.ResolveResponse{}, fmt.Errorf("read current target before revert: %w", rerr)
	}
	if curBytes == nil {
		curBytes = []byte{}
	}
	curSHA := ""
	if curExisted {
		curSHA = sha256Hex(curBytes)
	}
	if !req.Force && curSHA != postSHA {
		return memory.ResolveResponse{}, fmt.Errorf(
			"refusing to revert %q: target file %q diverged after apply (current_sha=%q != post_sha=%q); human review required before overriding",
			req.ProposalID, relPath, curSHA, postSHA,
		)
	}

	nowStr := e.nowRFC3339()
	preRevSnapID := e.newID("snap_prerev")
	if _, merr := e.writePreRevertSnapshotMirror(fileSnapshotDisk{
		SnapshotID:    preRevSnapID,
		ProposalID:    req.ProposalID,
		RootID:        root.RootID,
		RelPath:       relPath,
		Existed:       curExisted,
		PreSHA:        curSHA,
		PostSHA:       preSHA,
		PreContentB64: base64.StdEncoding.EncodeToString(curBytes),
		CreatedAt:     nowStr,
	}); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write pre-revert safety snapshot mirror: %w", merr)
	}

	rollbackRevertDisk := func() {
		if curExisted {
			_ = fsutil.EnsureDir(filepath.Dir(confined), 0o755)
			_ = atomicWriteFile(confined, curBytes, 0o644)
		} else {
			_ = os.Remove(confined)
		}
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

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curExistedInt := 0
	if curExisted {
		curExistedInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		preRevSnapID, req.ProposalID, root.RootID, relPath, curExistedInt, curSHA, preSHA, curBytes, nowStr,
	); err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, fmt.Errorf("insert pre-revert snapshot: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'reverted', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ?`,
		nowStr, actor, req.Reason, req.ProposalID,
	)
	if err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q not found in SQLite during revert commit", req.ProposalID)
	}
	if err := e.logAudit(ctx, tx, "proposal.revert", "proposal", req.ProposalID, actor,
		map[string]any{"snapshot_id": snapID, "pre_revert_snapshot_id": preRevSnapID, "pre_revert_sha": curSHA, "force": req.Force},
		map[string]any{"status": "reverted", "restored_existed": existed, "restored_sha": preSHA, "reason": req.Reason},
	); err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		rollbackRevertDisk()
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

	updated, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, fmt.Errorf("reload reverted proposal %q: %w", req.ProposalID, err)
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write reverted status to proposal markdown: %w", merr)
	}
	return memory.ResolveResponse{
		Status:      "reverted",
		Proposal:    &updated,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: []string{req.ProposalID},
		Meta: map[string]any{
			"pre_revert_snapshot_id": preRevSnapID,
		},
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

	newSummary, hasSummary := stringField(prop.Payload, "merged_summary")
	if strings.TrimSpace(keepID) == "" || (len(supersedeIDs) == 0 && (!hasSummary || strings.TrimSpace(newSummary) == "")) {
		return memory.ResolveResponse{}, fmt.Errorf("merge_memories proposal %q has no actionable payload (requires keep_id plus supersede_ids or merged_summary)", prop.ProposalID)
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if hasSummary && strings.TrimSpace(newSummary) != "" {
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

	propRes, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := propRes.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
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

	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write applied status to proposal markdown: %w", merr)
	}
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: supersedeIDs,
		Meta:        e.attachConfigMeta(nil),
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

	propRes, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := propRes.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_retire_source", "source", prop.TargetRef, actor, nil, map[string]any{"status": "retired"}); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write applied status to proposal markdown: %w", merr)
	}
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: []string{prop.TargetRef},
		Meta:        e.attachConfigMeta(nil),
	}, nil
}

func (e *CoreEngine) resolveFlagSuspect(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr string,
) (memory.ResolveResponse, error) {
	archive, ok := prop.Payload["archive"].(bool)
	if !ok || !archive {
		return memory.ResolveResponse{}, fmt.Errorf("flag_suspect proposal %q has no actionable payload (set payload.archive=true to archive target memory)", prop.ProposalID)
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'archived', updated_at = ? WHERE id = ?`, nowStr, prop.TargetRef)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("memory %q not found", prop.TargetRef)
	}
	affected := []string{prop.TargetRef}

	propRes, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := propRes.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
	}

	if err := e.logAudit(ctx, tx, "proposal.approve_suspect", "proposal", prop.ProposalID, actor, nil, map[string]any{"affected": affected}); err != nil {
		return memory.ResolveResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ResolveResponse{}, err
	}

	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write applied status to proposal markdown: %w", merr)
	}
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		AffectedIDs: affected,
		Meta:        e.attachConfigMeta(nil),
	}, nil
}

func (e *CoreEngine) resolveSimpleApprove(
	ctx context.Context,
	prop memory.Proposal,
	req memory.ResolveRequest,
	actor, nowStr, status string,
) (memory.ResolveResponse, error) {
	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals SET status = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		status, nowStr, actor, req.Reason, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("proposal %q (rev %d) is no longer open (concurrent update)", prop.ProposalID, prop.PatchRev)
	}
	_ = e.logAudit(ctx, e.handles.RW, "proposal.approve", "proposal", prop.ProposalID, actor, nil, map[string]any{"status": status, "reason": req.Reason})
	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("write %s status to proposal markdown: %w", status, merr)
	}
	return memory.ResolveResponse{
		Status:   status,
		Proposal: &updated,
		Meta:     e.attachConfigMeta(nil),
	}, nil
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
