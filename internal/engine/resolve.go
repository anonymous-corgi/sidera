package engine

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// ErrMarkdownWriteBack indicates the live disk+DB commit succeeded, but
// persisting the updated proposal status to Markdown failed (#36).
var ErrMarkdownWriteBack = errors.New("markdown write-back failed after commit")

// Resolve implements memory.Engine.Resolve: the governance execution gate
// supporting (1) Human operator, (2) Guardian background agent session within
// policy bounds, and (3) One-step snapshot rollback (decision="revert").
func (e *CoreEngine) Resolve(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "" && mode != "single" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported resolve mode %q (expected single)", memory.ErrInvalidInput, req.Mode)
	}

	if strings.TrimSpace(req.ProposalID) == "" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal_id is required", memory.ErrInvalidInput)
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	switch decision {
	case "revert":
		if req.AllowProtected {
			return memory.ResolveResponse{}, fmt.Errorf("%w: allow_protected is only valid with decision=approve", memory.ErrInvalidInput)
		}
		if decl := strings.TrimSpace(req.DeclaredReason); decl != "" && !isValidDeclaredReason(strings.ToLower(decl)) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported declared_reason %q (expected human_approved or high_confidence)", memory.ErrInvalidInput, req.DeclaredReason)
		}
		return e.resolveRevert(ctx, req)
	case "approve", "reject":
		// #101 & #132: Reject mismatched flags consistently across CLI, MCP, and HTTP.
		if req.Force {
			return memory.ResolveResponse{}, fmt.Errorf("%w: force is only valid with decision=revert", memory.ErrInvalidInput)
		}
		if req.AllowProtected && decision != "approve" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: allow_protected is only valid with decision=approve", memory.ErrInvalidInput)
		}
		if decl := strings.TrimSpace(req.DeclaredReason); decl != "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: declared_reason is only valid with decision=revert (not %q)", memory.ErrInvalidInput, decision)
		}
	default:
		return memory.ResolveResponse{}, fmt.Errorf("%w: invalid decision %q (expected approve, reject, or revert)", memory.ErrInvalidInput, req.Decision)
	}

	// Serialize live single-proposal state transitions against concurrent revert/SUPERSEDE runs (#22).
	// P2a: Keep --dry-run strictly read-only — skip file locking, DB sync writes,
	// Markdown write-backs, and audit inserts, reading an in-memory merged view instead.
	var prop memory.Proposal
	if req.DryRun {
		// #248 pt 1: Dry-run checks store availability & marker health identically to live resolve.
		if _, propDir, _, enabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
			return memory.ResolveResponse{}, serr
		} else if enabled {
			if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
				return memory.ResolveResponse{}, aerr
			}
		}
		var lerr error
		prop, lerr = e.loadProposalReadOnly(ctx, req.ProposalID, !req.SkipSync)
		if lerr != nil {
			return memory.ResolveResponse{}, lerr
		}
	} else {
		if e.handles == nil || e.handles.RW == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: engine is opened read-only", memory.ErrForbidden)
		}

		// #247 pt 2: Do NOT hold DB .lock while syncing from disk, waiting for
		// per-target locks, or writing to proposal_store. Single-proposal SQLite
		// transitions are serialized by SQLite transactions + guarded CAS WHERE
		// clauses, and file writes are serialized by cross-machine targetLock.
		// #31 + #226 + #228: Refresh this proposal from Markdown so approve/reject
		// never acts on a stale local DB revision, and ALWAYS check store
		// availability/marker health BEFORE mutating local SQLite rows.
		if !req.SkipSync {
			if err := e.syncSingleProposalFromDisk(ctx, req.ProposalID); err != nil {
				return memory.ResolveResponse{}, fmt.Errorf("sync proposal %q from markdown: %w", req.ProposalID, err)
			}
		} else if _, propDir, _, enabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
			return memory.ResolveResponse{}, serr
		} else if enabled {
			if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
				return memory.ResolveResponse{}, aerr
			}
		}

		var gerr error
		prop, gerr = e.getProposalByID(ctx, req.ProposalID)
		if gerr != nil {
			return memory.ResolveResponse{}, gerr
		}
	}
	allowApprovedApply := decision == "approve" && req.ApplyWrite &&
		(prop.Kind == "promote_to_target" || prop.Kind == "file_patch")
	// #99c / #74c: Allow rejecting an approved-but-unapplied proposal so it is never trapped.
	allowApprovedReject := decision == "reject" && prop.Status == "approved"
	if prop.Status != "pending" && prop.Status != "contested" && !(allowApprovedApply && prop.Status == "approved") && !allowApprovedReject {
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q is already %q", memory.ErrConflict, prop.ProposalID, prop.Status)
	}
	if decision == "approve" {
		if malMsg, ok := stringField(prop.Payload, "_malformed_source"); ok && malMsg != "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to approve proposal %q: malformed source (%s)", memory.ErrConflict, prop.ProposalID, malMsg)
		}
	}

	// #97: Never default missing actor to a privileged name ("guardian"/"human").
	actor := strings.TrimSpace(req.Actor)
	nowStr := e.nowRFC3339()

	// Opus B3 + #97 + #161: Code-enforced Tier 2 wall — non-human / guardian actors can
	// never pass allow_protected; configured governance.human_actors takes precedence
	// over guardian substring checks (e.g. a human named "maintenance-lead").
	if decision == "approve" && req.AllowProtected && !e.isHumanActor(actor) && (isGuardianActor(actor) || isAdapterDefaultActor(actor) || len(e.cfg.Governance.HumanActors) > 0) {
		if !req.DryRun {
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, actor,
				map[string]any{"status": prop.Status, "target_ref": prop.TargetRef},
				map[string]any{"reason": "non-human actor forbidden from allow_protected"},
			)
		}
		return memory.ResolveResponse{}, fmt.Errorf("%w: refusing allow_protected for actor %q: Tier 2 protected/human_only paths require explicit approval by a configured human_actors identity", memory.ErrForbidden, actor)
	}

	if decision == "reject" {
		if prop.Kind == "promote_to_target" || prop.Kind == "file_patch" {
			if rootID, _, ok := splitTargetRef(prop); ok {
				if root, rerr := e.getRootByID(ctx, rootID); rerr == nil {
					switch root.PromotionPolicy {
					case "guardian", "auto":
						if isAdapterDefaultActor(actor) {
							return memory.ResolveResponse{}, fmt.Errorf("%w: explicit non-default actor is required to reject proposals on %s root %q", memory.ErrForbidden, root.PromotionPolicy, root.RootID)
						}
					case "human_review", "pr_only", "read_only":
						if !e.isHumanActor(actor) {
							return memory.ResolveResponse{}, fmt.Errorf("%w: %s root %q requires a configured governance.human_actors identity to reject (refused actor %q)", memory.ErrForbidden, root.PromotionPolicy, root.RootID, actor)
						}
					default:
						return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported promotion_policy %q on root %q", memory.ErrForbidden, root.PromotionPolicy, root.RootID)
					}
				}
			}
		}
		if req.DryRun {
			return memory.ResolveResponse{
				Status:   "dry_run",
				DryRun:   true,
				Proposal: &prop,
				Meta:     e.attachConfigMeta(map[string]any{"would_status": "rejected"}),
			}, nil
		}
		// #258 pt 1/3: Serialize reject against concurrent approve/revise/direct-apply
		// across machines and DBs via per-proposal lock, re-reading disk state inside.
		propLock, plerr := e.acquireCrossMachineProposalLockHandle(ctx, prop.ProposalID, defaultActor(actor))
		if plerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: acquire proposal lock for reject: %v", memory.ErrConflict, plerr)
		}
		defer func() { _ = propLock.Unlock() }()
		if !req.SkipSync {
			if serr := e.syncSingleProposalFromDisk(ctx, prop.ProposalID); serr != nil {
				return memory.ResolveResponse{}, fmt.Errorf("sync proposal %q under reject lock: %w", prop.ProposalID, serr)
			}
		}
		freshProp, gerr := e.getProposalByID(ctx, prop.ProposalID)
		if gerr != nil {
			return memory.ResolveResponse{}, gerr
		}
		prop = freshProp
		if prop.Status != "pending" && prop.Status != "contested" && prop.Status != "approved" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q is already %q", memory.ErrConflict, prop.ProposalID, prop.Status)
		}
		rejPayload := make(map[string]any, len(prop.Payload)+1)
		for k, v := range prop.Payload {
			rejPayload[k] = v
		}
		_, _, _, storeEnabled, _ := e.resolveProposalStoreDirs("")
		if storeEnabled {
			rejPayload["_writeback_pending"] = true
		}
		res, err := e.handles.RW.ExecContext(ctx, `
			UPDATE proposals
			SET status = 'rejected', payload_json = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?,
			    approved_patch_rev = 0, approved_patch_sha = '', approved_by = ''
			WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested', 'approved')`,
			marshalJSONString(rejPayload, "{}"), nowStr, defaultActor(actor), req.Reason, prop.ProposalID, prop.PatchRev,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q (rev %d) is no longer open (concurrent update)", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
		}
		_ = e.logAudit(ctx, e.handles.RW, "proposal.reject", "proposal", prop.ProposalID, defaultActor(actor),
			map[string]any{"status": prop.Status, "patch_rev": prop.PatchRev},
			map[string]any{"status": "rejected", "reason": req.Reason},
		)
		updated, err := e.getProposalByID(ctx, prop.ProposalID)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		mdPath, merr := e.writeProposalMarkdown(updated)
		if merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("write rejected status to proposal markdown: %w", merr)
		}
		if storeEnabled {
			e.clearProposalWriteBackPending(ctx, prop.ProposalID, mdPath)
			if refreshed, rerr := e.getProposalByID(ctx, prop.ProposalID); rerr == nil {
				updated = refreshed
			}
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
		if req.DryRun {
			return memory.ResolveResponse{Status: "dry_run", DryRun: true, Proposal: &prop, Meta: e.attachConfigMeta(map[string]any{"would_status": "applied"})}, nil
		}
		return e.resolveMergeMemories(ctx, prop, req, defaultActor(actor), nowStr)
	case "retire_source":
		if req.DryRun {
			return memory.ResolveResponse{Status: "dry_run", DryRun: true, Proposal: &prop, Meta: e.attachConfigMeta(map[string]any{"would_status": "applied"})}, nil
		}
		return e.resolveRetireSource(ctx, prop, req, defaultActor(actor), nowStr)
	case "flag_suspect":
		return e.resolveFlagSuspect(ctx, prop, req, defaultActor(actor), nowStr)
	case "custom":
		if req.DryRun {
			return memory.ResolveResponse{Status: "dry_run", DryRun: true, Proposal: &prop, Meta: e.attachConfigMeta(map[string]any{"would_status": "approved"})}, nil
		}
		return e.resolveSimpleApprove(ctx, prop, req, defaultActor(actor), nowStr, "approved")
	default:
		return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported proposal kind %q", memory.ErrInvalidInput, prop.Kind)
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
		return memory.ResolveResponse{}, fmt.Errorf("%w: target_ref must be '<root_id>:<rel_path>', got %q", memory.ErrInvalidInput, prop.TargetRef)
	}

	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if root.Status != "active" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to write into disabled root %q (removed from config)", memory.ErrForbidden, root.RootID)
	}
	if root.AccessMode == "scan_only" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to write into scan_only root %q (%s); configure a write_target or read_write root", memory.ErrForbidden, root.RootID, root.AbsPath)
	}

	// P1 + #97: Enforce the configured promotion_policy on every file proposal
	// approval/write across all transports (no unguarded default fallthrough).
	isHuman := false
	switch root.PromotionPolicy {
	case "read_only":
		return memory.ResolveResponse{}, fmt.Errorf("%w: root %q has promotion_policy=\"read_only\"; approving or writing files is forbidden", memory.ErrForbidden, root.RootID)
	case "pr_only":
		if req.ApplyWrite {
			return memory.ResolveResponse{}, fmt.Errorf("%w: root %q has promotion_policy=\"pr_only\"; direct filesystem writes (--apply-write) are forbidden (approve without --apply-write and merge via PR)", memory.ErrForbidden, root.RootID)
		}
		if !e.isHumanActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: pr_only root %q requires a configured governance.human_actors identity (refused actor %q)", memory.ErrForbidden, root.RootID, actor)
		}
		isHuman = true
	case "guardian":
		if isAdapterDefaultActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: explicit non-default actor is required to resolve proposals on guardian root %q (pass --actor or set SIDERA_ACTOR)", memory.ErrForbidden, root.RootID)
		}
		// Inverted default: ONLY explicitly configured governance.human_actors
		// count as human; every other actor receives guardian rules.
		isHuman = e.isHumanActor(actor)
		if req.AllowProtected && !isHuman {
			if !req.DryRun {
				_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, actor,
					map[string]any{"status": prop.Status, "target_ref": prop.TargetRef},
					map[string]any{"reason": "non-human actor forbidden from allow_protected on guardian root"},
				)
			}
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing allow_protected for actor %q on guardian root %q: configure governance.human_actors for human approvals", memory.ErrForbidden, actor, root.RootID)
		}
	case "human_review":
		// #155b + #161: Require an explicit governance.human_actors identity
		// (drop legacy "human" special case and check human_actors before guardian substrings).
		if !e.isHumanActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: human_review root %q requires a configured governance.human_actors identity (refused actor %q)", memory.ErrForbidden, root.RootID, actor)
		}
		isHuman = true
	case "auto":
		if isAdapterDefaultActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: explicit non-default actor is required to resolve proposals on auto root %q", memory.ErrForbidden, root.RootID)
		}
		isHuman = e.isHumanActor(actor)
	default:
		return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported promotion_policy %q on root %q", memory.ErrForbidden, root.PromotionPolicy, root.RootID)
	}

	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if oerr := e.checkMostSpecificRoot(ctx, root, confined); oerr != nil {
		return memory.ResolveResponse{}, oerr
	}

	// #210 & #228: Acquire per-target atomic lock before reading/writing the
	// target file (including auto roots where approve writes without explicit
	// ApplyWrite) so concurrent writes/applies/reverts cannot race past base_sha.
	willWrite := req.ApplyWrite || root.PromotionPolicy == "auto"
	var targetLock *fsutil.DirLock
	if !req.DryRun && willWrite {
		var lerr error
		targetLock, lerr = e.acquireCrossMachineTargetLockHandle(ctx, root.RootID, relPath, actor)
		if lerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: acquire target write lock: %v", memory.ErrConflict, lerr)
		}
		defer func() { _ = targetLock.Unlock() }()
	}
	// #258 pt 1/3/4: Acquire per-proposal lock (strict order: targetLock -> proposalLock)
	// and re-read from disk so concurrent reject/revise/direct-apply never cross.
	if !req.DryRun {
		propLock, plerr := e.acquireCrossMachineProposalLockHandle(ctx, prop.ProposalID, defaultActor(actor))
		if plerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: acquire proposal lock: %v", memory.ErrConflict, plerr)
		}
		defer func() { _ = propLock.Unlock() }()

		if !req.SkipSync {
			if serr := e.syncSingleProposalFromDisk(ctx, prop.ProposalID); serr != nil {
				return memory.ResolveResponse{}, fmt.Errorf("sync proposal %q under approve lock: %w", prop.ProposalID, serr)
			}
		}
		freshProp, gerr := e.getProposalByID(ctx, prop.ProposalID)
		if gerr != nil {
			return memory.ResolveResponse{}, gerr
		}
		prop = freshProp
		allowApproved := req.ApplyWrite && (prop.Kind == "promote_to_target" || prop.Kind == "file_patch")
		if prop.Status != "pending" && prop.Status != "contested" && !(allowApproved && prop.Status == "approved") {
			return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q is already %q", memory.ErrConflict, prop.ProposalID, prop.Status)
		}
		if malMsg, ok := stringField(prop.Payload, "_malformed_source"); ok && malMsg != "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to approve proposal %q: malformed source (%s)", memory.ErrConflict, prop.ProposalID, malMsg)
		}
	}

	// P0-a + symlink defense + #97a: Hard-refuse writes to any path excluded by
	// root.ExcludePaths (lexical OR symlink-resolved), Sidera's own control plane,
	// or any symlink component on guardian roots. Policy file is blocked unless
	// a verified human actor passes allow_protected.
	blockPolicy := !isHuman || !req.AllowProtected
	rejectSymlink := root.PromotionPolicy == "guardian"
	if xerr := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, blockPolicy, rejectSymlink); xerr != nil {
		if !req.DryRun {
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_excluded", "proposal", prop.ProposalID, defaultActor(actor),
				map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "has_symlink": hasSymlink},
				map[string]any{"reason": xerr.Error()},
			)
		}
		return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, xerr)
	}

	// Read current target bytes up front so policy checks, base_sha verification,
	// hunkless delete line counting (#29), and apply share a consistent view.
	curBytes, rerr := os.ReadFile(confined)
	existed := rerr == nil
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return memory.ResolveResponse{}, fmt.Errorf("read target file: %w", rerr)
	}
	curSHA := ""
	if existed {
		curSHA = sha256Hex(curBytes)
	}

	rawPatch, hasPatch := stringField(prop.Payload, "patch")
	hasPatch = hasPatch && strings.TrimSpace(rawPatch) != ""
	contentB64, hasContentB64 := stringField(prop.Payload, "content_b64")
	contentB64 = strings.TrimSpace(contentB64)
	hasContentB64 = hasContentB64 && contentB64 != ""
	actualPatchSHA := ""
	if hasPatch || hasContentB64 {
		actualPatchSHA = canonicalProposalPatchSHA(rawPatch, contentB64)
	}
	var pd *ParsedDiff
	effectiveKind := strings.ToLower(strings.TrimSpace(prop.ChangeKind))

	if hasPatch {
		parsed, perr := ParseUnifiedDiff(rawPatch)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: parse unified diff: %v", memory.ErrInvalidInput, perr)
		}
		if verr := ValidateDiffTargetPath(parsed, relPath); verr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrInvalidInput, verr)
		}
		ek, merr := EffectiveChangeKind(parsed, prop.ChangeKind)
		if merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrInvalidInput, merr)
		}
		pd = parsed
		effectiveKind = ek
	} else if effectiveKind == "delete" {
		pd = &ParsedDiff{IsDelete: true}
	}

	// #99a + #133: Pin approve/apply to the exact patch_rev and body patch_sha reviewed.
	// NEVER leak the current rev or patch_sha in refusal messages so callers must
	// re-read the proposal rather than copying values from stderr!
	if root.PromotionPolicy == "guardian" {
		if req.ExpectedPatchRev <= 0 {
			return memory.ResolveResponse{}, fmt.Errorf("%w: expected_patch_rev (--rev) is required to approve proposals on guardian root %q; read the proposal with 'sidera reflect' or its Markdown file before approving",
				memory.ErrInvalidInput, root.RootID)
		}
		if hasPatch && strings.TrimSpace(req.ExpectedPatchSHA) == "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: expected_patch_sha (--patch-sha) is required to approve patched proposals on guardian root %q; read the proposal with 'sidera reflect' or its Markdown file before approving",
				memory.ErrInvalidInput, root.RootID)
		}
	}
	if req.ExpectedPatchRev > 0 && req.ExpectedPatchRev != prop.PatchRev {
		return memory.ResolveResponse{}, fmt.Errorf("%w: patch_rev mismatch for proposal %q: the proposal changed since your review (reviewed rev %d); read it again with 'sidera reflect' or the proposal Markdown file before approving",
			memory.ErrConflict, prop.ProposalID, req.ExpectedPatchRev)
	}
	if strings.TrimSpace(req.ExpectedPatchSHA) != "" && !strings.EqualFold(strings.TrimSpace(req.ExpectedPatchSHA), actualPatchSHA) {
		return memory.ResolveResponse{}, fmt.Errorf("%w: patch_sha mismatch for proposal %q: the proposal patch body changed since your review; read it again with 'sidera reflect' or the proposal Markdown file before approving",
			memory.ErrConflict, prop.ProposalID)
	}

	// #99b + #133: Honor prior status=="approved" ONLY while approved_patch_rev and
	// approved_patch_sha still match the synced proposal body!
	if prop.Status == "approved" {
		if prop.ApprovedPatchRev != prop.PatchRev || (actualPatchSHA != "" && !strings.EqualFold(prop.ApprovedPatchSHA, actualPatchSHA)) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: prior approval on proposal %q (rev %d) no longer matches the current proposal body; read it again with 'sidera reflect' or the proposal Markdown file and re-review before approving",
				memory.ErrConflict, prop.ProposalID, prop.ApprovedPatchRev)
		}
	}

	// #98: Anti-self-approval on guardian roots for non-human actors:
	// compare approver against EVERY author of the proposal (created_by, revised_by,
	// authors_json), and refuse empty or adapter-default authors.
	if root.PromotionPolicy == "guardian" && !isHuman {
		// #233 (Decision 9): Default/unattributed proposals can be approved by
		// maintenance like any other proposal; keep anti-self-approval on recorded
		// proposals authored/revised by the resolver itself.
		authors := collectProposalAuthors(prop)
		for _, auth := range authors {
			if isAdapterDefaultActor(auth) {
				continue
			}
			if strings.EqualFold(auth, actor) || (!e.isHumanActor(auth) && isGuardianActor(auth)) {
				if !req.DryRun {
					_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_self_approval", "proposal", prop.ProposalID, actor,
						map[string]any{"authors": authors, "target_ref": prop.TargetRef},
						map[string]any{"reason": "self-approval forbidden on guardian root"},
					)
				}
				return memory.ResolveResponse{}, fmt.Errorf("%w: refusing self-approval on guardian root: actor %q cannot approve proposal %q authored/revised by %q",
					memory.ErrForbidden, actor, prop.ProposalID, auth)
			}
		}
	}

	shouldWrite := req.ApplyWrite || root.PromotionPolicy == "auto"
	var reconcileMirror *fileSnapshotDisk
	var mirrorBlockedReason, mirrorBlockedPath string
	if shouldWrite {
		reconcileMirror, mirrorBlockedReason, mirrorBlockedPath = e.evaluateSnapshotMirror(prop, actualPatchSHA, pd, effectiveKind, existed, curSHA)
	}

	var advisoryNotes []string
	// On guardian roots (or any root declaring a policy_file), enforce
	// declarative path_rules on BOTH lexical and symlink-resolved rel paths,
	// protected/human_only guard, and base_sha. Size caps and content checks
	// are advisory notes (#219, Decision 9) and never refuse approve.
	if root.PromotionPolicy == "guardian" || root.PolicyFile != "" {
		pol, perr := LoadPolicy(root.AbsPath, root.PolicyFile)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("load policy for root %q: %w", root.RootID, perr)
		}
		defaultDeny := root.PromotionPolicy == "guardian"
		rule, rerr := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, effectiveKind, defaultDeny)
		if rerr != nil {
			if !req.DryRun {
				_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_policy", "proposal", prop.ProposalID, defaultActor(actor),
					map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "risk_class": prop.RiskClass},
					map[string]any{"reason": rerr.Error()},
				)
			}
			return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, rerr)
		}
		if (rule.Protected || rule.HumanOnly) && !(req.AllowProtected && isHuman) {
			kindLabel := fmt.Sprintf("risk_class %q (human_only)", rule.RiskClass)
			if rule.Protected {
				kindLabel = fmt.Sprintf("protected path %q", relPath)
			}
			if !req.DryRun {
				_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, defaultActor(actor),
					map[string]any{"target_ref": prop.TargetRef, "change_kind": effectiveKind},
					map[string]any{"reason": kindLabel},
				)
			}
			// #97: Never tell a non-human caller to pass --allow-protected!
			if isHuman {
				return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to approve %s without explicit override (pass --allow-protected / allow_protected=true)", memory.ErrForbidden, kindLabel)
			}
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to approve %s: Tier 2 protected/human_only paths require explicit approval by a configured human_actors identity", memory.ErrForbidden, kindLabel)
		}
		if pd == nil && root.PromotionPolicy == "guardian" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %s proposal %q has no unified diff patch", memory.ErrInvalidInput, root.PromotionPolicy, prop.ProposalID)
		}
		// #160: Surface conflicting leftover snapshot mirrors in BOTH dry-run
		// (would_status=blocked + mirror_path) and live apply before base_sha/diff checks.
		if mirrorBlockedReason != "" {
			if req.DryRun {
				return memory.ResolveResponse{
					Status:      "dry_run",
					DryRun:      true,
					Proposal:    &prop,
					WrittenPath: confined,
					Meta: e.attachConfigMeta(map[string]any{
						"would_status": "blocked",
						"reason":       mirrorBlockedReason,
						"mirror_path":  mirrorBlockedPath,
						"base_sha":     prop.BaseSHA,
						"current_sha":  curSHA,
					}),
				}, nil
			}
			return memory.ResolveResponse{}, fmt.Errorf("%w: %s (mirror: %s)", memory.ErrConflict, mirrorBlockedReason, mirrorBlockedPath)
		}
		if pd != nil && pd.IsDelete && strings.TrimSpace(prop.BaseSHA) == "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: missing_base_sha: delete proposal requires base_sha", memory.ErrInvalidInput)
		}
		if root.PromotionPolicy == "guardian" && existed && strings.TrimSpace(prop.BaseSHA) == "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: missing_base_sha: modifying existing file %q on guardian root requires base_sha", memory.ErrInvalidInput, relPath)
		}
		// #102: On guardian roots, enforce base_sha == current file SHA unless
		// caller explicitly opts into fuzzy context apply via AllowFuzzy (--allow-fuzzy)
		// or we are reconciling a crash where the target already matches mirror.PostSHA (#107).
		if root.PromotionPolicy == "guardian" && existed && !req.AllowFuzzy && reconcileMirror == nil && !strings.EqualFold(strings.TrimSpace(prop.BaseSHA), curSHA) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %w: target file %q diverged from base_sha (base_sha=%q, current_sha=%q); rebase proposal or pass --allow-fuzzy",
				memory.ErrConflict, ErrNeedsRebase, relPath, prop.BaseSHA, curSHA)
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
			// #219 & #261 pt 1 (Decision 9): Caps, content checks, and line-ending
			// quirks emit advisory notes for the maintenance session instead of refusing approval.
			advisoryNotes = LintPatchWithLimits(lintPD, rawPatch, rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines)
		}
	}
	var propEOLNotes []string
	for _, n := range stringSliceFromAny(prop.Payload["advisory_notes"]) {
		if strings.HasPrefix(n, "line_endings:") {
			propEOLNotes = append(propEOLNotes, n)
		}
	}
	advisoryNotes = mergeAdvisoryNotes(advisoryNotes, propEOLNotes)

	// #160: Also surface conflicting leftover snapshot mirrors for roots without policy_file.
	if mirrorBlockedReason != "" {
		if req.DryRun {
			return memory.ResolveResponse{
				Status:      "dry_run",
				DryRun:      true,
				Proposal:    &prop,
				WrittenPath: confined,
				Meta: e.attachConfigMeta(map[string]any{
					"would_status": "blocked",
					"reason":       mirrorBlockedReason,
					"mirror_path":  mirrorBlockedPath,
					"base_sha":     prop.BaseSHA,
					"current_sha":  curSHA,
				}),
			}, nil
		}
		return memory.ResolveResponse{}, fmt.Errorf("%w: %s (mirror: %s)", memory.ErrConflict, mirrorBlockedReason, mirrorBlockedPath)
	}

	// #97a + #105 + #137: Gate live writes on guardian roots for non-human actors
	// ONLY when NOT running --dry-run, so shadow dry-runs work cleanly while
	// lifecycle.guardian_live_apply is false!
	liveApplyBlocked := shouldWrite && root.PromotionPolicy == "guardian" && !isHuman && !e.cfg.Lifecycle.GuardianLiveApply
	if liveApplyBlocked && !req.DryRun {
		return memory.ResolveResponse{}, fmt.Errorf("%w: guardian_live_apply is disabled in config; ask the operator to enable lifecycle.guardian_live_apply: true or apply as a configured governance.human_actors identity", memory.ErrForbidden)
	}

	if !shouldWrite {
		if req.DryRun {
			return memory.ResolveResponse{
				Status:   "dry_run",
				DryRun:   true,
				Proposal: &prop,
				Meta: e.attachConfigMeta(map[string]any{
					"would_status": "approved",
					"base_sha":     prop.BaseSHA,
					"current_sha":  curSHA,
				}),
			}, nil
		}
		tx, err := e.handles.RW.BeginTx(ctx, nil)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		defer func() { _ = tx.Rollback() }()

		appPayload := make(map[string]any, len(prop.Payload)+1)
		for k, v := range prop.Payload {
			appPayload[k] = v
		}
		_, _, _, storeEnabled, _ := e.resolveProposalStoreDirs("")
		if storeEnabled {
			// #258 pt 4: Protect committed approved status + note from being
			// downgraded back to pending by an intervening sync before Markdown write-back.
			appPayload["_writeback_pending"] = true
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE proposals
			SET status = 'approved', payload_json = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?,
			    approved_patch_rev = ?, approved_patch_sha = ?, approved_by = ?
			WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
			marshalJSONString(appPayload, "{}"), nowStr, defaultActor(actor), req.Reason, prop.PatchRev, actualPatchSHA, defaultActor(actor), prop.ProposalID, prop.PatchRev,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q (rev %d) is no longer open (concurrent update)", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
		}
		// #105: Do NOT mark evidence memories as 'promoted' until the file write
		// actually lands on disk inside applyPatchWithSnapshot.
		if err := e.logAudit(ctx, tx, "proposal.approve", "proposal", prop.ProposalID, defaultActor(actor),
			map[string]any{"status": prop.Status, "patch_rev": prop.PatchRev, "patch_sha": actualPatchSHA},
			map[string]any{"status": "approved", "allow_protected": req.AllowProtected},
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
		mdPath, merr := e.writeProposalMarkdown(updated)
		if merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("write approved status to proposal markdown: %w", merr)
		}
		if storeEnabled {
			e.clearProposalWriteBackPending(ctx, prop.ProposalID, mdPath)
			if refreshed, rerr := e.getProposalByID(ctx, prop.ProposalID); rerr == nil {
				updated = refreshed
			}
		}
		return memory.ResolveResponse{
			Status:   "approved",
			Proposal: &updated,
			Meta: e.attachConfigMeta(map[string]any{
				"base_sha":    prop.BaseSHA,
				"current_sha": curSHA,
			}),
		}, nil
	}

	// #107: If a crash happened after the target write landed on disk (matching
	// mirror.PostSHA) and before DB commit, reconcile directly from the mirror
	// instead of trying to re-apply the diff against the already-patched target.
	if reconcileMirror != nil {
		if req.DryRun {
			return memory.ResolveResponse{
				Status:      "dry_run",
				DryRun:      true,
				Proposal:    &prop,
				WrittenPath: confined,
				SnapshotID:  reconcileMirror.SnapshotID,
				Meta: e.attachConfigMeta(map[string]any{
					"would_status":          "applied",
					"reconcile_from_mirror": true,
					"base_sha":              prop.BaseSHA,
					"current_sha":           curSHA,
				}),
			}, nil
		}
		if recErr := e.reconcileAppliedFromMirror(ctx, prop, *reconcileMirror, defaultActor(actor)); recErr != nil {
			if errors.Is(recErr, ErrMarkdownWriteBack) {
				updated, _ := e.getProposalByID(ctx, prop.ProposalID)
				return memory.ResolveResponse{
					Status:      "applied_unsynced",
					Proposal:    &updated,
					WrittenPath: confined,
					SnapshotID:  reconcileMirror.SnapshotID,
					AffectedIDs: prop.EvidenceIDs,
					Meta: e.attachConfigMeta(map[string]any{
						"reconciled_from_mirror": true,
						"writeback_error":        recErr.Error(),
						"base_sha":               prop.BaseSHA,
						"current_sha":            curSHA,
					}),
				}, nil
			}
			return memory.ResolveResponse{}, recErr
		}
		updated, _ := e.getProposalByID(ctx, prop.ProposalID)
		return memory.ResolveResponse{
			Status:      "applied",
			Proposal:    &updated,
			WrittenPath: confined,
			SnapshotID:  reconcileMirror.SnapshotID,
			AffectedIDs: prop.EvidenceIDs,
			Meta: e.attachConfigMeta(map[string]any{
				"reconciled_from_mirror": true,
				"base_sha":               prop.BaseSHA,
				"current_sha":            curSHA,
			}),
		}, nil
	}

	var newBytes []byte
	var isDelete bool
	var fuzzyApplied bool

	if pd != nil && pd.IsDelete {
		if utf8.Valid(curBytes) && !hasBareCR(curBytes) {
			nb, del, fuzzy, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
			if aerr != nil {
				if errors.Is(aerr, ErrNeedsRebase) {
					return memory.ResolveResponse{}, fmt.Errorf("%w: %w", memory.ErrConflict, aerr)
				}
				return memory.ResolveResponse{}, aerr
			}
			newBytes = nb
			isDelete = del
			fuzzyApplied = fuzzy
		} else {
			if !existed {
				return memory.ResolveResponse{}, fmt.Errorf("%w: target file %q does not exist", memory.ErrConflict, relPath)
			}
			if prop.BaseSHA != "" && !strings.EqualFold(strings.TrimSpace(prop.BaseSHA), curSHA) {
				return memory.ResolveResponse{}, fmt.Errorf("%w: %w: target file %q diverged from base_sha", memory.ErrConflict, ErrNeedsRebase, relPath)
			}
			isDelete = true
		}
	} else if hasContentB64 {
		// #218: Exact-byte payload (non-UTF-8 or mixed-EOL normalization) requires
		// exact base_sha match (never fuzzy-merged) and writes exact decoded bytes.
		if existed && strings.TrimSpace(prop.BaseSHA) != "" && !strings.EqualFold(strings.TrimSpace(prop.BaseSHA), curSHA) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %w: exact-byte proposal cannot be fuzzy-applied when target %q diverged from base_sha", memory.ErrConflict, ErrNeedsRebase, relPath)
		}
		if !existed && strings.TrimSpace(prop.BaseSHA) != "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %w: target file %q was deleted since proposal base_sha", memory.ErrConflict, ErrNeedsRebase, relPath)
		}
		if existed && strings.TrimSpace(prop.BaseSHA) == "" && pd != nil && pd.IsAdd {
			return memory.ResolveResponse{}, fmt.Errorf("%w: %w: target file %q already exists", memory.ErrConflict, ErrNeedsRebase, relPath)
		}
		dec, derr := base64.StdEncoding.DecodeString(contentB64)
		if derr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: invalid base64 content_b64 in proposal payload: %v", memory.ErrInvalidInput, derr)
		}
		newBytes = dec
	} else if pd != nil {
		nb, del, fuzzy, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
		if aerr != nil {
			if errors.Is(aerr, ErrNeedsRebase) {
				return memory.ResolveResponse{}, fmt.Errorf("%w: %w", memory.ErrConflict, aerr)
			}
			return memory.ResolveResponse{}, aerr
		}
		newBytes = nb
		isDelete = del
		fuzzyApplied = fuzzy
	} else if content, hasContent := stringField(prop.Payload, "content"); hasContent {
		newBytes = []byte(content)
	} else if appendText, hasAppend := stringField(prop.Payload, "append_text"); hasAppend {
		sep := ""
		if len(curBytes) > 0 && !strings.HasSuffix(string(curBytes), "\n") {
			sep = "\n"
		}
		newBytes = []byte(string(curBytes) + sep + appendText)
	} else {
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal payload contains no patch, content, or append_text", memory.ErrInvalidInput)
	}

	// #101 + #137 + #151: Honor dry_run: true in single-proposal mode — stop cleanly after
	// every check & in-memory diff apply without touching disk, DB, or Markdown.
	// When fuzzy_applied is true, attach preview_diff + preview_content so the
	// reviewer can inspect the exact merged result before writing (#151).
	if req.DryRun {
		dryMeta := map[string]any{
			"would_status":        "applied",
			"fuzzy_applied":       fuzzyApplied,
			"base_sha":            prop.BaseSHA,
			"current_sha":         curSHA,
			"deleted":             isDelete,
			"guardian_live_apply": e.cfg.Lifecycle.GuardianLiveApply,
		}
		if !isDelete {
			dryMeta["preview_post_sha"] = sha256Hex(newBytes)
		}
		if fuzzyApplied && !isDelete {
			dryMeta["preview_diff"] = buildFuzzyPreviewDiff(relPath, curBytes, newBytes)
			const maxPreviewBytes = 16 * 1024
			if len(newBytes) > maxPreviewBytes {
				dryMeta["preview_content"] = string(newBytes[:maxPreviewBytes])
				dryMeta["preview_truncated"] = true
			} else {
				dryMeta["preview_content"] = string(newBytes)
			}
		}
		if liveApplyBlocked {
			dryMeta["live_apply_blocked"] = true
			dryMeta["note"] = "all policy, pin, and diff checks passed, but lifecycle.guardian_live_apply is false; enable it in memory.yaml or apply as a configured governance.human_actors identity to write"
		}
		if len(advisoryNotes) > 0 {
			dryMeta["advisory_notes"] = advisoryNotes
		}
		return memory.ResolveResponse{
			Status:      "dry_run",
			DryRun:      true,
			Proposal:    &prop,
			WrittenPath: confined,
			Meta:        e.attachConfigMeta(dryMeta),
		}, nil
	}

	// #161: Tie --allow-fuzzy live writes to the reviewed preview_post_sha from
	// --allow-fuzzy --dry-run so an interleaved edit cannot be merged unseen.
	actualPostSHA := ""
	if !isDelete {
		actualPostSHA = sha256Hex(newBytes)
	}
	if req.AllowFuzzy && !isDelete {
		wantPost := strings.TrimSpace(req.ExpectedPostSHA)
		if wantPost == "" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: --expect-post-sha (<preview_post_sha> from --allow-fuzzy --dry-run) is required when applying with --allow-fuzzy", memory.ErrInvalidInput)
		}
		if !strings.EqualFold(wantPost, actualPostSHA) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: merged target content no longer matches expected_post_sha (file changed since preview); re-run with --allow-fuzzy --dry-run to inspect the updated merge", memory.ErrConflict)
		}
	} else if wantPost := strings.TrimSpace(req.ExpectedPostSHA); wantPost != "" && !isDelete {
		if !strings.EqualFold(wantPost, actualPostSHA) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: merged target content does not match expected_post_sha; re-run --dry-run to inspect", memory.ErrConflict)
		}
	}

	snapID, err := e.applyPatchWithSnapshot(ctx, root, prop, relPath, confined, curBytes, existed, newBytes, isDelete, defaultActor(actor), isHuman, req.AllowProtected, targetLock)
	if err != nil {
		if errors.Is(err, ErrMarkdownWriteBack) {
			updated, _ := e.getProposalByID(ctx, prop.ProposalID)
			return memory.ResolveResponse{
				Status:      "applied_unsynced",
				Proposal:    &updated,
				WrittenPath: confined,
				SnapshotID:  snapID,
				AffectedIDs: prop.EvidenceIDs,
				Meta: e.attachConfigMeta(map[string]any{
					"writeback_error": err.Error(),
					"fuzzy_applied":   fuzzyApplied,
					"base_sha":        prop.BaseSHA,
					"current_sha":     curSHA,
				}),
			}, nil
		}
		return memory.ResolveResponse{}, err
	}

	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	resMeta := map[string]any{
		"fuzzy_applied": fuzzyApplied,
		"base_sha":      prop.BaseSHA,
		"current_sha":   curSHA,
	}
	if len(advisoryNotes) > 0 {
		resMeta["advisory_notes"] = advisoryNotes
	}
	return memory.ResolveResponse{
		Status:      "applied",
		Proposal:    &updated,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: prop.EvidenceIDs,
		Meta:        e.attachConfigMeta(resMeta),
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
	isHuman bool,
	allowProtected bool,
	targetLock *fsutil.DirLock,
) (string, error) {
	if isTerminalProposalStatus(prop.Status) {
		return "", fmt.Errorf("%w: refusing to apply proposal %q already in terminal status %q", memory.ErrConflict, prop.ProposalID, prop.Status)
	}
	relPath = cleanRelPath(relPath)

	nowStr := e.nowRFC3339Nano()
	opID := e.newID("op")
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

	propPatchSHA := strings.TrimSpace(prop.PatchSHA)
	var propPD *ParsedDiff
	propContentB64, _ := stringField(prop.Payload, "content_b64")
	if rawPatch, ok := stringField(prop.Payload, "patch"); ok && strings.TrimSpace(rawPatch) != "" {
		if propPatchSHA == "" {
			propPatchSHA = canonicalProposalPatchSHA(rawPatch, propContentB64)
		}
		if parsed, perr := ParseUnifiedDiff(rawPatch); perr == nil {
			propPD = parsed
		}
	} else if strings.TrimSpace(propContentB64) != "" && propPatchSHA == "" {
		propPatchSHA = canonicalProposalPatchSHA("", propContentB64)
	}

	// 1. Write immutable pre-apply snapshot mirror first (O_EXCL; keyed by proposal_id + patch_rev).
	// #107 + #148: If a leftover mirror from a killed run already exists at this slot:
	//   - If target still equals mirror.PreSHA (crash happened before disk write),
	//     safely archive the stale mirror aside and proceed.
	//   - If target already equals mirror.PostSHA AND mirror.PatchSHA matches the
	//     current patch body, reconcile DB+Markdown from the mirror.
	snapDisk := fileSnapshotDisk{
		SnapshotID:    snapID,
		ProposalID:    prop.ProposalID,
		PatchRev:      max(prop.PatchRev, 1),
		PatchSHA:      propPatchSHA,
		RootID:        root.RootID,
		RelPath:       relPath,
		Existed:       existed,
		PreSHA:        preSHA,
		PostSHA:       postSHA,
		PreContentB64: base64.StdEncoding.EncodeToString(preBytes),
		CreatedAt:     nowStr,
	}
	mirrorPath, merr := e.writeSnapshotMirror(snapDisk)
	if merr != nil {
		if errors.Is(merr, ErrSnapshotMirrorExists) && mirrorPath != "" {
			if existing, lerr := e.loadSnapshotMirrorAtPath(mirrorPath); lerr == nil && existing != nil {
				if existing.Existed == existed && existing.PreSHA == preSHA {
					staleDest := fmt.Sprintf("%s.stale-%s", mirrorPath, e.now().Format("20060102T150405.000000Z"))
					if rerr := os.Rename(mirrorPath, staleDest); rerr == nil {
						mirrorPath, merr = e.writeSnapshotMirror(snapDisk)
					}
				} else if (!isDelete && existed && preSHA == existing.PostSHA) || (isDelete && !existed && existing.PostSHA == "") {
					if _, verr := decodeAndVerifySnapshotMirror(*existing); verr != nil {
						return "", fmt.Errorf("%w: pre-apply snapshot mirror %q is corrupt (%v); do not restore from pre_content_b64 — move mirror aside and re-apply or reject", memory.ErrConflict, existing.SnapshotID, verr)
					}
					if !mirrorMatchesProposalPatch(*existing, propPatchSHA, propPD, prop.BaseSHA) {
						return "", fmt.Errorf("%w: pre-apply snapshot mirror %q was created for a different patch body (patch_sha mismatch); refusing to reconcile", memory.ErrConflict, existing.SnapshotID)
					}
					if recErr := e.reconcileAppliedFromMirror(ctx, prop, *existing, actor); recErr != nil {
						return existing.SnapshotID, recErr
					}
					return existing.SnapshotID, nil
				}
			}
		}
		if merr != nil {
			return "", fmt.Errorf("%w: write snapshot mirror: %v", memory.ErrConflict, merr)
		}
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

	// Verify target lock ownership (#220 pt 4) and TOCTOU symlink + exclusion +
	// base-state re-check right before writing/deleting disk, shared identically
	// with direct apply (#33, Arch P1 #1).
	if oerr := targetLock.VerifyOwnership(); oerr != nil {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", fmt.Errorf("%w: %v", memory.ErrConflict, oerr)
	}
	blockPolicy := !isHuman || !allowProtected
	if verr := e.revalidateTargetBeforeMutation(root, relPath, confined, existed, preSHA, blockPolicy, root.PromotionPolicy == "guardian"); verr != nil {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
		return "", verr
	}

	// 2. Apply filesystem change atomically (preserving existing file mode).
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
		if err := atomicWriteFile(confined, newBytes, origMode); err != nil {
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
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(snapshot_id) DO NOTHING`,
		snapID, prop.ProposalID, root.RootID, relPath, existedInt, preSHA, postSHA, preBytes, nowStr,
	); err != nil {
		rollbackDisk()
		return "", fmt.Errorf("insert file_snapshot: %w", err)
	}

	binding := appliedProposalBinding{
		SnapshotID: snapID,
		PatchRev:   max(prop.PatchRev, 1),
		PatchSHA:   propPatchSHA,
		RootID:     root.RootID,
		RelPath:    relPath,
		PostSHA:    postSHA,
		AppliedAt:  nowStr,
		AppliedBy:  actor,
	}
	opSeq, prevOpID := e.allocateTargetOpSeq(ctx, tx, binding.RootID, binding.RelPath, opID)
	boundPayload := withAppliedBinding(prop.Payload, binding)
	boundPayload["applied_at"] = nowStr
	boundPayload["op_id"] = opID
	if opSeq > 0 {
		boundPayload["op_seq"] = opSeq
	}
	if prevOpID != "" {
		boundPayload["prev_op_id"] = prevOpID
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', snapshot_id = ?, payload_json = ?, resolved_at = ?, resolved_by = ?, applied_by = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested', 'approved')`,
		snapID, marshalJSONString(boundPayload, "{}"), nowStr, actor, actor, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		rollbackDisk()
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		rollbackDisk()
		return "", fmt.Errorf("%w: proposal %q (rev %d) is no longer open or was superseded concurrently", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
	}

	for _, memID := range prop.EvidenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
			rollbackDisk()
			return "", err
		}
	}

	if err := e.logAudit(ctx, tx, "proposal.apply", "proposal", prop.ProposalID, actor,
		map[string]any{"status": prop.Status, "pre_sha": preSHA, "existed": existed},
		map[string]any{"status": "applied", "snapshot_id": snapID, "post_sha": postSHA, "deleted": isDelete, "written_path": confined, "applied_by": actor},
	); err != nil {
		rollbackDisk()
		return "", err
	}

	if err := tx.Commit(); err != nil {
		rollbackDisk()
		return "", err
	}

	// Arch P1: Stamp durable applied proof onto the snapshot mirror ONLY after commit.
	_ = e.markSnapshotMirrorApplied(prop.ProposalID, binding.PatchRev, snapID, nowStr, actor)

	// 4. Refresh the modified/deleted target in the index ONCE (preserving true
	//    scope & curation overlay — #108, #112, #113) before writing Markdown back.
	if isDelete {
		e.deleteRemovedTarget(ctx, root.RootID, relPath)
	} else {
		e.reindexSingleTargetBestEffortWithPre(ctx, root, relPath, confined, preBytes, existed, true)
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

// evaluateSnapshotMirror checks whether a leftover snapshot mirror exists for
// (prop.ProposalID, prop.PatchRev) and classifies it into one of three outcomes (#160):
//   - clean reconcile (reconcile != nil): target matches mirror.PostSHA AND patch body matches
//   - blocked (blockedReason != ""): mirror exists and either patch body mismatches
//     or target matches neither pre_sha nor post_sha (requires human inspection)
//   - proceed normally (both empty): no mirror, or crash occurred before disk write (target == pre_sha)
func (e *CoreEngine) evaluateSnapshotMirror(
	prop memory.Proposal,
	actualPatchSHA string,
	pd *ParsedDiff,
	effectiveKind string,
	existed bool,
	curSHA string,
) (reconcile *fileSnapshotDisk, blockedReason string, mirrorPath string) {
	m, mpath, merr := e.loadSnapshotMirrorExactRevWithPath(prop.ProposalID, prop.PatchRev)
	if merr != nil {
		return nil, fmt.Sprintf("human inspection required: unreadable leftover snapshot mirror (%v)", merr), mpath
	}
	if m == nil {
		return nil, "", ""
	}
	if m.Existed == existed && m.PreSHA == curSHA {
		return nil, "", mpath
	}
	isDelMirror := (pd != nil && pd.IsDelete) || strings.EqualFold(effectiveKind, "delete")
	if (!isDelMirror && existed && curSHA == m.PostSHA) || (isDelMirror && !existed && m.PostSHA == "") {
		// #199: Verify mirror integrity BEFORE checking patch_sha so a corrupt mirror
		// is never misreported as a patch_sha mismatch and never advises restoring
		// from the corrupt pre_content_b64 payload.
		if _, verr := decodeAndVerifySnapshotMirror(*m); verr != nil {
			return nil, fmt.Sprintf("human inspection required: pre-apply snapshot mirror %q for (proposal=%q, rev=%d) shows the killed write is on disk matching mirror post_sha, but this mirror is corrupt (%v); do not restore from pre_content_b64 — move the corrupt mirror aside, inspect the target file, then re-apply or reject",
				m.SnapshotID, prop.ProposalID, prop.PatchRev, verr), mpath
		}
		if !mirrorMatchesProposalPatch(*m, actualPatchSHA, pd, prop.BaseSHA) {
			return nil, fmt.Sprintf("human inspection required: pre-apply snapshot mirror %q for (proposal=%q, rev=%d) shows the killed write is on disk matching mirror post_sha, but does not match current patch body (patch_sha mismatch); base64-decode mirror pre_content_b64 to restore target file and move mirror aside before re-applying or rejecting",
				m.SnapshotID, prop.ProposalID, prop.PatchRev), mpath
		}
		return m, "", mpath
	}
	return nil, fmt.Sprintf("human inspection required: leftover snapshot mirror %q for (proposal=%q, rev=%d) does not match current target file (file matches neither pre_sha nor mirror post_sha, so the killed write may or may not be on disk); do not overwrite the file from pre_content_b64 — inspect whether the patch lines are already present, move mirror aside, then re-apply, rebase, reject, or apply with --allow-fuzzy --expect-post-sha",
		m.SnapshotID, prop.ProposalID, prop.PatchRev), mpath
}

// mirrorMatchesProposalPatch binds crash-recovery snapshot mirror reconciliation
// to the exact patch body that produced the mirror (#148). For mirrors that
// carry patch_sha, an exact case-insensitive match is required. For legacy
// mirrors predating patch_sha, verify by applying pd to mirror.PreContentB64
// and confirming the output SHA equals mirror.PostSHA.
func mirrorMatchesProposalPatch(mirror fileSnapshotDisk, curPatchSHA string, pd *ParsedDiff, baseSHA string) bool {
	preBytes, err := decodeAndVerifySnapshotMirror(mirror)
	if err != nil {
		return false
	}
	mSHA := strings.TrimSpace(mirror.PatchSHA)
	cSHA := strings.TrimSpace(curPatchSHA)
	if mSHA != "" {
		return cSHA != "" && strings.EqualFold(mSHA, cSHA)
	}
	if pd != nil {
		nb, del, _, aerr := ApplyUnifiedDiff(preBytes, mirror.Existed, pd, baseSHA)
		if aerr != nil {
			return false
		}
		if del {
			return mirror.PostSHA == ""
		}
		return sha256Hex(nb) == mirror.PostSHA
	}
	return cSHA == ""
}

// buildFuzzyPreviewDiff produces a compact unified-style diff between curBytes
// and newBytes so --allow-fuzzy --dry-run lets the reviewer inspect the exact
// merged result before writing (#151).
func buildFuzzyPreviewDiff(relPath string, curBytes, newBytes []byte) string {
	oldLines := strings.Split(strings.ReplaceAll(string(curBytes), "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(string(newBytes), "\r\n", "\n"), "\n")
	// Trim common prefix and suffix to emit the changed region with up to 3 lines of context.
	pref := 0
	for pref < len(oldLines) && pref < len(newLines) && oldLines[pref] == newLines[pref] {
		pref++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > pref && newEnd > pref && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	ctxStart := max(0, pref-3)
	ctxOldEnd := min(len(oldLines), oldEnd+3)
	ctxNewEnd := min(len(newLines), newEnd+3)

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", relPath, relPath)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", ctxStart+1, ctxOldEnd-ctxStart, ctxStart+1, ctxNewEnd-ctxStart)
	for i := ctxStart; i < pref; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	for i := pref; i < oldEnd; i++ {
		b.WriteString("-" + oldLines[i] + "\n")
	}
	for i := pref; i < newEnd; i++ {
		b.WriteString("+" + newLines[i] + "\n")
	}
	for i := oldEnd; i < ctxOldEnd; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	return b.String()
}

type revertSnapshot struct {
	SnapshotID string
	RootID     string
	RelPath    string
	Existed    bool
	PreSHA     string
	PostSHA    string
	PreContent []byte
}

// selectRevertSnapshot resolves the rollback snapshot for prop using ONE
// shared selection rule across both dry-run and live revert (Arch P1, Arch P2a, #172, #184, #192):
//   0. Durable SQLite "_applied_binding" (preserved across edited proposal Markdown
//      imports — Arch P1, #192), or a strictly newer applied disk mirror matching prop.
//   0b. Durable applied mirror(s) on disk carrying AppliedAt != "" (surviving DB
//       rebuild — Arch P1, #192); multiple conflicting applied mirrors at the
//       highest rev fail closed with ErrConflict.
//   1-4. Legacy exact (patch_rev, destination) mirror / SQLite lookup when no
//        durable applied binding exists (back-compat with mirrors written by older
//        binaries whose proposal .md was not edited).
//   5. Unapplied snapshots with no durable applied record are NEVER auto-selected
//      when proposal metadata diverges: preview and live revert both fail closed
//      with ErrConflict (Arch P1).
//
// Every candidate is verified for strict base64 decoding (mirrors) and SHA-256
// pre_content == pre_sha integrity (Arch P1). If a mirror is corrupt, selection
// falls back to an intact SQLite row for the same snapshot_id (and vice versa);
// otherwise ErrConflict is returned before touching disk or reporting a valid preview.
func (e *CoreEngine) selectRevertSnapshot(ctx context.Context, prop memory.Proposal, force bool) (revertSnapshot, error) {
	propRev := max(prop.PatchRev, 1)
	var corruptErr error
	recordCorrupt := func(err error) {
		if err != nil && corruptErr == nil {
			corruptErr = err
		}
	}

	mirrorToVerifiedSnap := func(m *fileSnapshotDisk) (revertSnapshot, error) {
		pre, err := decodeAndVerifySnapshotMirror(*m)
		if err != nil {
			return revertSnapshot{}, err
		}
		return revertSnapshot{
			SnapshotID: m.SnapshotID,
			RootID:     m.RootID,
			RelPath:    cleanRelPath(m.RelPath),
			Existed:    m.Existed,
			PreSHA:     m.PreSHA,
			PostSHA:    m.PostSHA,
			PreContent: pre,
		}, nil
	}

	loadVerifiedDBSnapByID := func(snapID, wantRoot, wantRel string) (revertSnapshot, bool, error) {
		if strings.TrimSpace(snapID) == "" {
			return revertSnapshot{}, false, nil
		}
		var s revertSnapshot
		var existedInt int
		err := e.handles.RO.QueryRowContext(ctx, `
			SELECT snapshot_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content
			FROM file_snapshots
			WHERE snapshot_id = ?`, snapID).Scan(
			&s.SnapshotID, &s.RootID, &s.RelPath, &existedInt, &s.PreSHA, &s.PostSHA, &s.PreContent,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return revertSnapshot{}, false, nil
		}
		if err != nil {
			return revertSnapshot{}, false, err
		}
		s.Existed = existedInt == 1
		s.RelPath = cleanRelPath(s.RelPath)
		if wantRoot != "" && s.RootID != wantRoot {
			return revertSnapshot{}, false, nil
		}
		if wantRel != "" && s.RelPath != cleanRelPath(wantRel) {
			return revertSnapshot{}, false, nil
		}
		if verr := verifySnapshotIntegrity(s.Existed, s.PreSHA, s.PreContent); verr != nil {
			recordCorrupt(fmt.Errorf("sqlite snapshot %q integrity check failed: %w", s.SnapshotID, verr))
			return revertSnapshot{}, false, nil
		}
		return s, true, nil
	}

	loadVerifiedBoundSnapshot := func(snapID string, rev int, wantRoot, wantRel string, mirrorHint *fileSnapshotDisk) (revertSnapshot, bool, error) {
		tryMirror := func(m *fileSnapshotDisk) (revertSnapshot, bool) {
			if m == nil {
				return revertSnapshot{}, false
			}
			if snapID != "" && m.SnapshotID != snapID {
				return revertSnapshot{}, false
			}
			if wantRoot != "" && m.RootID != wantRoot {
				return revertSnapshot{}, false
			}
			if wantRel != "" && cleanRelPath(m.RelPath) != cleanRelPath(wantRel) {
				return revertSnapshot{}, false
			}
			s, verr := mirrorToVerifiedSnap(m)
			if verr != nil {
				recordCorrupt(verr)
				return revertSnapshot{}, false
			}
			return s, true
		}

		if mirrorHint != nil {
			if s, ok := tryMirror(mirrorHint); ok {
				return s, true, nil
			}
		} else {
			if m, mpath, merr := e.loadSnapshotMirrorExactRevWithPath(prop.ProposalID, rev); merr != nil {
				recordCorrupt(fmt.Errorf("load snapshot mirror: %w", merr))
			} else if m != nil && !strings.Contains(filepath.Base(mpath), "--pre-revert-") {
				if s, ok := tryMirror(m); ok {
					return s, true, nil
				}
			}
		}
		return loadVerifiedDBSnapByID(snapID, wantRoot, wantRel)
	}

	// #202: When an older rev has a durable applied record but a higher rev was
	// applied later without one (e.g. by an older binary or after a lost mirror stamp),
	// prefer a verified mirror that matches prop's current (patch_rev, patch_sha,
	// destination) exactly (non-force applied only; live revert still checks post_sha).
	loadExactCurrentRevMirror := func() (revertSnapshot, bool) {
		if prop.Status != "applied" || force || strings.TrimSpace(prop.PatchSHA) == "" {
			return revertSnapshot{}, false
		}
		m, mpath, merr := e.loadSnapshotMirrorExactRevWithPath(prop.ProposalID, propRev)
		if merr != nil {
			recordCorrupt(fmt.Errorf("load snapshot mirror: %w", merr))
			return revertSnapshot{}, false
		}
		if m == nil || strings.Contains(filepath.Base(mpath), "--pre-revert-") {
			return revertSnapshot{}, false
		}
		mRev := snapshotMirrorEffectiveRev(*m, filepath.Base(mpath))
		if mRev != propRev && !(mRev == 0 && propRev <= 1) {
			return revertSnapshot{}, false
		}
		if !strings.EqualFold(strings.TrimSpace(m.PatchSHA), strings.TrimSpace(prop.PatchSHA)) {
			return revertSnapshot{}, false
		}
		if !snapshotMatchesDestination(m.RootID, m.RelPath, prop) {
			return revertSnapshot{}, false
		}
		s, verr := mirrorToVerifiedSnap(m)
		if verr != nil {
			recordCorrupt(verr)
			return revertSnapshot{}, false
		}
		return s, true
	}

	// Inspect pre-apply mirrors on disk once for durable applied proof (AppliedAt != "").
	allMirrors, mirrorLoadErrs := e.listPreApplySnapshotMirrorsForProposal(prop.ProposalID)
	for _, me := range mirrorLoadErrs {
		recordCorrupt(me)
	}
	var appliedMirrors []fileSnapshotDisk
	for _, m := range allMirrors {
		if strings.TrimSpace(m.AppliedAt) != "" {
			appliedMirrors = append(appliedMirrors, m)
		}
	}

	var authAppliedMirror *fileSnapshotDisk
	ambiguousAppliedMirrors := false
	if len(appliedMirrors) > 0 {
		maxRev := 0
		for _, m := range appliedMirrors {
			if r := max(m.PatchRev, 1); r > maxRev {
				maxRev = r
			}
		}
		var top []fileSnapshotDisk
		for _, m := range appliedMirrors {
			if max(m.PatchRev, 1) == maxRev {
				top = append(top, m)
			}
		}
		if len(top) == 1 {
			m := top[0]
			authAppliedMirror = &m
		} else if len(top) > 1 {
			sameID := true
			for i := 1; i < len(top); i++ {
				if top[i].SnapshotID != top[0].SnapshotID {
					sameID = false
					break
				}
			}
			if sameID {
				m := top[0]
				authAppliedMirror = &m
			} else {
				ambiguousAppliedMirrors = true
			}
		}
	}

	// 0. Durable SQLite "_applied_binding" (preserved across edited proposal .md).
	if binding, hasBinding := extractAppliedBinding(prop.Payload); hasBinding {
		if ambiguousAppliedMirrors {
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: multiple conflicting applied snapshot mirrors exist", memory.ErrConflict, prop.ProposalID)
		}
		// #202: Higher-rev exact mirror (same rev, patch_sha, destination) beats an older binding.
		if binding.PatchRev < propRev {
			if s, ok := loadExactCurrentRevMirror(); ok {
				return s, nil
			}
		}
		if authAppliedMirror != nil && max(authAppliedMirror.PatchRev, 1) > binding.PatchRev &&
			max(authAppliedMirror.PatchRev, 1) == propRev &&
			snapshotMatchesDestination(authAppliedMirror.RootID, authAppliedMirror.RelPath, prop) {
			if s, ok, err := loadVerifiedBoundSnapshot(authAppliedMirror.SnapshotID, max(authAppliedMirror.PatchRev, 1), authAppliedMirror.RootID, authAppliedMirror.RelPath, authAppliedMirror); err != nil {
				return revertSnapshot{}, err
			} else if ok {
				return s, nil
			}
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: applied snapshot %q failed verification (%v)", memory.ErrConflict, prop.ProposalID, authAppliedMirror.SnapshotID, corruptErr)
		}
		matchesProp := binding.PatchRev == propRev && snapshotMatchesDestination(binding.RootID, binding.RelPath, prop)
		if !matchesProp && (force || prop.Status != "applied") {
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: proposal metadata (rev=%d, target=%q) conflicts with durable applied record (rev=%d, target=%s:%s)",
				memory.ErrConflict, prop.ProposalID, propRev, prop.TargetRef, binding.PatchRev, binding.RootID, binding.RelPath)
		}
		var hint *fileSnapshotDisk
		if authAppliedMirror != nil && authAppliedMirror.SnapshotID == binding.SnapshotID {
			hint = authAppliedMirror
		}
		if s, ok, err := loadVerifiedBoundSnapshot(binding.SnapshotID, binding.PatchRev, binding.RootID, binding.RelPath, hint); err != nil {
			return revertSnapshot{}, err
		} else if ok {
			return s, nil
		}
		if corruptErr != nil {
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: %v", memory.ErrConflict, prop.ProposalID, corruptErr)
		}
		return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: durable applied snapshot %q is missing", memory.ErrConflict, prop.ProposalID, binding.SnapshotID)
	}

	// 0b. Durable applied mirror(s) on disk (AppliedAt != "") on fresh/rebuilt DBs.
	if ambiguousAppliedMirrors {
		return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: multiple conflicting applied snapshot mirrors exist", memory.ErrConflict, prop.ProposalID)
	}
	if authAppliedMirror != nil {
		mRev := max(authAppliedMirror.PatchRev, 1)
		// #202: Higher-rev exact mirror (same rev, patch_sha, destination) beats an older stamped mirror.
		if mRev < propRev {
			if s, ok := loadExactCurrentRevMirror(); ok {
				return s, nil
			}
		}
		matchesProp := mRev == propRev && snapshotMatchesDestination(authAppliedMirror.RootID, authAppliedMirror.RelPath, prop)
		if !matchesProp && (force || prop.Status != "applied") {
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: proposal metadata (rev=%d, target=%q) conflicts with durable applied snapshot mirror %q (rev=%d, target=%s:%s)",
				memory.ErrConflict, prop.ProposalID, propRev, prop.TargetRef, authAppliedMirror.SnapshotID, mRev, authAppliedMirror.RootID, authAppliedMirror.RelPath)
		}
		if s, ok, err := loadVerifiedBoundSnapshot(authAppliedMirror.SnapshotID, mRev, authAppliedMirror.RootID, authAppliedMirror.RelPath, authAppliedMirror); err != nil {
			return revertSnapshot{}, err
		} else if ok {
			return s, nil
		}
		if corruptErr != nil {
			return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: %v", memory.ErrConflict, prop.ProposalID, corruptErr)
		}
		return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: durable applied snapshot %q failed verification", memory.ErrConflict, prop.ProposalID, authAppliedMirror.SnapshotID)
	}

	dbSnapValid := func(snapID, rootID, relPath string) bool {
		if !snapshotMatchesDestination(rootID, relPath, prop) {
			return false
		}
		if mRev, found := e.findMirrorRevForSnapshotID(snapID, prop.ProposalID); found && mRev > 0 && mRev != propRev {
			return false
		}
		return true
	}

	// 1. Legacy exact (patch_rev, patch_sha) mirror on disk.
	if mirror, merr := e.loadSnapshotMirrorForProposal(prop.ProposalID, propRev, prop.PatchSHA); merr != nil {
		recordCorrupt(fmt.Errorf("load snapshot mirror: %w", merr))
	} else if mirror != nil && snapshotMatchesDestination(mirror.RootID, mirror.RelPath, prop) {
		if s, verr := mirrorToVerifiedSnap(mirror); verr == nil {
			return s, nil
		} else {
			recordCorrupt(verr)
		}
	}

	// 2. Explicit prop.SnapshotID in SQLite (verified for destination, rev, and digest).
	if prop.SnapshotID != "" {
		var s revertSnapshot
		var existedInt int
		err := e.handles.RO.QueryRowContext(ctx, `
			SELECT snapshot_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content
			FROM file_snapshots
			WHERE snapshot_id = ?`, prop.SnapshotID).Scan(
			&s.SnapshotID, &s.RootID, &s.RelPath, &existedInt, &s.PreSHA, &s.PostSHA, &s.PreContent,
		)
		if err == nil {
			s.Existed = existedInt == 1
			if dbSnapValid(s.SnapshotID, s.RootID, s.RelPath) {
				if verr := verifySnapshotIntegrity(s.Existed, s.PreSHA, s.PreContent); verr == nil {
					return s, nil
				} else {
					recordCorrupt(fmt.Errorf("sqlite snapshot %q integrity check failed: %w", s.SnapshotID, verr))
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return revertSnapshot{}, err
		}
	}

	// 3. #184: For applied/reverted proposals whose Markdown diff body was edited
	// after apply (same rev + destination), fall back to the exact patch_rev mirror.
	if prop.Status == "applied" || prop.Status == "reverted" {
		if mirror, mirrorPath, merr := e.loadSnapshotMirrorExactRevWithPath(prop.ProposalID, propRev); merr != nil {
			recordCorrupt(fmt.Errorf("load snapshot mirror: %w", merr))
		} else if mirror != nil && !strings.Contains(filepath.Base(mirrorPath), "--pre-revert-") && snapshotMatchesDestination(mirror.RootID, mirror.RelPath, prop) {
			mRev := snapshotMirrorEffectiveRev(*mirror, filepath.Base(mirrorPath))
			if mRev == propRev || (mRev == 0 && propRev <= 1) {
				if s, verr := mirrorToVerifiedSnap(mirror); verr == nil {
					return s, nil
				} else {
					recordCorrupt(verr)
				}
			}
		}
	}

	// 4. Fallback to newest compatible non-pre-revert SQLite snapshot row matching destination & rev.
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT snapshot_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content
		FROM file_snapshots
		WHERE proposal_id = ? AND snapshot_id NOT LIKE 'snap_prerev_%'
		ORDER BY created_at DESC`, prop.ProposalID)
	if err != nil {
		return revertSnapshot{}, err
	}
	defer rows.Close()
	hasUnmatchedDBSnap := false
	for rows.Next() {
		var s revertSnapshot
		var existedInt int
		if serr := rows.Scan(&s.SnapshotID, &s.RootID, &s.RelPath, &existedInt, &s.PreSHA, &s.PostSHA, &s.PreContent); serr != nil {
			return revertSnapshot{}, serr
		}
		s.Existed = existedInt == 1
		if dbSnapValid(s.SnapshotID, s.RootID, s.RelPath) {
			if verr := verifySnapshotIntegrity(s.Existed, s.PreSHA, s.PreContent); verr == nil {
				return s, nil
			} else {
				recordCorrupt(fmt.Errorf("sqlite snapshot %q integrity check failed: %w", s.SnapshotID, verr))
			}
		} else {
			hasUnmatchedDBSnap = true
		}
	}

	if corruptErr != nil {
		return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: %v", memory.ErrConflict, prop.ProposalID, corruptErr)
	}
	// 5. Arch P1: When proposal metadata no longer matches any snapshot and only
	// unapplied/unproven snapshot(s) exist without a durable applied record,
	// fail closed with ErrConflict rather than guessing by live-file hash.
	if prop.Status == "applied" && !force && (len(allMirrors) > 0 || hasUnmatchedDBSnap) {
		return revertSnapshot{}, fmt.Errorf("%w: refusing to revert proposal %q: proposal metadata (rev=%d, target=%q) does not match any snapshot and existing snapshot(s) lack a durable applied record",
			memory.ErrConflict, prop.ProposalID, propRev, prop.TargetRef)
	}
	return revertSnapshot{}, fmt.Errorf("%w: no pre-write snapshot found for proposal %q", memory.ErrNotFound, prop.ProposalID)
}

// resolveRevert performs safe one-step rollback of an applied proposal using
// its pre-write snapshot (from SQLite file_snapshots or proposal_store/snapshots/).
// Unless req.Force is set, it requires status=="applied" and current file SHA == post_sha,
// and always captures a pre-revert safety snapshot before overwriting the file.
func (e *CoreEngine) resolveRevert(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	// #97: Never default missing revert actor to "human".
	actor := strings.TrimSpace(req.Actor)

	// P2a: Keep revert --dry-run strictly read-only (no lockfile, DB sync,
	// Markdown write-back, or audit log mutations).
	var prop memory.Proposal
	var err error
	if req.DryRun {
		// #248 pt 1: Revert dry-run checks store availability & marker health identically to live revert.
		if _, propDir, _, enabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
			return memory.ResolveResponse{}, serr
		} else if enabled {
			if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
				return memory.ResolveResponse{}, aerr
			}
		}
		prop, err = e.loadProposalReadOnly(ctx, req.ProposalID, !req.SkipSync)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
	} else {
		if e.handles == nil || e.handles.RW == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: engine is opened read-only", memory.ErrForbidden)
		}

		// #247 pt 2: Do NOT hold DB .lock while syncing from disk, waiting for
		// targetLock, or writing to proposal_store. Target mutations are
		// serialized by cross-machine targetLock and SQLite commit is guarded by
		// a conditional status WHERE clause.
		// Sync Markdown proposal store first so reverting after a DB rebuild still
		// finds the proposal row and repairs any lagging write-backs (#106).
		// #226 + #228: Always validate store availability & marker identity BEFORE
		// mutating disk or SQLite, even when SkipSync is set.
		if !req.SkipSync {
			rep, serr := e.syncProposalsFromMarkdown(ctx, "")
			if serr != nil {
				return memory.ResolveResponse{}, fmt.Errorf("sync markdown proposals before revert: %w", serr)
			}
			if len(rep.NeedsWriteBack) > 0 {
				_, _ = e.retryPendingWriteBacks(ctx, rep.NeedsWriteBack)
			}
		}
		if _, propDir, _, enabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
			return memory.ResolveResponse{}, serr
		} else if enabled {
			if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
				return memory.ResolveResponse{}, aerr
			}
		}

		prop, err = e.getProposalByID(ctx, req.ProposalID)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
	}
	// #258 pt 6: If a direct-apply revising an open proposal was killed after
	// writing the target file and before SQLite commit, allow `resolve <pid> --revert`
	// to cleanly drop the half-done apply and restore the exact earlier bytes from
	// the unapplied pre-apply snapshot mirror (keeping earlier bytes recoverable).
	var halfDoneMirror *fileSnapshotDisk
	var halfDoneMirrorPath string
	var snap revertSnapshot
	if !req.Force && prop.Status != "applied" {
		if prop.Status == "pending" || prop.Status == "contested" {
			if m, mpath := e.findUnappliedMirrorForProposal(prop.ProposalID, max(prop.PatchRev, 1)); m != nil {
				if decodedPre, derr := decodeAndVerifySnapshotMirror(*m); derr == nil {
					halfDoneMirror = m
					halfDoneMirrorPath = mpath
					snap = revertSnapshot{
						SnapshotID: m.SnapshotID,
						RootID:     m.RootID,
						RelPath:    cleanRelPath(m.RelPath),
						Existed:    m.Existed,
						PreSHA:     m.PreSHA,
						PostSHA:    m.PostSHA,
						PreContent: decodedPre,
					}
				}
			}
		}
		if halfDoneMirror == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to revert proposal %q with status %q (expected \"applied\"); human review required before overriding", memory.ErrConflict, prop.ProposalID, prop.Status)
		}
	} else {
		snap, err = e.selectRevertSnapshot(ctx, prop, req.Force)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
	}
	snapID := snap.SnapshotID
	rootID := snap.RootID
	relPath := snap.RelPath
	existed := snap.Existed
	preSHA := snap.PreSHA
	postSHA := snap.PostSHA
	preContent := snap.PreContent

	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if root.Status != "active" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to revert inside disabled root %q", memory.ErrForbidden, root.RootID)
	}
	if root.AccessMode == "scan_only" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to revert inside scan_only root %q", memory.ErrForbidden, root.RootID)
	}
	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if oerr := e.checkMostSpecificRoot(ctx, root, confined); oerr != nil {
		return memory.ResolveResponse{}, oerr
	}

	// #210 & #220: Acquire per-target atomic lock before reading/writing the
	// target file so concurrent writes/applies/reverts cannot race past post_sha.
	var targetLock *fsutil.DirLock
	if !req.DryRun {
		var lerr error
		targetLock, lerr = e.acquireCrossMachineTargetLockHandle(ctx, root.RootID, relPath, actor)
		if lerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: acquire target revert lock: %v", memory.ErrConflict, lerr)
		}
		defer func() { _ = targetLock.Unlock() }()

		propLock, plerr := e.acquireCrossMachineProposalLockHandle(ctx, req.ProposalID, defaultActor(actor))
		if plerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: acquire proposal lock for revert: %v", memory.ErrConflict, plerr)
		}
		defer func() { _ = propLock.Unlock() }()

		// #254 pt 1: Re-read this proposal from disk/DB AFTER acquiring targetLock
		// + proposalLock so two concurrent reverts (on the same DB or across two
		// machines) never both observe status="applied", overwrite resolved_by/note,
		// or emit duplicate pre-revert mirrors and events.
		if !req.SkipSync {
			if serr := e.syncSingleProposalFromDisk(ctx, req.ProposalID); serr != nil {
				return memory.ResolveResponse{}, fmt.Errorf("sync proposal %q under revert lock: %w", req.ProposalID, serr)
			}
		}
		freshProp, gerr := e.getProposalByID(ctx, req.ProposalID)
		if gerr != nil {
			return memory.ResolveResponse{}, gerr
		}
		prop = freshProp
		if !req.Force && prop.Status != "applied" && halfDoneMirror == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing to revert proposal %q with status %q (expected \"applied\"); human review required before overriding", memory.ErrConflict, prop.ProposalID, prop.Status)
		}
		if halfDoneMirror != nil && prop.Status != "pending" && prop.Status != "contested" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q changed status to %q while acquiring revert lock", memory.ErrConflict, prop.ProposalID, prop.Status)
		}
	}

	// #100 & #97: Enforce actor & full policy gate on revert (path rules,
	// default-deny, Tier 2 protected/human_only, guardian_live_apply, and
	// guardian-only-reverts-guardian-applied).
	isHuman := false
	switch root.PromotionPolicy {
	case "read_only":
		return memory.ResolveResponse{}, fmt.Errorf("%w: root %q has promotion_policy=\"read_only\"; filesystem reverts are forbidden", memory.ErrForbidden, root.RootID)
	case "pr_only":
		return memory.ResolveResponse{}, fmt.Errorf("%w: root %q has promotion_policy=\"pr_only\"; direct filesystem reverts are forbidden", memory.ErrForbidden, root.RootID)
	case "guardian":
		if isAdapterDefaultActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: explicit non-default actor is required to revert proposals on guardian root %q (pass --actor or set SIDERA_ACTOR)", memory.ErrForbidden, root.RootID)
		}
		isHuman = e.isHumanActor(actor)
		if !isHuman {
			if !e.cfg.Lifecycle.GuardianLiveApply && !req.DryRun {
				return memory.ResolveResponse{}, fmt.Errorf("%w: guardian_live_apply is disabled in config; ask the operator to enable lifecycle.guardian_live_apply: true or revert as a configured governance.human_actors identity", memory.ErrForbidden)
			}
			if req.Force {
				return memory.ResolveResponse{}, fmt.Errorf("%w: --force on revert on guardian root %q requires a configured human_actors identity", memory.ErrForbidden, root.RootID)
			}
			// #234 & #235 (Decision 9): Non-human sessions may revert any non-human
			// applied change (including their own or unattributed applies), but
			// NEVER a change applied by a human operator!
			appliedBy := strings.TrimSpace(prop.AppliedBy)
			if e.isHumanActor(appliedBy) || strings.EqualFold(appliedBy, "human") {
				if !req.DryRun {
					_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_revert", "proposal", prop.ProposalID, actor,
						map[string]any{"applied_by": appliedBy, "target_ref": prop.TargetRef},
						map[string]any{"reason": "non-human actor cannot revert human-applied proposal"},
					)
				}
				return memory.ResolveResponse{}, fmt.Errorf("%w: non-human actor %q cannot revert proposal %q applied by human operator %q", memory.ErrForbidden, actor, prop.ProposalID, appliedBy)
			}
		}
	case "human_review":
		// #155b + #161: Require a configured governance.human_actors identity (check before guardian substrings).
		if !e.isHumanActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: human_review root %q requires a configured governance.human_actors identity to revert (refused actor %q)", memory.ErrForbidden, root.RootID, actor)
		}
		isHuman = true
	case "auto":
		if isAdapterDefaultActor(actor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: explicit non-default actor is required to revert proposals on auto root %q", memory.ErrForbidden, root.RootID)
		}
		isHuman = e.isHumanActor(actor)
	default:
		return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported promotion_policy %q on root %q", memory.ErrForbidden, root.PromotionPolicy, root.RootID)
	}

	// P0-a + symlink defense: Hard-refuse writes to any path excluded by
	// root.ExcludePaths (lexical OR symlink-resolved), Sidera's own control plane,
	// or any symlink component on guardian roots.
	blockPolicy := !isHuman
	rejectSymlink := root.PromotionPolicy == "guardian"
	if xerr := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, blockPolicy, rejectSymlink); xerr != nil {
		if !req.DryRun {
			_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_excluded", "proposal", prop.ProposalID, defaultActor(actor),
				map[string]any{"target_ref": prop.TargetRef, "rel_path": relPath, "resolved_rel": resolvedRel, "has_symlink": hasSymlink},
				map[string]any{"reason": xerr.Error()},
			)
		}
		return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, xerr)
	}

	// #100, #234, #235: On guardian roots, non-human revert evaluates the full
	// policy (deny, protected/human_only, require_review + allow_actors +
	// allow_declared_reasons). Maintenance actors may revert on open and
	// require_review paths; workers may revert wherever their write would apply
	// directly (open paths, or require_review paths matching allow_actors or an
	// accepted declared_reason).
	if root.PromotionPolicy == "guardian" && !isHuman {
		pol, perr := LoadPolicy(root.AbsPath, root.PolicyFile)
		if perr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("load policy for root %q: %w", root.RootID, perr)
		}
		rule, rerr := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, "modify", true)
		if rerr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: revert refused by policy: %v", memory.ErrForbidden, rerr)
		}
		if rule.Protected || rule.HumanOnly {
			if !req.DryRun {
				_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_protected", "proposal", prop.ProposalID, actor,
					map[string]any{"target_ref": prop.TargetRef, "op": "revert"},
					map[string]any{"reason": "protected/human_only path cannot be reverted by non-human"},
				)
			}
			return memory.ResolveResponse{}, fmt.Errorf("%w: refusing non-human revert on Tier 2 protected/human_only path %q: human operator required", memory.ErrForbidden, relPath)
		}
		if rule.RequireReview && !e.isCurationAuthorized(actor) {
			declReason := strings.ToLower(strings.TrimSpace(req.DeclaredReason))
			if declReason != "" && !isValidDeclaredReason(declReason) {
				return memory.ResolveResponse{}, fmt.Errorf("%w: unsupported declared_reason %q (expected human_approved or high_confidence)", memory.ErrInvalidInput, req.DeclaredReason)
			}
			permitted := rule.AllowsActor(actor) || (declReason != "" && rule.AllowsDeclaredReason(declReason))
			if !permitted {
				if !req.DryRun {
					_ = e.logAudit(ctx, e.handles.RW, "proposal.blocked_revert", "proposal", prop.ProposalID, actor,
						map[string]any{"target_ref": prop.TargetRef, "op": "revert"},
						map[string]any{"reason": "path requires review; worker revert not permitted"},
					)
				}
				return memory.ResolveResponse{}, fmt.Errorf("%w: worker %q cannot revert review-gated path %q without allow_actors or an accepted declared_reason", memory.ErrForbidden, actor, relPath)
			}
		}
	} else if hasSymlink && root.PolicyFile != "" {
		if pol, perr := LoadPolicy(root.AbsPath, root.PolicyFile); perr == nil {
			rule, rerr := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, "modify", root.PromotionPolicy == "guardian")
			if rerr != nil || ((rule.Protected || rule.HumanOnly) && !isHuman) {
				return memory.ResolveResponse{}, fmt.Errorf("%w: refusing revert through symlink %q -> %q into protected/disallowed policy path", memory.ErrForbidden, relPath, resolvedRel)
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
	// #241 pt 2 & #254 pt 2: Allow completing a killed/interrupted revert without
	// --force ONLY when disk already matches pre-state AND we have proof of an
	// earlier started revert of this exact proposal (a matching pre-revert
	// snapshot mirror or local pending-revert marker) with no later applied op
	// on the same target. A later ordinary write that happened to restore the
	// same bytes (or delete an added file) is still refused as diverged!
	diskMatchesPreState := (existed && curExisted && strings.EqualFold(curSHA, preSHA)) || (!existed && !curExisted)
	existingPreRev, _ := e.findMatchingPreRevertMirror(prop.ProposalID, postSHA, preSHA)
	if existingPreRev == nil && diskMatchesPreState {
		existingPreRev = e.loadLocalPendingRevert(ctx, prop.ProposalID, postSHA, preSHA)
	}
	alreadyAtPreState := diskMatchesPreState && existingPreRev != nil && !e.hasLaterAppliedOpForTarget(ctx, prop)
	if !req.Force && curSHA != postSHA && !alreadyAtPreState {
		return memory.ResolveResponse{}, fmt.Errorf(
			"%w: refusing to revert %q: target file %q diverged after apply (current_sha=%q != post_sha=%q); human review required before overriding",
			memory.ErrConflict, req.ProposalID, relPath, curSHA, postSHA,
		)
	}

	// #101 & #173c: Honor dry_run on revert too, surfacing live_apply_blocked
	// when a non-human guardian dry-run runs with guardian_live_apply=false.
	if req.DryRun {
		dryMeta := map[string]any{
			"would_status":     "reverted",
			"current_sha":      curSHA,
			"post_sha":         postSHA,
			"restore_sha":      preSHA,
			"restored_existed": existed,
		}
		if alreadyAtPreState {
			dryMeta["already_at_pre_state"] = true
		}
		if root.PromotionPolicy == "guardian" && !isHuman && !e.cfg.Lifecycle.GuardianLiveApply {
			dryMeta["live_apply_blocked"] = true
			dryMeta["live_apply_hint"] = "lifecycle.guardian_live_apply is false; live guardian revert is blocked until enabled or run by a configured human_actors identity"
		}
		return memory.ResolveResponse{
			Status:      "dry_run",
			DryRun:      true,
			Proposal:    &prop,
			WrittenPath: confined,
			SnapshotID:  snapID,
			Meta:        e.attachConfigMeta(dryMeta),
		}, nil
	}

	auditActor := defaultActor(actor)
	nowStr := e.nowRFC3339Nano()
	opID := e.newID("op")

	// #220 pt 4, #252, #254 pt 3: Verify lock ownership AND revalidate target
	// confinement, exclusions (honoring blockPolicy = !isHuman so a human can
	// revert a human-applied policy-file change), and disk state BEFORE writing
	// any pre-revert mirror or mutating disk!
	if oerr := targetLock.VerifyOwnership(); oerr != nil {
		return memory.ResolveResponse{}, fmt.Errorf("%w: %v", memory.ErrConflict, oerr)
	}
	if verr := e.revalidateTargetBeforeMutation(root, relPath, confined, curExisted, curSHA, blockPolicy, root.PromotionPolicy == "guardian"); verr != nil {
		return memory.ResolveResponse{}, verr
	}

	preRevSnapID := e.newID("snap_prerev")
	preRevMirrorPath := ""
	preRevExisted := curExisted
	preRevPreSHA := curSHA
	preRevBytes := curBytes
	wroteLocalPendingRev := false
	if alreadyAtPreState && existingPreRev != nil {
		// Reuse the interrupted revert's existing pre-revert snapshot mirror so
		// completing it never leaves a duplicate second mirror (#254 pt 1-2).
		if existingPreRev.SnapshotID != "" {
			preRevSnapID = existingPreRev.SnapshotID
		}
		preRevExisted = existingPreRev.Existed
		preRevPreSHA = existingPreRev.PreSHA
		if decoded, derr := base64.StdEncoding.DecodeString(existingPreRev.PreContentB64); derr == nil {
			preRevBytes = decoded
		}
	} else {
		snapRec := fileSnapshotDisk{
			SnapshotID:    preRevSnapID,
			ProposalID:    req.ProposalID,
			RootID:        root.RootID,
			RelPath:       relPath,
			Existed:       curExisted,
			PreSHA:        curSHA,
			PostSHA:       preSHA,
			PreContentB64: base64.StdEncoding.EncodeToString(curBytes),
			CreatedAt:     nowStr,
		}
		mp, merr := e.writePreRevertSnapshotMirror(snapRec)
		if merr != nil {
			return memory.ResolveResponse{}, fmt.Errorf("write pre-revert safety snapshot mirror: %w", merr)
		}
		preRevMirrorPath = mp
		if mp == "" {
			e.saveLocalPendingRevert(ctx, snapRec)
			wroteLocalPendingRev = true
		}
	}

	cleanupPreRevMirror := func() {
		if preRevMirrorPath != "" {
			_ = os.Remove(preRevMirrorPath)
		}
		if wroteLocalPendingRev {
			e.clearLocalPendingRevert(ctx, req.ProposalID)
		}
	}
	rollbackRevertDisk := func() {
		if alreadyAtPreState {
			return
		}
		var restoreErr error
		if curExisted {
			if derr := fsutil.EnsureDir(filepath.Dir(confined), 0o755); derr != nil {
				restoreErr = derr
			} else {
				restoreErr = atomicWriteFile(confined, curBytes, 0o644)
			}
		} else {
			if rerr := os.Remove(confined); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				restoreErr = rerr
			}
		}
		if restoreErr == nil {
			cleanupPreRevMirror()
		}
	}

	if !alreadyAtPreState {
		if existed {
			if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
				cleanupPreRevMirror()
				return memory.ResolveResponse{}, err
			}
			if err := atomicWriteFile(confined, preContent, 0o644); err != nil {
				cleanupPreRevMirror()
				return memory.ResolveResponse{}, fmt.Errorf("restore snapshot bytes: %w", err)
			}
		} else {
			if err := os.Remove(confined); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanupPreRevMirror()
				return memory.ResolveResponse{}, fmt.Errorf("remove added file on revert: %w", err)
			}
		}
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curExistedInt := 0
	if preRevExisted {
		curExistedInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(snapshot_id) DO NOTHING`,
		preRevSnapID, req.ProposalID, root.RootID, relPath, curExistedInt, preRevPreSHA, preSHA, preRevBytes, nowStr,
	); err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, fmt.Errorf("insert pre-revert snapshot: %w", err)
	}

	opSeq, prevOpID := e.allocateTargetOpSeq(ctx, tx, root.RootID, relPath, opID)
	revPayload := make(map[string]any, len(prop.Payload)+4)
	for k, v := range prop.Payload {
		revPayload[k] = v
	}
	revPayload["reverted_at"] = nowStr
	revPayload["op_id"] = opID
	if opSeq > 0 {
		revPayload["op_seq"] = opSeq
	}
	if prevOpID != "" {
		revPayload["prev_op_id"] = prevOpID
	}
	forceInt := 0
	if req.Force || halfDoneMirror != nil {
		forceInt = 1
	}
	if halfDoneMirror != nil {
		// Record the half-done mirror's pre-apply snapshot in local SQLite too so
		// earlier bytes remain queryable via file_snapshots (#258 pt 6).
		hdExInt := 0
		if existed {
			hdExInt = 1
		}
		_, _ = tx.ExecContext(ctx, `
			INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(snapshot_id) DO NOTHING`,
			snapID, req.ProposalID, root.RootID, relPath, hdExInt, preSHA, postSHA, preContent, halfDoneMirror.CreatedAt,
		)
	}
	revReason := req.Reason
	if halfDoneMirror != nil && strings.TrimSpace(revReason) == "" {
		revReason = fmt.Sprintf("reverted half-done apply from snapshot mirror %s", halfDoneMirror.SnapshotID)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'reverted', payload_json = ?, resolved_at = ?, resolved_by = ?, resolution_note = ?
		WHERE proposal_id = ? AND (? = 1 OR status = 'applied')`,
		marshalJSONString(revPayload, "{}"), nowStr, auditActor, revReason, req.ProposalID, forceInt,
	)
	if err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q is no longer in status 'applied' during revert commit", memory.ErrConflict, req.ProposalID)
	}
	if err := e.logAudit(ctx, tx, "proposal.revert", "proposal", req.ProposalID, auditActor,
		map[string]any{"snapshot_id": snapID, "pre_revert_snapshot_id": preRevSnapID, "pre_revert_sha": curSHA, "force": req.Force},
		map[string]any{"status": "reverted", "restored_existed": existed, "restored_sha": preSHA, "reason": req.Reason},
	); err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	if _, _, _, evEnabled, evErr := e.resolveEventsDir(); evErr == nil && evEnabled {
		if err := e.enqueueWatchEventsTx(ctx, tx, []memory.WatchEvent{{
			EventID:    e.newID("ev"),
			Kind:       "proposal_reverted",
			ProposalID: req.ProposalID,
			TargetRef:  prop.TargetRef,
			Actor:      actor,
			Summary:    req.Reason,
			CreatedAt:  nowStr,
		}}); err != nil {
			rollbackRevertDisk()
			return memory.ResolveResponse{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		rollbackRevertDisk()
		return memory.ResolveResponse{}, err
	}
	e.clearLocalPendingRevert(ctx, req.ProposalID)
	if halfDoneMirrorPath != "" {
		// Move the consumed unapplied mirror aside so future writes to this
		// proposal/target never collide on it while keeping bytes archived (#258 pt 6).
		_ = os.Rename(halfDoneMirrorPath, halfDoneMirrorPath+".reverted")
	}

	if existed {
		e.reindexSingleTargetBestEffortWithPre(ctx, root, relPath, confined, curBytes, curExisted, true)
	} else {
		e.deleteRemovedTarget(ctx, root.RootID, relPath)
	}

	updated, err := e.getProposalByID(ctx, req.ProposalID)
	if err != nil {
		return memory.ResolveResponse{
			Status:      "reverted_unsynced",
			WrittenPath: confined,
			SnapshotID:  snapID,
			AffectedIDs: []string{req.ProposalID},
			Meta: e.attachConfigMeta(map[string]any{
				"pre_revert_snapshot_id": preRevSnapID,
				"writeback_error":        err.Error(),
			}),
		}, nil
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		// #106: Surface committed revert whose Markdown write-back failed cleanly
		// as reverted_unsynced (matching applied_unsynced) instead of throwing an error.
		return memory.ResolveResponse{
			Status:      "reverted_unsynced",
			Proposal:    &updated,
			WrittenPath: confined,
			SnapshotID:  snapID,
			AffectedIDs: []string{req.ProposalID},
			Meta: e.attachConfigMeta(map[string]any{
				"pre_revert_snapshot_id": preRevSnapID,
				"writeback_error":        merr.Error(),
			}),
		}, nil
	}
	evCtx, evCancel := context.WithTimeout(context.Background(), watchEventImmediateWindow)
	_ = e.flushPendingWatchEventsBounded(evCtx, false)
	evCancel()
	return memory.ResolveResponse{
		Status:      "reverted",
		Proposal:    &updated,
		WrittenPath: confined,
		SnapshotID:  snapID,
		AffectedIDs: []string{req.ProposalID},
		Meta: e.attachConfigMeta(map[string]any{
			"pre_revert_snapshot_id": preRevSnapID,
		}),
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
		return memory.ResolveResponse{}, fmt.Errorf("%w: merge_memories proposal %q has no actionable payload (requires keep_id plus supersede_ids or merged_summary)", memory.ErrInvalidInput, prop.ProposalID)
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// #84: Verify keep_id exists and is active/candidate before mutating anything.
	keepMem, err := e.getMemoryByIDTx(ctx, tx, keepID)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if keepMem == nil {
		return memory.ResolveResponse{}, fmt.Errorf("%w: keep_id memory %q not found", memory.ErrNotFound, keepID)
	}
	if keepMem.Status != "active" && keepMem.Status != "candidate" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: cannot merge into keep_id memory %q with status %q (expected active or candidate)", memory.ErrConflict, keepID, keepMem.Status)
	}

	// #84: Verify every supersede_id exists and is active/candidate (never re-point already-superseded rows).
	for _, sid := range supersedeIDs {
		sm, serr := e.getMemoryByIDTx(ctx, tx, sid)
		if serr != nil {
			return memory.ResolveResponse{}, serr
		}
		if sm == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: supersede_id memory %q not found", memory.ErrNotFound, sid)
		}
		if sm.Status != "active" && sm.Status != "candidate" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: cannot supersede memory %q with status %q (expected active or candidate)", memory.ErrConflict, sid, sm.Status)
		}
	}

	if hasSummary && strings.TrimSpace(newSummary) != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET summary = ?, updated_at = ? WHERE id = ? AND status IN ('active', 'candidate')`, newSummary, nowStr, keepID); err != nil {
			return memory.ResolveResponse{}, err
		}
	}

	for _, sid := range supersedeIDs {
		res, err := tx.ExecContext(ctx, `
			UPDATE memories SET status = 'superseded', valid_until = ?, superseded_by = ?, updated_at = ?
			WHERE id = ? AND status IN ('active', 'candidate')`,
			nowStr, keepID, nowStr, sid,
		)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return memory.ResolveResponse{}, fmt.Errorf("%w: memory %q is no longer active/candidate", memory.ErrConflict, sid)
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
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q (rev %d) is no longer open (concurrent update)", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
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
	// #215: Dry-run and live approve run the exact same validation checks on
	// every flag_suspect proposal (payload.archive, target memory existence,
	// and active/candidate status).
	archive, ok := prop.Payload["archive"].(bool)
	if !ok || !archive {
		return memory.ResolveResponse{}, fmt.Errorf("%w: flag_suspect proposal %q has no actionable payload (set payload.archive=true to archive target memory; for documents use 'sidera reflect feedback --signal misleading')", memory.ErrInvalidInput, prop.ProposalID)
	}

	if req.DryRun {
		before, err := e.getMemoryByID(ctx, prop.TargetRef)
		if err != nil {
			return memory.ResolveResponse{}, err
		}
		if before == nil {
			return memory.ResolveResponse{}, fmt.Errorf("%w: memory %q not found", memory.ErrNotFound, prop.TargetRef)
		}
		if before.Status != "active" && before.Status != "candidate" {
			return memory.ResolveResponse{}, fmt.Errorf("%w: cannot archive memory %q with status %q (expected active or candidate)", memory.ErrConflict, prop.TargetRef, before.Status)
		}
		return memory.ResolveResponse{
			Status:      "dry_run",
			DryRun:      true,
			Proposal:    &prop,
			AffectedIDs: []string{prop.TargetRef},
			Meta:        e.attachConfigMeta(map[string]any{"would_status": "applied"}),
		}, nil
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// #84: Only active or candidate memories may be archived via flag_suspect
	// (never overwrite a superseded memory to archived, which would allow restore
	// to resurrect a second active copy!).
	before, err := e.getMemoryByIDTx(ctx, tx, prop.TargetRef)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if before == nil {
		return memory.ResolveResponse{}, fmt.Errorf("%w: memory %q not found", memory.ErrNotFound, prop.TargetRef)
	}
	if before.Status != "active" && before.Status != "candidate" {
		return memory.ResolveResponse{}, fmt.Errorf("%w: cannot archive memory %q with status %q (expected active or candidate)", memory.ErrConflict, prop.TargetRef, before.Status)
	}

	res, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'archived', updated_at = ? WHERE id = ? AND status IN ('active', 'candidate')`, nowStr, prop.TargetRef)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ResolveResponse{}, fmt.Errorf("%w: memory %q is no longer active/candidate", memory.ErrConflict, prop.TargetRef)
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
		return memory.ResolveResponse{}, fmt.Errorf("%w: proposal %q (rev %d) is no longer open (concurrent update)", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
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

// reconcileAppliedFromMirror finishes committing a proposal whose target file
// already matches an existing pre-apply snapshot mirror's post_sha (#56).
func (e *CoreEngine) reconcileAppliedFromMirror(ctx context.Context, prop memory.Proposal, mirror fileSnapshotDisk, actor string) error {
	nowStr := e.nowRFC3339Nano()
	opID := e.newID("op")
	preBytes, derr := decodeAndVerifySnapshotMirror(mirror)
	if derr != nil {
		return fmt.Errorf("%w: refusing to reconcile proposal %q from corrupt snapshot mirror: %v", memory.ErrConflict, prop.ProposalID, derr)
	}
	existedInt := 0
	if mirror.Existed {
		existedInt = 1
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(snapshot_id) DO NOTHING`,
		mirror.SnapshotID, prop.ProposalID, mirror.RootID, cleanRelPath(mirror.RelPath),
		existedInt, mirror.PreSHA, mirror.PostSHA, preBytes, mirror.CreatedAt,
	); err != nil {
		return err
	}
	binding := appliedProposalBinding{
		SnapshotID: mirror.SnapshotID,
		PatchRev:   max(prop.PatchRev, 1),
		PatchSHA:   strings.TrimSpace(mirror.PatchSHA),
		RootID:     mirror.RootID,
		RelPath:    cleanRelPath(mirror.RelPath),
		PostSHA:    mirror.PostSHA,
		AppliedAt:  nowStr,
		AppliedBy:  actor,
	}
	opSeq, prevOpID := e.allocateTargetOpSeq(ctx, tx, binding.RootID, binding.RelPath, opID)
	boundPayload := withAppliedBinding(prop.Payload, binding)
	boundPayload["applied_at"] = nowStr
	boundPayload["op_id"] = opID
	if opSeq > 0 {
		boundPayload["op_seq"] = opSeq
	}
	if prevOpID != "" {
		boundPayload["prev_op_id"] = prevOpID
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', snapshot_id = ?, payload_json = ?, resolved_at = ?, resolved_by = ?, applied_by = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested', 'approved')`,
		mirror.SnapshotID, marshalJSONString(boundPayload, "{}"), nowStr, actor, actor, prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: proposal %q (rev %d) is no longer open", memory.ErrConflict, prop.ProposalID, prop.PatchRev)
	}
	for _, memID := range prop.EvidenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET status = 'promoted', updated_at = ? WHERE id = ?`, nowStr, memID); err != nil {
			return err
		}
	}
	if err := e.logAudit(ctx, tx, "proposal.reconcile_apply", "proposal", prop.ProposalID, actor,
		map[string]any{"status": prop.Status},
		map[string]any{"status": "applied", "snapshot_id": mirror.SnapshotID, "post_sha": mirror.PostSHA, "applied_by": actor},
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// Arch P1: Stamp durable applied proof onto the reconciled mirror after commit.
	_ = e.markSnapshotMirrorApplied(prop.ProposalID, binding.PatchRev, mirror.SnapshotID, nowStr, actor)

	// Refresh target index for the reconciled write (best-effort, matching applyPatchWithSnapshot).
	if root, rerr := e.getRootByID(ctx, mirror.RootID); rerr == nil {
		relPath := cleanRelPath(mirror.RelPath)
		if mirror.PostSHA == "" {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE root_id = ? AND rel_path = ?`, e.nowRFC3339(), root.RootID, relPath)
		} else if confined, _, _, cerr := confinedPathWithRel(root.AbsPath, relPath, true); cerr == nil {
			e.reindexSingleTargetBestEffortWithPre(ctx, root, relPath, confined, preBytes, mirror.Existed, true)
		}
	}

	updated, err := e.getProposalByID(ctx, prop.ProposalID)
	if err != nil {
		return fmt.Errorf("%w: reload reconciled proposal %q: %v", ErrMarkdownWriteBack, prop.ProposalID, err)
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return fmt.Errorf("%w: %v", ErrMarkdownWriteBack, merr)
	}
	return nil
}

func splitTargetRef(prop memory.Proposal) (rootID, relPath string, ok bool) {
	parts := strings.SplitN(prop.TargetRef, ":", 2)
	if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
		rel := cleanRelPath(parts[1])
		if rel != "" && rel != "." {
			return strings.TrimSpace(parts[0]), rel, true
		}
	}
	return "", "", false
}

// hasLaterAppliedOpForTarget reports whether any other currently-applied
// proposal on prop.TargetRef ordered strictly after prop (#254 pt 2).
func (e *CoreEngine) hasLaterAppliedOpForTarget(ctx context.Context, prop memory.Proposal) bool {
	if strings.TrimSpace(prop.TargetRef) == "" {
		return false
	}
	curSeq, curNS, curOpID, curPID := proposalOpOrderKey(prop.Status, prop.ResolvedAt, prop.CreatedAt, prop.Payload, prop.ProposalID)
	seen := make(map[string]bool)
	checkList := func(list []memory.Proposal) bool {
		for _, other := range list {
			if other.ProposalID == prop.ProposalID || other.Status != "applied" || other.TargetRef != prop.TargetRef {
				continue
			}
			if seen[other.ProposalID] {
				continue
			}
			seen[other.ProposalID] = true
			oSeq, oNS, oOpID, oPID := proposalOpOrderKey(other.Status, other.ResolvedAt, other.CreatedAt, other.Payload, other.ProposalID)
			if opOrderAfter(oSeq, oNS, oOpID, oPID, curSeq, curNS, curOpID, curPID) {
				return true
			}
		}
		return false
	}
	if _, propDir, _, enabled, err := e.resolveProposalStoreDirs(""); err == nil && enabled {
		if entries, rerr := os.ReadDir(propDir); rerr == nil {
			fallbackNow := e.nowRFC3339()
			var diskProps []memory.Proposal
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
					continue
				}
				if dp, perr := parseProposalMarkdown(filepath.Join(propDir, ent.Name()), fallbackNow); perr == nil {
					diskProps = append(diskProps, dp)
				}
			}
			if checkList(diskProps) {
				return true
			}
		}
	}
	if e.handles != nil && e.handles.RO != nil {
		if rows, qerr := e.handles.RO.QueryContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE target_ref = ? AND status = 'applied' AND proposal_id != ?`, prop.TargetRef, prop.ProposalID); qerr == nil {
			var dbProps []memory.Proposal
			for rows.Next() {
				if dp, serr := scanProposal(rows); serr == nil {
					dbProps = append(dbProps, dp)
				}
			}
			rows.Close()
			if checkList(dbProps) {
				return true
			}
		}
	}
	return false
}

func localPendingRevertMetaKey(proposalID string) string {
	return "pending_revert:" + strings.TrimSpace(proposalID)
}

func (e *CoreEngine) saveLocalPendingRevert(ctx context.Context, snap fileSnapshotDisk) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(snap.ProposalID) == "" {
		return
	}
	if data, err := json.Marshal(snap); err == nil {
		_, _ = e.handles.RW.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, localPendingRevertMetaKey(snap.ProposalID), string(data))
	}
}

func (e *CoreEngine) loadLocalPendingRevert(ctx context.Context, proposalID, expectedPreSHA, expectedPostSHA string) *fileSnapshotDisk {
	if e.handles == nil || e.handles.RO == nil || strings.TrimSpace(proposalID) == "" {
		return nil
	}
	var raw string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, localPendingRevertMetaKey(proposalID)).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var snap fileSnapshotDisk
	if json.Unmarshal([]byte(raw), &snap) != nil || snap.ProposalID != proposalID {
		return nil
	}
	if !strings.EqualFold(snap.PreSHA, expectedPreSHA) || !strings.EqualFold(snap.PostSHA, expectedPostSHA) {
		return nil
	}
	return &snap
}

func (e *CoreEngine) clearLocalPendingRevert(ctx context.Context, proposalID string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(proposalID) == "" {
		return
	}
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, localPendingRevertMetaKey(proposalID))
}
