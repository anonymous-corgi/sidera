package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// acquireDBLock acquires the local SQLite database file lock (Level 1 in the
// global lock hierarchy: DB .lock -> cross-machine target .lockdir -> shard lock).
// Returns a no-op unlock for in-memory test DBs.
func (e *CoreEngine) acquireDBLock(ctx context.Context) (func() error, error) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		return fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	}
	return func() error { return nil }, nil
}

// acquireCrossMachineTargetLock acquires a per-target atomic mkdir lock under
// <proposal_store>/.locks/ when proposal_store is configured (Level 2 in the
// global lock hierarchy, safe on NFS/SMB/FUSE where flock is unreliable).
// Callers must hold the local DB lock (Level 1) before acquiring this lock so
// Write, Resolve, and Revert follow one deadlock-free lock order.
func (e *CoreEngine) acquireCrossMachineTargetLock(ctx context.Context, rootID, relPath, actor string) (func() error, error) {
	base, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil {
		return nil, err
	}
	if !enabled {
		return func() error { return nil }, nil
	}
	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(rootID) + ":" + cleanRelPath(relPath)
	lockDir := filepath.Join(base, ".locks", sha256Hex([]byte(key))[:24]+".lockdir")
	return fsutil.AcquireDirLock(ctx, lockDir, actor, 45*time.Second)
}

// revalidateTargetBeforeMutation enforces the shared pre-mutation safety checks
// immediately before touching disk across both direct apply and reviewed apply:
// symlink/path confinement stability, root exclusions, and existence/pre_sha
// agreement with the snapshot pre-image.
func (e *CoreEngine) revalidateTargetBeforeMutation(
	root memory.RootEntry,
	relPath, expectedConfined string,
	existed bool,
	expectedPreSHA string,
	blockPolicy, rejectSymlink bool,
) error {
	reConfined, reResolvedRel, reHasSymlink, reErr := confinedPathWithRel(root.AbsPath, relPath, true)
	if reErr != nil {
		return reErr
	}
	if reConfined != expectedConfined {
		return fmt.Errorf("%w: refusing write: target path %q resolved differently before write (%q -> %q)", memory.ErrForbidden, relPath, expectedConfined, reConfined)
	}
	if xerr := e.checkRootWriteExclusion(root, relPath, reResolvedRel, reConfined, reHasSymlink, blockPolicy, rejectSymlink); xerr != nil {
		return fmt.Errorf("%w: %v", memory.ErrForbidden, xerr)
	}
	latestBytes, lrerr := os.ReadFile(expectedConfined)
	latestExisted := lrerr == nil
	if lrerr != nil && !errors.Is(lrerr, os.ErrNotExist) {
		return fmt.Errorf("re-read target file before write: %w", lrerr)
	}
	latestSHA := ""
	if latestExisted {
		latestSHA = sha256Hex(latestBytes)
	}
	if latestExisted != existed || latestSHA != expectedPreSHA {
		return fmt.Errorf("%w: %w: target file %q changed before write (expected pre_sha=%q, found %q)", memory.ErrConflict, ErrNeedsRebase, relPath, expectedPreSHA, latestSHA)
	}
	return nil
}

// resolveWriteDestination resolves (root, relPath) from WriteRequest.
func (e *CoreEngine) resolveWriteDestination(ctx context.Context, rootID, targetPath string) (memory.RootEntry, string, error) {
	tp := strings.TrimSpace(targetPath)
	rid := strings.TrimSpace(rootID)
	if tp == "" {
		return memory.RootEntry{}, "", fmt.Errorf("%w: target_path is required", memory.ErrInvalidInput)
	}
	if rid == "" {
		if parts := strings.SplitN(tp, ":", 2); len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
			rid = strings.TrimSpace(parts[0])
			tp = strings.TrimSpace(parts[1])
		}
	}
	if rid == "" {
		rid = e.unambiguousWriteRootID(ctx)
		if rid == "" {
			return memory.RootEntry{}, "", fmt.Errorf("%w: root_id is required when zero or multiple writable roots exist (pass root_id or 'root_id:rel_path')", memory.ErrInvalidInput)
		}
	}
	root, err := e.getRootByID(ctx, rid)
	if err != nil {
		return memory.RootEntry{}, "", fmt.Errorf("%w: root %q not found", memory.ErrNotFound, rid)
	}
	if root.Status != "active" {
		return memory.RootEntry{}, "", fmt.Errorf("%w: root %q is not active (%s)", memory.ErrForbidden, root.RootID, root.Status)
	}
	if root.AccessMode == "scan_only" || root.PromotionPolicy == "read_only" {
		return memory.RootEntry{}, "", fmt.Errorf("%w: root %q is read-only", memory.ErrForbidden, root.RootID)
	}
	cleanRel := cleanRelPath(tp)
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "../") || cleanRel == ".." || filepath.IsAbs(tp) {
		return memory.RootEntry{}, "", fmt.Errorf("%w: invalid target_path %q", memory.ErrInvalidInput, targetPath)
	}
	return root, cleanRel, nil
}

// evaluateWriteLint checks diff size caps and content safety (secrets, PII,
// prompt injection, hidden Unicode bidi characters) using the exact same linter
// as Resolve.
func evaluateWriteLint(rule EffectiveRule, pd *ParsedDiff, patch string) error {
	if issues := LintPatchWithLimits(pd, patch, rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines); len(issues) > 0 {
		return fmt.Errorf("policy lint failed: %s", strings.Join(issues, "; "))
	}
	return nil
}

// findActorLatestOpenProposal finds the newest pending or contested non-delete
// file_patch proposal authored by actor for targetRef so Write revises it in
// place (#210) instead of creating duplicate open proposals.
func (e *CoreEngine) findActorLatestOpenProposal(ctx context.Context, actor, targetRef string) (*memory.Proposal, error) {
	a := strings.TrimSpace(actor)
	if a == "" {
		return nil, nil
	}
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT `+proposalSelectCols+`
		FROM proposals
		WHERE status IN ('pending', 'contested')
		  AND kind = 'file_patch'
		  AND change_kind != 'delete'
		  AND target_ref = ?
		ORDER BY created_at DESC`, targetRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(p.CreatedBy), a) {
			return &p, nil
		}
	}
	return nil, rows.Err()
}

// Write implements memory.Engine.Write (#210): one unified call for adding or
// updating a document under a writable root. Derives unified diff, change_kind,
// and effective policy rule automatically, enforces atomic per-target locking,
// and either refuses, queues for human/Guardian review, or applies immediately
// with pre-write snapshot, mirror, audit trail, and recall index refresh.
func (e *CoreEngine) Write(ctx context.Context, req memory.WriteRequest) (memory.WriteResponse, error) {
	refused := func(err error) (memory.WriteResponse, error) {
		return memory.WriteResponse{
			Outcome: "refused",
			Reason:  err.Error(),
			DryRun:  req.DryRun,
			Meta:    e.attachConfigMeta(nil),
		}, err
	}

	// 1. Target & root checks (always first — same in live and dry-run).
	root, relPath, err := e.resolveWriteDestination(ctx, req.RootID, req.TargetPath)
	if err != nil {
		return refused(err)
	}
	isGuardianRoot := root.PromotionPolicy == "guardian"

	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}
	if err := e.checkMostSpecificRoot(ctx, root, confined); err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}
	if err := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, isGuardianRoot, isGuardianRoot); err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}

	pol, err := LoadPolicy(root.AbsPath, root.PolicyFile)
	if err != nil {
		return refused(err)
	}

	// Pre-check policy deny before content/base checks so denied targets always refuse first.
	if _, err := pol.ResolveRuleForDualPaths(relPath, resolvedRel, "", "modify", isGuardianRoot); err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}

	// 2. Input validation (refused before recording anything).
	if len(req.Content) == 0 {
		return refused(fmt.Errorf("%w: empty content is refused (deletes must use reflect propose --change-kind delete)", memory.ErrInvalidInput))
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		return refused(fmt.Errorf("%w: summary is required", memory.ErrInvalidInput))
	}
	declaredReason := strings.ToLower(strings.TrimSpace(req.Reason))
	if declaredReason != "" && !isValidDeclaredReason(declaredReason) {
		return refused(fmt.Errorf("%w: unsupported declared reason %q (expected human_approved or high_confidence)", memory.ErrInvalidInput, req.Reason))
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "agent"
	}

	// 3. Acquire locks in the global deadlock-free order on live calls:
	//    Level 1 (local DB .lock) -> Level 2 (cross-machine target .lockdir).
	//    Matching Resolve/Revert eliminates both SQLite-only self-deadlock and
	//    shared-store AB/BA lock-order inversion (Arch P1 #2).
	if !req.DryRun {
		if e.handles == nil || e.handles.RW == nil {
			return refused(fmt.Errorf("%w: engine is opened read-only", memory.ErrForbidden))
		}
		unlockDB, lerr := e.acquireDBLock(ctx)
		if lerr != nil {
			return refused(fmt.Errorf("%w: acquire db lock: %v", memory.ErrConflict, lerr))
		}
		defer func() { _ = unlockDB() }()

		unlockTarget, terr := e.acquireCrossMachineTargetLock(ctx, root.RootID, relPath, actor)
		if terr != nil {
			return refused(fmt.Errorf("%w: acquire target write lock: %v", memory.ErrConflict, terr))
		}
		defer func() { _ = unlockTarget() }()
	}

	// 4. Inspect target file on disk & enforce base_sha + non-noop invariants.
	var curBytes []byte
	existed := false
	perm := os.FileMode(0o644)
	if st, serr := os.Stat(confined); serr == nil {
		if st.IsDir() {
			return refused(fmt.Errorf("%w: target path %q is a directory", memory.ErrInvalidInput, relPath))
		}
		existed = true
		if st.Mode().Perm() != 0 {
			perm = st.Mode().Perm()
		}
		curBytes, err = os.ReadFile(confined)
		if err != nil {
			return refused(fmt.Errorf("read target %q: %w", relPath, err))
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return refused(fmt.Errorf("stat target %q: %w", relPath, serr))
	}

	reqBaseSHA := strings.TrimSpace(req.BaseSHA)
	actualBaseSHA := ""
	if existed {
		actualBaseSHA = sha256Hex(curBytes)
		if reqBaseSHA == "" {
			return refused(fmt.Errorf("%w: base_sha is required when updating existing file %q (current sha256: %s)", memory.ErrInvalidInput, relPath, actualBaseSHA))
		}
		if !strings.EqualFold(reqBaseSHA, actualBaseSHA) {
			return refused(fmt.Errorf("%w: base_sha mismatch for %q (got %s, disk has %s; re-read file and retry)", memory.ErrConflict, relPath, reqBaseSHA, actualBaseSHA))
		}
	} else if reqBaseSHA != "" {
		return refused(fmt.Errorf("%w: base_sha must be omitted when creating new file %q", memory.ErrInvalidInput, relPath))
	}

	newBytes := []byte(req.Content)
	if existed && bytes.Equal(curBytes, newBytes) {
		return refused(fmt.Errorf("%w: no change (new content equals file on disk)", memory.ErrInvalidInput))
	}

	// 5. Derive diff, verify lossless byte-preservation round-trip (Arch P2 #1),
	//    then derive change_kind, effective policy rule, and lint verdict.
	//    Byte-preservation contract:
	//      - New files use LF ('\n') line endings.
	//      - Edits to existing files preserve the file's dominant line ending (LF or CRLF)
	//        and untouched context EOLs, and support trailing-newline-only edits.
	//      - Direct and reviewed writes must produce identical bytes and post_sha;
	//        content that cannot round-trip losslessly through the canonical unified diff
	//        (e.g., CRLF on a brand-new file, bare CR, mixed line endings, or EOL-only
	//        conversion) is refused up front before applying or queuing.
	changeKind := "modify"
	if !existed {
		changeKind = "add"
	}
	rawPatch := GenerateUnifiedDiff(relPath, curBytes, newBytes, existed)
	pd, err := ParseUnifiedDiff(rawPatch)
	if err != nil {
		return refused(fmt.Errorf("%w: content cannot be represented losslessly as a unified diff (normalize line endings to LF for new files or match the existing file's dominant EOL): %v", memory.ErrInvalidInput, err))
	}
	patch := FormatUnifiedDiff(pd)
	pdCanonical, err := ParseUnifiedDiff(patch)
	if err != nil {
		return refused(fmt.Errorf("%w: canonical unified diff failed validation: %v", memory.ErrInvalidInput, err))
	}
	reconstructed, deleted, _, rerr := ApplyUnifiedDiff(curBytes, existed, pdCanonical, actualBaseSHA)
	if rerr != nil || deleted || !bytes.Equal(reconstructed, newBytes) {
		return refused(fmt.Errorf("%w: content violates unified-diff byte-preservation contract (new files must use LF; edits must preserve the existing file's dominant EOL without bare CR or mixed/EOL-only conversions)", memory.ErrInvalidInput))
	}
	pd = pdCanonical
	patchSHA := canonicalPatchSHA(patch)
	postSHA := sha256Hex(newBytes)

	effRule, err := pol.ResolveRuleForDualPaths(relPath, resolvedRel, "", changeKind, isGuardianRoot)
	if err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}
	lintErr := evaluateWriteLint(effRule, pd, patch)

	targetRef := root.RootID + ":" + relPath
	scope := deriveScope(root.RootID, relPath)
	rationale := strings.TrimSpace(req.Rationale)
	if rationale == "" {
		rationale = summary
	}

	baseResp := memory.WriteResponse{
		RootID:       root.RootID,
		RelPath:      relPath,
		ChangeKind:   changeKind,
		BaseSHA:      actualBaseSHA,
		PostSHA:      postSHA,
		DiffLines:    pd.DiffLines,
		AddedLines:   pd.AddedLines,
		RemovedLines: pd.RemovedLines,
		DryRun:       req.DryRun,
		Meta:         e.attachConfigMeta(nil),
	}

	// Non-guardian roots keep classic proposal recording behavior.
	if !isGuardianRoot {
		if req.DryRun {
			baseResp.Outcome = "waits_for_approval"
			baseResp.Reason = fmt.Sprintf("root %q uses promotion_policy=%q; recorded as pending proposal", root.RootID, root.PromotionPolicy)
			return baseResp, nil
		}
		pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, patchSHA, summary, rationale, actor, declaredReason)
		if werr != nil {
			return refused(werr)
		}
		baseResp.Outcome = "waits_for_approval"
		baseResp.ProposalID = pid
		return baseResp, nil
	}

	// Step A: Human-only gate (protected, human_only, default actor, or guardian/maintenance actor).
	humanOnlyReason := ""
	switch {
	case effRule.Protected:
		humanOnlyReason = fmt.Sprintf("path %q is protected; requires human approval", relPath)
	case effRule.HumanOnly:
		humanOnlyReason = fmt.Sprintf("risk_class %q is human_only; requires human approval", effRule.RiskClass)
	case isAdapterDefaultActor(actor):
		humanOnlyReason = fmt.Sprintf("adapter-default actor %q cannot self-apply; requires human approval", actor)
	case !e.isHumanActor(actor) && isGuardianActor(actor):
		humanOnlyReason = fmt.Sprintf("maintenance/guardian actor %q cannot self-apply; requires human approval", actor)
	}
	if humanOnlyReason != "" {
		if req.DryRun {
			baseResp.Outcome = "waits_for_human"
			baseResp.Reason = humanOnlyReason
			return baseResp, nil
		}
		pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, patchSHA, summary, rationale, actor, declaredReason)
		if werr != nil {
			return refused(werr)
		}
		baseResp.Outcome = "waits_for_human"
		baseResp.ProposalID = pid
		baseResp.Reason = humanOnlyReason
		return baseResp, nil
	}

	// Step B: Determine whether direct apply is permitted!
	applyCase := ""
	ignoredReason := ""
	if !effRule.RequireReview {
		applyCase = "direct"
	} else if effRule.AllowsActor(actor) {
		applyCase = "actor_allowed"
	} else if declaredReason != "" {
		if effRule.AllowsDeclaredReason(declaredReason) {
			applyCase = declaredReason
		} else {
			ignoredReason = fmt.Sprintf("declared reason %q is not accepted by policy rule for %q; ignored", declaredReason, relPath)
		}
	}

	canDirectApply := applyCase != "" && lintErr == nil && e.cfg.Lifecycle.GuardianLiveApply
	if canDirectApply {
		if req.DryRun {
			baseResp.Outcome = "applied"
			baseResp.Case = applyCase
			baseResp.Reason = fmt.Sprintf("would apply immediately (%s)", applyCase)
			return baseResp, nil
		}
		pid, snapID, wbPending, aerr := e.directApplyWrite(
			ctx, root, relPath, confined, targetRef, scope, changeKind, effRule.RiskClass,
			curBytes, newBytes, existed, perm, actualBaseSHA, postSHA, patch, patchSHA,
			pd, summary, rationale, actor, applyCase,
		)
		if aerr != nil {
			return refused(aerr)
		}
		baseResp.Outcome = "applied"
		baseResp.Case = applyCase
		baseResp.ProposalID = pid
		baseResp.SnapshotID = snapID
		baseResp.WriteBackPending = wbPending
		return baseResp, nil
	}

	// Step C: Waits for Guardian approval (review-gated, over-cap/lint failure, or guardian_live_apply=false).
	waitReason := "path requires Guardian review"
	if !e.cfg.Lifecycle.GuardianLiveApply {
		waitReason = "lifecycle.guardian_live_apply is false; recorded as pending proposal"
	} else if lintErr != nil {
		waitReason = fmt.Sprintf("exceeds direct-apply lint/caps (%v); recorded for Guardian review", lintErr)
	}
	if req.DryRun {
		baseResp.Outcome = "waits_for_approval"
		baseResp.Reason = waitReason
		baseResp.IgnoredReason = ignoredReason
		return baseResp, nil
	}
	pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, patchSHA, summary, rationale, actor, declaredReason)
	if werr != nil {
		return refused(werr)
	}
	baseResp.Outcome = "waits_for_approval"
	baseResp.ProposalID = pid
	baseResp.Reason = waitReason
	baseResp.IgnoredReason = ignoredReason
	return baseResp, nil
}

// recordWriteProposal creates a new pending proposal or revises the same
// actor's newest open non-delete file_patch proposal for targetRef in place.
func (e *CoreEngine) recordWriteProposal(
	ctx context.Context,
	root memory.RootEntry,
	relPath, targetRef, scope, changeKind, riskClass, baseSHA, patch, patchSHA, summary, rationale, actor, declaredReason string,
) (string, error) {
	existing, err := e.findActorLatestOpenProposal(ctx, actor, targetRef)
	if err != nil {
		return "", err
	}
	draft := &memory.ProposalDraft{
		Kind:       "file_patch",
		ChangeKind: changeKind,
		RiskClass:  riskClass,
		Scope:      scope,
		TargetRef:  targetRef,
		TargetPath: relPath,
		BaseSHA:    baseSHA,
		Signature:  fmt.Sprintf("write:%s", relPath),
		Summary:    summary,
		Rationale:  rationale,
		Patch:      patch,
	}
	if declaredReason != "" {
		draft.Payload = map[string]any{"declared_reason": declaredReason}
	}
	if existing != nil {
		draft.Decision = "SUPERSEDE"
		draft.TargetProposalID = existing.ProposalID
	} else {
		draft.Decision = "ADD"
	}
	resp, err := e.reflectProposeInternal(ctx, memory.ReflectRequest{
		Mode:     "propose",
		Actor:    actor,
		Proposal: draft,
	}, true)
	if err != nil {
		return "", err
	}
	if resp.Proposal == nil {
		return "", fmt.Errorf("failed to record proposal for %s", targetRef)
	}
	return resp.Proposal.ProposalID, nil
}

// directApplyWrite executes an atomic direct-apply (snapshot mirror -> disk
// write -> SQLite commit -> mirror stamp -> recall reindex -> proposal .md
// write-back -> watch event) while holding the per-target cross-machine lock.
func (e *CoreEngine) directApplyWrite(
	ctx context.Context,
	root memory.RootEntry,
	relPath, confined, targetRef, scope, changeKind, riskClass string,
	curBytes, newBytes []byte,
	existed bool,
	perm os.FileMode,
	baseSHA, postSHA, patch, patchSHA string,
	pd *ParsedDiff,
	summary, rationale, actor, applyCase string,
) (proposalID, snapshotID string, writeBackPending bool, err error) {
	nowStr := e.nowRFC3339()

	// Revise newest open non-delete file_patch proposal by the same actor if one exists.
	existing, err := e.findActorLatestOpenProposal(ctx, actor, targetRef)
	if err != nil {
		return "", "", false, err
	}

	pid := e.newID("prop")
	patchRev := 1
	authors := []string{actor}
	createdAt := nowStr
	var discussion []memory.DiscussionNote
	if existing != nil {
		pid = existing.ProposalID
		patchRev = max(existing.PatchRev, 1) + 1
		authors = collectProposalAuthors(memory.Proposal{Authors: append(collectProposalAuthors(*existing), actor)})
		createdAt = existing.CreatedAt
		discussion = append([]memory.DiscussionNote(nil), existing.Discussion...)
	}
	discussion = append(discussion, memory.DiscussionNote{
		Timestamp: nowStr,
		Actor:     actor,
		Kind:      "direct_apply",
		Body:      fmt.Sprintf("Direct apply (%s): %s", applyCase, summary),
	})

	snapID := e.newID("snap")
	preBytes := curBytes
	if preBytes == nil {
		preBytes = []byte{}
	}

	// 1. Verify store availability and ensure proposals/ exists on a brand-new
	//    store BEFORE inserting the first proposal row (so #208 never confuses
	//    the very first write to a fresh store with an unmounted mountpoint),
	//    then write the pre-apply snapshot mirror BEFORE touching the target file.
	if _, propDir, _, enabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
		return "", "", false, serr
	} else if enabled {
		if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
			return "", "", false, aerr
		}
		if derr := fsutil.EnsureDir(propDir, 0o755); derr != nil {
			return "", "", false, fmt.Errorf("create proposals dir: %w", derr)
		}
	}
	mirror := fileSnapshotDisk{
		SnapshotID:    snapID,
		ProposalID:    pid,
		PatchRev:      patchRev,
		PatchSHA:      patchSHA,
		RootID:        root.RootID,
		RelPath:       relPath,
		Existed:       existed,
		PreSHA:        baseSHA,
		PostSHA:       postSHA,
		PreContentB64: base64.StdEncoding.EncodeToString(preBytes),
		CreatedAt:     nowStr,
	}
	mirrorPath, err := e.writeSnapshotMirror(mirror)
	if err != nil {
		return "", "", false, fmt.Errorf("mirror pre-apply snapshot: %w", err)
	}
	cleanupMirror := func() {
		if mirrorPath != "" {
			_ = os.Remove(mirrorPath)
		}
	}

	if e.testHookBeforeDirectApplyWrite != nil {
		e.testHookBeforeDirectApplyWrite()
	}

	// 1b. Shared pre-mutation revalidation (symlink confinement, exclusions,
	//     and existence/pre_sha match against disk) immediately before writing
	//     so edits arriving after the initial read are never silently overwritten
	//     (Arch P1 #1).
	if verr := e.revalidateTargetBeforeMutation(root, relPath, confined, existed, baseSHA, true, root.PromotionPolicy == "guardian"); verr != nil {
		cleanupMirror()
		return "", "", false, verr
	}

	// 2. Atomically write target file on disk (ensuring parent dir exists).
	if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
		cleanupMirror()
		return "", "", false, fmt.Errorf("create target parent dir for %q: %w", relPath, err)
	}
	if err := atomicWriteFile(confined, newBytes, perm); err != nil {
		cleanupMirror()
		return "", "", false, fmt.Errorf("write target %q: %w", relPath, err)
	}
	rollbackDisk := func() {
		var restoreErr error
		if existed {
			if derr := fsutil.EnsureDir(filepath.Dir(confined), 0o755); derr != nil {
				restoreErr = derr
			} else {
				restoreErr = atomicWriteFile(confined, curBytes, perm)
			}
		} else {
			if rerr := os.Remove(confined); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				restoreErr = rerr
			}
		}
		if restoreErr == nil {
			cleanupMirror()
		}
	}

	// 3. Commit SQLite proposal + snapshot + audit event in one transaction.
	binding := appliedProposalBinding{
		SnapshotID: snapID,
		PatchRev:   patchRev,
		PatchSHA:   patchSHA,
		RootID:     root.RootID,
		RelPath:    relPath,
		PostSHA:    postSHA,
		AppliedAt:  nowStr,
		AppliedBy:  actor,
	}
	payload := map[string]any{
		"patch":             patch,
		"direct_apply":      true,
		"direct_apply_case": applyCase,
		"applied_at":        nowStr,
		"added_lines":       pd.AddedLines,
		"removed_lines":     pd.RemovedLines,
		"diff_lines":        pd.DiffLines,
	}
	payload = withAppliedBinding(payload, binding)
	if _, propDir, _, enabled, _ := e.resolveProposalStoreDirs(""); enabled {
		payload["source_file"] = filepath.Clean(filepath.Join(propDir, sanitizeFilePart(pid)+".md"))
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		rollbackDisk()
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO proposals (
			proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
			base_sha, patch_rev, patch_sha, signature, summary, rationale, payload_json,
			evidence_ids_json, discussion_json, snapshot_id, status, created_by, revised_by,
			authors_json, approved_patch_rev, approved_patch_sha, approved_by, applied_by,
			created_at, resolved_at, resolved_by, resolution_note
		) VALUES (?, 'file_patch', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, 'applied', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(proposal_id) DO UPDATE SET
			change_kind = excluded.change_kind,
			risk_class = excluded.risk_class,
			scope = excluded.scope,
			target_ref = excluded.target_ref,
			target_path = excluded.target_path,
			base_sha = excluded.base_sha,
			patch_rev = excluded.patch_rev,
			patch_sha = excluded.patch_sha,
			signature = excluded.signature,
			summary = excluded.summary,
			rationale = excluded.rationale,
			payload_json = excluded.payload_json,
			discussion_json = excluded.discussion_json,
			snapshot_id = excluded.snapshot_id,
			status = 'applied',
			revised_by = excluded.revised_by,
			authors_json = excluded.authors_json,
			approved_patch_rev = excluded.approved_patch_rev,
			approved_patch_sha = excluded.approved_patch_sha,
			approved_by = excluded.approved_by,
			applied_by = excluded.applied_by,
			resolved_at = excluded.resolved_at,
			resolved_by = excluded.resolved_by,
			resolution_note = excluded.resolution_note`,
		pid, changeKind, riskClass, scope, targetRef, relPath,
		baseSHA, patchRev, patchSHA, fmt.Sprintf("write:%s", relPath), summary, rationale,
		marshalJSONString(payload, "{}"), marshalJSONString(discussion, "[]"), snapID,
		actor, actor, marshalJSONString(authors, "[]"),
		patchRev, patchSHA, actor, actor,
		createdAt, nowStr, actor, fmt.Sprintf("direct_apply:%s", applyCase),
	); err != nil {
		rollbackDisk()
		return "", "", false, fmt.Errorf("upsert direct_apply proposal: %w", err)
	}

	existedInt := 0
	if existed {
		existedInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		snapID, pid, root.RootID, relPath, existedInt, baseSHA, postSHA, preBytes, nowStr,
	); err != nil {
		rollbackDisk()
		return "", "", false, fmt.Errorf("insert direct_apply snapshot: %w", err)
	}

	if err := e.logAudit(ctx, tx, "proposal.direct_apply", "proposal", pid, actor,
		map[string]any{"existed": existed, "base_sha": baseSHA},
		map[string]any{
			"case":          applyCase,
			"target_ref":    targetRef,
			"change_kind":   changeKind,
			"post_sha":      postSHA,
			"snapshot_id":   snapID,
			"added_lines":   pd.AddedLines,
			"removed_lines": pd.RemovedLines,
			"diff_lines":    pd.DiffLines,
		},
	); err != nil {
		rollbackDisk()
		return "", "", false, err
	}

	if err := tx.Commit(); err != nil {
		rollbackDisk()
		return "", "", false, err
	}

	// 4. Stamp durable applied proof on mirror & re-index target for recall.
	_ = e.markSnapshotMirrorApplied(pid, patchRev, snapID, nowStr, actor)
	e.reindexSingleTargetBestEffortWithPre(ctx, root, relPath, confined, preBytes, existed, true)

	// 5. Write proposal Markdown to shared store so all other machines see it.
	updated, gerr := e.getProposalByID(ctx, pid)
	if gerr != nil {
		return pid, snapID, true, nil
	}
	if _, merr := e.writeProposalMarkdown(updated); merr != nil {
		return pid, snapID, true, nil
	}
	e.emitWatchEventBestEffort(ctx, memory.WatchEvent{
		Kind:       "direct_apply",
		ProposalID: pid,
		TargetRef:  targetRef,
		Actor:      actor,
		Case:       applyCase,
		Summary:    summary,
		CreatedAt:  nowStr,
	})
	return pid, snapID, false, nil
}

// buildDirectAppliesReport lists direct-applied updates complete from the shared
// proposal_store (falling back to local SQLite when no store is configured),
// including whether a later applied update sits on top of the same target (#210).
func (e *CoreEngine) buildDirectAppliesReport(ctx context.Context, scopePrefix, since string) ([]memory.DirectApplyEntry, error) {
	var sinceTime time.Time
	hasSince := false
	if s := strings.TrimSpace(since); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t2, err2 := time.Parse(time.RFC3339Nano, s)
			if err2 != nil {
				return nil, fmt.Errorf("%w: invalid since RFC3339 timestamp %q", memory.ErrInvalidInput, since)
			}
			t = t2
		}
		sinceTime = t.UTC()
		hasSince = true
	}

	var allProps []memory.Proposal
	_, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err == nil && enabled {
		if entries, rerr := os.ReadDir(propDir); rerr == nil {
			fallbackNow := e.nowRFC3339()
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
					continue
				}
				p, perr := parseProposalMarkdown(filepath.Join(propDir, ent.Name()), fallbackNow)
				if perr != nil {
					continue
				}
				allProps = append(allProps, p)
			}
		}
	}
	if len(allProps) == 0 {
		rows, qerr := e.handles.RO.QueryContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('applied', 'reverted')`)
		if qerr == nil {
			for rows.Next() {
				if p, serr := scanProposal(rows); serr == nil {
					allProps = append(allProps, p)
				}
			}
			rows.Close()
		}
	}

	appliedTimeOf := func(p memory.Proposal) string {
		if ts, ok := stringField(p.Payload, "applied_at"); ok && ts != "" {
			return ts
		}
		if p.ResolvedAt != "" {
			return p.ResolvedAt
		}
		return p.CreatedAt
	}

	// Track the newest currently-applied timestamp per target_ref so we know
	// whether a later update sits on top of an earlier direct apply.
	latestAppliedByTarget := make(map[string]struct {
		ts  string
		pid string
	})
	for _, p := range allProps {
		if p.Status != "applied" {
			continue
		}
		tr, _ := canonicalTargetRefAndPath(p.TargetRef, p.TargetPath)
		if tr == "" {
			continue
		}
		ts := appliedTimeOf(p)
		cur, exists := latestAppliedByTarget[tr]
		if !exists || ts > cur.ts || (ts == cur.ts && p.ProposalID > cur.pid) {
			latestAppliedByTarget[tr] = struct {
				ts  string
				pid string
			}{ts: ts, pid: p.ProposalID}
		}
	}

	var out []memory.DirectApplyEntry
	for _, p := range allProps {
		if p.Status != "applied" && p.Status != "reverted" {
			continue
		}
		if !scopePrefixMatch(p.Scope, scopePrefix) {
			continue
		}
		isDirect, _ := p.Payload["direct_apply"].(bool)
		directCase, _ := stringField(p.Payload, "direct_apply_case")
		if !isDirect && directCase == "" {
			continue
		}
		if directCase == "" {
			directCase = "direct"
		}
		ts := appliedTimeOf(p)
		if hasSince {
			if pt, perr := time.Parse(time.RFC3339Nano, ts); perr == nil && pt.UTC().Before(sinceTime) {
				continue
			}
		}

		tr, rel := canonicalTargetRefAndPath(p.TargetRef, p.TargetPath)
		added := intFromPayload(p.Payload, "added_lines")
		removed := intFromPayload(p.Payload, "removed_lines")
		diffLines := intFromPayload(p.Payload, "diff_lines")
		if diffLines == 0 {
			if patchStr, ok := stringField(p.Payload, "patch"); ok && patchStr != "" {
				if pd, perr := ParseUnifiedDiff(patchStr); perr == nil {
					added = pd.AddedLines
					removed = pd.RemovedLines
					diffLines = pd.DiffLines
				}
			}
		}

		actor := p.AppliedBy
		if actor == "" {
			actor = p.CreatedBy
		}
		hasLater := false
		if p.Status == "applied" {
			if latest, ok := latestAppliedByTarget[tr]; ok && latest.pid != p.ProposalID {
				hasLater = true
			}
		}

		out = append(out, memory.DirectApplyEntry{
			ProposalID:     p.ProposalID,
			Actor:          actor,
			Case:           directCase,
			TargetRef:      tr,
			RelPath:        rel,
			ChangeKind:     p.ChangeKind,
			Summary:        p.Summary,
			AddedLines:     added,
			RemovedLines:   removed,
			DiffLines:      diffLines,
			AppliedAt:      ts,
			Status:         p.Status,
			SnapshotID:     p.SnapshotID,
			HasLaterUpdate: hasLater,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].AppliedAt != out[j].AppliedAt {
			return out[i].AppliedAt > out[j].AppliedAt
		}
		return out[i].ProposalID > out[j].ProposalID
	})
	return out, nil
}

func intFromPayload(m map[string]any, key string) int {
	if len(m) == 0 {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
