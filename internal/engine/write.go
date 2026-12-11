package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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

// acquireCrossMachineTargetLockHandle acquires a per-target atomic mkdir lock
// under <proposal_store>/.locks/ when proposal_store is configured, or under
// <db_dir>/.sidera-locks/ for SQLite-only deployments (safe across local disks,
// NFS, SMB, and FUSE mounts). Returns a nil *fsutil.DirLock (nil-safe no-op)
// only for in-memory test DBs without a proposal_store (#220, #221).
func (e *CoreEngine) acquireCrossMachineTargetLockHandle(ctx context.Context, rootID, relPath, actor string) (*fsutil.DirLock, error) {
	base, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(rootID) + ":" + cleanRelPath(relPath)
	lockName := sha256Hex([]byte(key))[:24] + ".lockdir"
	if enabled {
		if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
			return nil, err
		}
		lockDir := filepath.Join(base, ".locks", lockName)
		return fsutil.AcquireDirLockHandle(ctx, lockDir, actor, fsutil.DefaultDirLockLease)
	}
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		lockDir := filepath.Join(filepath.Dir(e.handles.Path), ".sidera-locks", lockName)
		return fsutil.AcquireDirLockHandle(ctx, lockDir, actor, fsutil.DefaultDirLockLease)
	}
	return nil, nil
}

type targetOpSeqState struct {
	Seq  int64  `json:"seq"`
	OpID string `json:"op_id,omitempty"`
}

// allocateTargetOpSeq allocates a strictly monotonic per-target operation
// sequence number and records the preceding op_id while the caller ALREADY holds
// the exclusive targetLock for (rootID, relPath) (#246). Ordering operations by
// op_seq makes cross-machine convergence immune to wall-clock skew of any magnitude.
// When called inside an open SQLite write tx on a store-less DB, pass tx so the
// update runs on the same RW connection without waiting on MaxOpenConns(1).
func (e *CoreEngine) allocateTargetOpSeq(ctx context.Context, tx queryExecer, rootID, relPath, opID string) (int64, string) {
	key := strings.TrimSpace(rootID) + ":" + cleanRelPath(relPath)
	base, _, _, enabled, err := e.resolveProposalStoreDirs("")
	if err == nil && enabled {
		seqPath := filepath.Join(base, ".locks", sha256Hex([]byte(key))[:24]+".seq")
		var st targetOpSeqState
		if raw, rerr := os.ReadFile(seqPath); rerr == nil {
			_ = json.Unmarshal(raw, &st)
		}
		prevOp := st.OpID
		st.Seq++
		st.OpID = opID
		if data, merr := json.Marshal(st); merr == nil {
			_ = fsutil.EnsureDir(filepath.Dir(seqPath), 0o755)
			_ = atomicWriteFile(seqPath, data, 0o644)
		}
		return st.Seq, prevOp
	}
	qe := tx
	if qe == nil && e.handles != nil && e.handles.RW != nil {
		qe = e.handles.RW
	}
	if qe != nil {
		metaKey := "target_op_seq:" + key
		var st targetOpSeqState
		var raw string
		if qe.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaKey).Scan(&raw) == nil && raw != "" {
			_ = json.Unmarshal([]byte(raw), &st)
		}
		prevOp := st.OpID
		st.Seq++
		st.OpID = opID
		if data, merr := json.Marshal(st); merr == nil {
			_, _ = qe.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, metaKey, string(data))
		}
		return st.Seq, prevOp
	}
	return 0, ""
}

func int64FromPayload(payload map[string]any, key string) int64 {
	if len(payload) == 0 {
		return 0
	}
	switch v := payload[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
	}
	return 0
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
			// #228: Check disk status when proposal_store is configured so a
			// proposal already rejected/applied/reverted on another machine is
			// NOT superseded (keeping dry-run and live calls consistent).
			if diskProp, lerr := e.loadProposalReadOnly(ctx, p.ProposalID, true); lerr == nil {
				if isTerminalProposalStatus(diskProp.Status) {
					continue
				}
				p = diskProp
			}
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
	preKind := "modify"
	if req.Delete {
		preKind = "delete"
	}
	if _, err := pol.ResolveRuleForDualPaths(relPath, resolvedRel, "", preKind, isGuardianRoot); err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}

	// 2. Input validation (refused before recording anything).
	if req.Delete {
		if len(req.Content) > 0 {
			return refused(fmt.Errorf("%w: cannot specify both delete=true and non-empty content", memory.ErrInvalidInput))
		}
	} else if len(req.Content) == 0 {
		return refused(fmt.Errorf("%w: empty content is refused (pass --delete / delete=true to delete a document)", memory.ErrInvalidInput))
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
	unattributed := isAdapterDefaultActor(actor)

	// #226 + #228: Validate proposal store availability and marker health on
	// BOTH dry-run and live calls so dry-run agrees with live writes when the
	// store is away, malformed, missing its marker, or mismatched.
	if _, propDir, _, storeEnabled, serr := e.resolveProposalStoreDirs(""); serr != nil {
		return refused(serr)
	} else if storeEnabled {
		if aerr := e.checkProposalStoreAvailable(ctx, propDir); aerr != nil {
			return refused(aerr)
		}
	}

	// 3. Acquire ONLY the per-target lock on live calls (#220, #221).
	//    Write intentionally NEVER holds the machine-wide DB .lock while waiting
	//    for a document lock or performing store I/O so writers to different
	//    documents run concurrently without blocking each other. Any path that
	//    queues a proposal via reflectPropose releases targetLock BEFORE calling
	//    reflectPropose so no operation ever acquires DB .lock while holding
	//    targetLock (strictly deadlock-free against Resolve's DB -> target order).
	var targetLock *fsutil.DirLock
	if !req.DryRun {
		if e.handles == nil || e.handles.RW == nil {
			return refused(fmt.Errorf("%w: engine is opened read-only", memory.ErrForbidden))
		}
		var terr error
		targetLock, terr = e.acquireCrossMachineTargetLockHandle(ctx, root.RootID, relPath, actor)
		if terr != nil {
			return refused(fmt.Errorf("%w: acquire target write lock: %v", memory.ErrConflict, terr))
		}
		defer func() { _ = targetLock.Unlock() }()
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
	if req.Delete {
		if !existed {
			return refused(fmt.Errorf("%w: cannot delete nonexistent file %q", memory.ErrNotFound, relPath))
		}
		actualBaseSHA = sha256Hex(curBytes)
		if reqBaseSHA == "" {
			return refused(fmt.Errorf("%w: base_sha is required when deleting existing file %q (current sha256: %s)", memory.ErrInvalidInput, relPath, actualBaseSHA))
		}
		if !strings.EqualFold(reqBaseSHA, actualBaseSHA) {
			return refused(fmt.Errorf("%w: base_sha mismatch for %q (got %s, disk has %s; re-read file and retry)", memory.ErrConflict, relPath, reqBaseSHA, actualBaseSHA))
		}
	} else if existed {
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

	var newBytes []byte
	if !req.Delete {
		newBytes = []byte(req.Content)
		if existed && bytes.Equal(curBytes, newBytes) {
			return refused(fmt.Errorf("%w: no change (new content equals file on disk)", memory.ErrInvalidInput))
		}
	}

	// 5. Derive diff, verify lossless byte-preservation round-trip (Arch P2 #1, #218),
	//    then derive change_kind, effective policy rule, and advisory notes (#219).
	var changeKind, rawPatch, patch, contentB64, patchSHA, postSHA string
	var pd *ParsedDiff
	if req.Delete {
		changeKind = "delete"
		rawPatch = GenerateDeleteUnifiedDiff(relPath, curBytes)
		if !utf8.Valid(curBytes) {
			rawPatch = strings.ToValidUTF8(rawPatch, "\uFFFD")
		}
		pd, err = ParseUnifiedDiff(rawPatch)
		if err != nil {
			return refused(fmt.Errorf("%w: failed to build delete diff: %v", memory.ErrInvalidInput, err))
		}
		patch = FormatUnifiedDiff(pd)
		pdCanonical, perr := ParseUnifiedDiff(patch)
		if perr != nil {
			return refused(fmt.Errorf("%w: canonical delete diff failed validation: %v", memory.ErrInvalidInput, perr))
		}
		if utf8.Valid(curBytes) {
			_, deleted, _, rerr := ApplyUnifiedDiff(curBytes, true, pdCanonical, actualBaseSHA)
			if rerr != nil || !deleted {
				return refused(fmt.Errorf("%w: delete diff failed round-trip verification: %v", memory.ErrInvalidInput, rerr))
			}
		}
		pd = pdCanonical
		patchSHA = canonicalProposalPatchSHA(patch, "")
		postSHA = ""
	} else {
		// #218: Diagnose exact refusal reasons up front instead of a catch-all EOL message.
		if hasBareCR(newBytes) {
			return refused(fmt.Errorf("%w: content contains a bare carriage return (\\r not followed by \\n); use LF or CRLF line endings", memory.ErrInvalidInput))
		}
		if !existed && hasCRLF(newBytes) {
			return refused(fmt.Errorf("%w: new files must use LF line endings (found CRLF)", memory.ErrInvalidInput))
		}
		if existed && hasMixedEOL(newBytes) {
			return refused(fmt.Errorf("%w: new content mixes CRLF and LF line endings; use a single consistent line ending", memory.ErrInvalidInput))
		}

		changeKind = "modify"
		if !existed {
			changeKind = "add"
		}

		needsExactBytes := !utf8.Valid(curBytes) || !utf8.Valid(newBytes)
		rawPatch = GenerateUnifiedDiff(relPath, curBytes, newBytes, existed)
		roundTripOK := false
		var pdCanonical *ParsedDiff
		var lastDiffErr error
		if strings.TrimSpace(rawPatch) != "" {
			if parsed, perr := ParseUnifiedDiff(rawPatch); perr == nil {
				formatted := FormatUnifiedDiff(parsed)
				if canon, cerr := ParseUnifiedDiff(formatted); cerr == nil {
					reconstructed, deleted, _, rerr := ApplyUnifiedDiff(curBytes, existed, canon, actualBaseSHA)
					if rerr == nil && !deleted && bytes.Equal(reconstructed, newBytes) {
						roundTripOK = true
						patch = formatted
						pdCanonical = canon
					} else if rerr != nil {
						lastDiffErr = rerr
					}
				} else {
					lastDiffErr = cerr
				}
			} else {
				lastDiffErr = perr
			}
		}

		if !roundTripOK {
			// #218 pt 3: Allow normalizing an existing mixed-EOL (or bare-CR) file
			// to a single clean line ending using an EOL-aware diff + content_b64.
			if existed && (hasMixedEOL(curBytes) || hasBareCR(curBytes)) && isUniformEOL(newBytes) {
				eolPatch := GenerateUnifiedDiffWithEOL(relPath, curBytes, newBytes)
				parsed, perr := ParseUnifiedDiff(eolPatch)
				if perr != nil {
					return refused(fmt.Errorf("%w: failed to build EOL-normalization diff: %v", memory.ErrInvalidInput, perr))
				}
				formatted := FormatUnifiedDiff(parsed)
				canon, cerr := ParseUnifiedDiff(formatted)
				if cerr != nil {
					return refused(fmt.Errorf("%w: canonical EOL-normalization diff failed validation: %v", memory.ErrInvalidInput, cerr))
				}
				patch = formatted
				pdCanonical = canon
				needsExactBytes = true
				roundTripOK = true
			}
		}

		if !roundTripOK {
			if existed && !hasMixedEOL(curBytes) && isUniformEOL(newBytes) {
				curDom := detectDominantEOL(curBytes)
				newDom := detectDominantEOL(newBytes)
				if curDom != newDom {
					return refused(fmt.Errorf("%w: edit changes the existing file's line endings from %s to %s; preserve the existing file's line endings",
						memory.ErrInvalidInput, eolLabel(curDom), eolLabel(newDom)))
				}
			}
			if lastDiffErr != nil {
				return refused(fmt.Errorf("%w: content could not be represented losslessly as a unified diff: %v", memory.ErrInvalidInput, lastDiffErr))
			}
			return refused(fmt.Errorf("%w: content could not be reproduced byte-for-byte from the generated unified diff", memory.ErrInvalidInput))
		}

		if needsExactBytes {
			contentB64 = base64.StdEncoding.EncodeToString(newBytes)
			if !utf8.ValidString(patch) {
				patch = strings.ToValidUTF8(patch, "\uFFFD")
				canon, cerr := ParseUnifiedDiff(patch)
				if cerr != nil {
					return refused(fmt.Errorf("%w: sanitized UTF-8 display diff failed validation: %v", memory.ErrInvalidInput, cerr))
				}
				pdCanonical = canon
			}
		}

		pd = pdCanonical
		patchSHA = canonicalProposalPatchSHA(patch, contentB64)
		postSHA = sha256Hex(newBytes)
	}

	effRule, err := pol.ResolveRuleForDualPaths(relPath, resolvedRel, "", changeKind, isGuardianRoot)
	if err != nil {
		return refused(fmt.Errorf("%w: %v", memory.ErrForbidden, err))
	}
	// #219 (Decision 9): Size caps and content checks are advisory signals for
	// the maintenance session, NEVER gates that hold back a write or approve.
	advisoryNotes := LintPatchWithLimits(pd, patch, effRule.MaxDiffLines, effRule.MaxAddedLines, effRule.MaxRemovedLines)

	targetRef := root.RootID + ":" + relPath
	scope := deriveScope(root.RootID, relPath)
	rationale := strings.TrimSpace(req.Rationale)
	if rationale == "" {
		rationale = summary
	}

	baseResp := memory.WriteResponse{
		RootID:        root.RootID,
		RelPath:       relPath,
		ChangeKind:    changeKind,
		Unattributed:  unattributed,
		BaseSHA:       actualBaseSHA,
		PostSHA:       postSHA,
		DiffLines:     pd.DiffLines,
		AddedLines:    pd.AddedLines,
		RemovedLines:  pd.RemovedLines,
		AdvisoryNotes: advisoryNotes,
		DryRun:        req.DryRun,
		Meta:          e.attachConfigMeta(nil),
	}

	// Non-guardian roots keep classic proposal recording behavior.
	if !isGuardianRoot {
		if req.DryRun {
			baseResp.Outcome = "waits_for_approval"
			baseResp.Reason = fmt.Sprintf("root %q uses promotion_policy=%q; recorded as pending proposal", root.RootID, root.PromotionPolicy)
			return baseResp, nil
		}
		// Release targetLock BEFORE recordWriteProposal acquires DB .lock (#221).
		_ = targetLock.Unlock()
		pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, contentB64, patchSHA, summary, rationale, actor, declaredReason, unattributed, advisoryNotes)
		if werr != nil {
			return refused(werr)
		}
		baseResp.Outcome = "waits_for_approval"
		baseResp.ProposalID = pid
		return baseResp, nil
	}

	// Step A: Human-only gate (ONLY explicit policy-file protected / human_only — Decision 9: #233, #234, #238).
	humanOnlyReason := ""
	switch {
	case effRule.Protected:
		humanOnlyReason = fmt.Sprintf("path %q is protected; requires human approval", relPath)
	case effRule.HumanOnly:
		humanOnlyReason = fmt.Sprintf("risk_class %q is human_only; requires human approval", effRule.RiskClass)
	}
	if humanOnlyReason != "" {
		if req.DryRun {
			baseResp.Outcome = "waits_for_human"
			baseResp.Reason = humanOnlyReason
			return baseResp, nil
		}
		_ = targetLock.Unlock()
		pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, contentB64, patchSHA, summary, rationale, actor, declaredReason, unattributed, advisoryNotes)
		if werr != nil {
			return refused(werr)
		}
		baseResp.Outcome = "waits_for_human"
		baseResp.ProposalID = pid
		baseResp.Reason = humanOnlyReason
		return baseResp, nil
	}

	// Step B: Determine whether direct apply is permitted!
	// Decision 9 (#219, #233, #234, #238):
	//   - Open paths (!RequireReview): direct apply for all sessions (including
	//     unattributed default actors and maintenance actors).
	//   - Review-gated paths (RequireReview): direct apply for maintenance actors
	//     (#234), human actors, allow_actors, or accepted allow_declared_reasons.
	//   - Advisory notes (caps/content checks) NEVER gate direct apply (#219).
	applyCase := ""
	ignoredReason := ""
	if !effRule.RequireReview {
		applyCase = "direct"
	} else if e.isHumanActor(actor) {
		applyCase = "human"
	} else if e.isCurationAuthorized(actor) {
		applyCase = "maintenance"
	} else if effRule.AllowsActor(actor) {
		applyCase = "actor_allowed"
	} else if declaredReason != "" {
		if effRule.AllowsDeclaredReason(declaredReason) {
			applyCase = declaredReason
		} else {
			ignoredReason = fmt.Sprintf("declared reason %q is not accepted by policy rule for %q; ignored", declaredReason, relPath)
		}
	}

	canDirectApply := applyCase != "" && e.cfg.Lifecycle.GuardianLiveApply
	if canDirectApply {
		if req.DryRun {
			baseResp.Outcome = "applied"
			baseResp.Case = applyCase
			baseResp.Reason = fmt.Sprintf("would apply immediately (%s)", applyCase)
			return baseResp, nil
		}
		pid, snapID, wbPending, aerr := e.directApplyWrite(
			ctx, root, relPath, confined, targetRef, scope, changeKind, effRule.RiskClass,
			curBytes, newBytes, existed, perm, actualBaseSHA, postSHA, patch, contentB64, patchSHA,
			pd, summary, rationale, actor, applyCase, unattributed, advisoryNotes, targetLock,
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

	// Step C: Waits for Guardian approval (policy require_review or guardian_live_apply=false).
	waitOutcome := "waits_for_approval"
	waitReason := "path requires Guardian review"
	if !e.cfg.Lifecycle.GuardianLiveApply {
		waitReason = "lifecycle.guardian_live_apply is false; recorded as pending proposal"
	}
	if len(effRule.CancellationNotes) > 0 {
		waitReason = waitReason + " (" + strings.Join(effRule.CancellationNotes, "; ") + ")"
		if baseResp.Meta == nil {
			baseResp.Meta = make(map[string]any)
		}
		baseResp.Meta["policy_warnings"] = effRule.CancellationNotes
	}
	// #228 & #252: If the author is a non-human guardian/maintenance actor (or
	// revises an open proposal previously touched by one), anti-self-approval
	// means only a configured human can approve it — answer waits_for_human
	// consistently on the first write, second write, and worklist.
	if !isAdapterDefaultActor(actor) && !e.isHumanActor(actor) && isGuardianActor(actor) {
		waitOutcome = "waits_for_human"
		if !e.cfg.Lifecycle.GuardianLiveApply {
			waitReason = fmt.Sprintf("lifecycle.guardian_live_apply is false and proposal is authored by guardian actor %q; requires human approval", actor)
		} else {
			waitReason = fmt.Sprintf("proposal is authored by guardian actor %q; requires human approval", actor)
		}
	} else if changeKind != "delete" {
		if existingOpen, eerr := e.findActorLatestOpenProposal(ctx, actor, targetRef); eerr == nil && existingOpen != nil {
			for _, auth := range collectProposalAuthors(*existingOpen) {
				if !isAdapterDefaultActor(auth) && !e.isHumanActor(auth) && isGuardianActor(auth) {
					waitOutcome = "waits_for_human"
					waitReason = fmt.Sprintf("revises proposal %q previously touched by guardian actor %q; requires human approval", existingOpen.ProposalID, auth)
					break
				}
			}
		}
	}
	if req.DryRun {
		baseResp.Outcome = waitOutcome
		baseResp.Reason = waitReason
		baseResp.IgnoredReason = ignoredReason
		return baseResp, nil
	}
	_ = targetLock.Unlock()
	pid, werr := e.recordWriteProposal(ctx, root, relPath, targetRef, scope, changeKind, effRule.RiskClass, actualBaseSHA, patch, contentB64, patchSHA, summary, rationale, actor, declaredReason, unattributed, advisoryNotes)
	if werr != nil {
		return refused(werr)
	}
	baseResp.Outcome = waitOutcome
	baseResp.ProposalID = pid
	baseResp.Reason = waitReason
	baseResp.IgnoredReason = ignoredReason
	return baseResp, nil
}

// recordWriteProposal creates a new pending proposal or revises the same
// actor's newest open file_patch proposal for targetRef in place.
func (e *CoreEngine) recordWriteProposal(
	ctx context.Context,
	root memory.RootEntry,
	relPath, targetRef, scope, changeKind, riskClass, baseSHA, patch, contentB64, patchSHA, summary, rationale, actor, declaredReason string,
	unattributed bool,
	advisoryNotes []string,
) (string, error) {
	var existing *memory.Proposal
	if changeKind != "delete" {
		var err error
		existing, err = e.findActorLatestOpenProposal(ctx, actor, targetRef)
		if err != nil {
			return "", err
		}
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
		Payload:    make(map[string]any),
	}
	if declaredReason != "" {
		draft.Payload["declared_reason"] = declaredReason
	}
	if strings.TrimSpace(contentB64) != "" {
		draft.Payload["content_b64"] = strings.TrimSpace(contentB64)
	}
	if unattributed {
		draft.Payload["unattributed"] = true
	}
	if len(advisoryNotes) > 0 {
		draft.Payload["advisory_notes"] = advisoryNotes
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
	}, false)
	if err != nil {
		return "", err
	}
	if resp.Proposal == nil {
		return "", fmt.Errorf("failed to record proposal for %s", targetRef)
	}
	return resp.Proposal.ProposalID, nil
}

// directApplyWrite executes an atomic direct-apply (snapshot mirror -> disk
// write/delete -> SQLite commit -> mirror stamp -> recall reindex/delete ->
// proposal .md write-back -> watch event) while holding the per-target lock.
func (e *CoreEngine) directApplyWrite(
	ctx context.Context,
	root memory.RootEntry,
	relPath, confined, targetRef, scope, changeKind, riskClass string,
	curBytes, newBytes []byte,
	existed bool,
	perm os.FileMode,
	baseSHA, postSHA, patch, contentB64, patchSHA string,
	pd *ParsedDiff,
	summary, rationale, actor, applyCase string,
	unattributed bool,
	advisoryNotes []string,
	targetLock *fsutil.DirLock,
) (proposalID, snapshotID string, writeBackPending bool, err error) {
	nowStr := e.nowRFC3339Nano()
	opID := e.newID("op")
	isDelete := changeKind == "delete"

	// Revise newest open non-delete file_patch proposal by the same actor if one exists.
	var existing *memory.Proposal
	if !isDelete {
		existing, err = e.findActorLatestOpenProposal(ctx, actor, targetRef)
		if err != nil {
			return "", "", false, err
		}
		if existing != nil {
			// #244 pt 2: Refresh existing proposal from disk so expectedRev matches
			// both SQLite and proposal_store before conditional update.
			if serr := e.syncSingleProposalFromDisk(ctx, existing.ProposalID); serr == nil {
				if refreshed, gerr := e.getProposalByID(ctx, existing.ProposalID); gerr == nil {
					if refreshed.Status == "pending" || refreshed.Status == "contested" {
						existing = &refreshed
					} else {
						existing = nil
					}
				}
			}
		}
	}

	pid := e.newID("prop")
	patchRev := 1
	authors := []string{actor}
	createdAt := nowStr
	var discussion []memory.DiscussionNote
	var existingSourceFile string
	if existing != nil {
		pid = existing.ProposalID
		patchRev = max(existing.PatchRev, 1) + 1
		authors = collectProposalAuthors(memory.Proposal{Authors: append(collectProposalAuthors(*existing), actor)})
		createdAt = existing.CreatedAt
		discussion = append([]memory.DiscussionNote(nil), existing.Discussion...)
		if sf, ok := stringField(existing.Payload, "source_file"); ok {
			existingSourceFile = sf
		}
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
	_, propDir, _, storeEnabled, serr := e.resolveProposalStoreDirs("")
	if serr != nil {
		return "", "", false, serr
	}
	if storeEnabled {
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
	if err != nil && errors.Is(err, ErrSnapshotMirrorExists) {
		// #217 pt 4 & #244 pt 1: Only treat an existing unapplied mirror as
		// safely replaceable when disk STILL matches BOTH the old mirror's
		// PreSHA/Existed AND our current baseSHA/existed (meaning the earlier
		// write died BEFORE mutating disk). If the old mirror holds earlier bytes
		// that differ from disk, NEVER remove it!
		if oldMirror, mpath, lerr := e.loadSnapshotMirrorExactRevWithPath(pid, patchRev); lerr == nil && oldMirror != nil && strings.TrimSpace(oldMirror.AppliedAt) == "" {
			latestBytes, lrerr := os.ReadFile(confined)
			diskMatchesOldPre := (lrerr == nil && oldMirror.Existed && strings.EqualFold(sha256Hex(latestBytes), oldMirror.PreSHA)) ||
				(errors.Is(lrerr, os.ErrNotExist) && !oldMirror.Existed)
			diskMatchesOurBase := (lrerr == nil && existed && strings.EqualFold(sha256Hex(latestBytes), baseSHA)) ||
				(errors.Is(lrerr, os.ErrNotExist) && !existed)
			if diskMatchesOldPre && diskMatchesOurBase {
				_ = os.Remove(mpath)
				mirrorPath, err = e.writeSnapshotMirror(mirror)
			} else {
				return "", "", false, fmt.Errorf("%w: existing pre-apply snapshot mirror %q holds earlier bytes (pre_sha=%q, existed=%v); refusing to overwrite mirror %q", memory.ErrConflict, oldMirror.SnapshotID, oldMirror.PreSHA, oldMirror.Existed, mpath)
			}
		}
	}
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

	// 1b. Verify lock ownership (#220 pt 4) and shared pre-mutation revalidation
	//     (symlink confinement, exclusions, and existence/pre_sha match against
	//     disk) immediately before writing so edits arriving after the initial
	//     read are never silently overwritten (Arch P1 #1).
	if oerr := targetLock.VerifyOwnership(); oerr != nil {
		cleanupMirror()
		return "", "", false, fmt.Errorf("%w: %v", memory.ErrConflict, oerr)
	}
	if verr := e.revalidateTargetBeforeMutation(root, relPath, confined, existed, baseSHA, true, root.PromotionPolicy == "guardian"); verr != nil {
		cleanupMirror()
		return "", "", false, verr
	}

	// 2. Atomically mutate or delete target file on disk.
	if isDelete {
		if err := os.Remove(confined); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupMirror()
			return "", "", false, fmt.Errorf("delete target %q: %w", relPath, err)
		}
	} else {
		if err := fsutil.EnsureDir(filepath.Dir(confined), 0o755); err != nil {
			cleanupMirror()
			return "", "", false, fmt.Errorf("create target parent dir for %q: %w", relPath, err)
		}
		if err := atomicWriteFile(confined, newBytes, perm); err != nil {
			cleanupMirror()
			return "", "", false, fmt.Errorf("write target %q: %w", relPath, err)
		}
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
	//    #217: Mark "_writeback_pending": true and NEVER set "source_file" to a
	//    non-existent .md path before writeProposalMarkdown actually succeeds, so
	//    a concurrent sync_proposals or crash-recovery sync never prunes the row
	//    and always finishes writing proposals/<pid>.md!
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
	opSeq, prevOpID := e.allocateTargetOpSeq(ctx, nil, root.RootID, relPath, opID)
	payload := map[string]any{
		"patch":             patch,
		"direct_apply":      true,
		"direct_apply_case": applyCase,
		"applied_at":        nowStr,
		"op_id":             opID,
		"added_lines":       pd.AddedLines,
		"removed_lines":     pd.RemovedLines,
		"diff_lines":        pd.DiffLines,
	}
	if opSeq > 0 {
		payload["op_seq"] = opSeq
	}
	if prevOpID != "" {
		payload["prev_op_id"] = prevOpID
	}
	if unattributed {
		payload["unattributed"] = true
	}
	if strings.TrimSpace(contentB64) != "" {
		payload["content_b64"] = strings.TrimSpace(contentB64)
	}
	if len(advisoryNotes) > 0 {
		payload["advisory_notes"] = advisoryNotes
	}
	payload = withAppliedBinding(payload, binding)
	if storeEnabled {
		payload["_writeback_pending"] = true
		if existingSourceFile != "" {
			payload["source_file"] = existingSourceFile
		}
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		rollbackDisk()
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	// #244 pt 2: When revising an existing open proposal, conditionally require
	// status IN ('pending', 'contested') AND patch_rev = expectedRev so a
	// concurrent reject, approve, or revision by another actor is NEVER overwritten.
	if existing != nil {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE proposals SET
				change_kind = ?,
				risk_class = ?,
				scope = ?,
				target_ref = ?,
				target_path = ?,
				base_sha = ?,
				patch_rev = ?,
				patch_sha = ?,
				signature = ?,
				summary = ?,
				rationale = ?,
				payload_json = ?,
				discussion_json = ?,
				snapshot_id = ?,
				status = 'applied',
				revised_by = ?,
				authors_json = ?,
				approved_patch_rev = ?,
				approved_patch_sha = ?,
				approved_by = ?,
				applied_by = ?,
				resolved_at = ?,
				resolved_by = ?,
				resolution_note = ?
			WHERE proposal_id = ? AND status IN ('pending', 'contested') AND patch_rev = ?`,
			changeKind, riskClass, scope, targetRef, relPath,
			baseSHA, patchRev, patchSHA, fmt.Sprintf("write:%s", relPath), summary, rationale,
			marshalJSONString(payload, "{}"), marshalJSONString(discussion, "[]"), snapID,
			actor, marshalJSONString(authors, "[]"),
			patchRev, patchSHA, actor, actor,
			nowStr, actor, fmt.Sprintf("direct_apply:%s", applyCase),
			pid, existing.PatchRev,
		)
		if uerr != nil {
			rollbackDisk()
			return "", "", false, fmt.Errorf("update direct_apply proposal: %w", uerr)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			rollbackDisk()
			return "", "", false, fmt.Errorf("%w: proposal %q was decided or revised concurrently before direct apply commit (expected open rev %d)", memory.ErrConflict, pid, existing.PatchRev)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proposals (
				proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
				base_sha, patch_rev, patch_sha, signature, summary, rationale, payload_json,
				evidence_ids_json, discussion_json, snapshot_id, status, created_by, revised_by,
				authors_json, approved_patch_rev, approved_patch_sha, approved_by, applied_by,
				created_at, resolved_at, resolved_by, resolution_note
			) VALUES (?, 'file_patch', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, 'applied', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			pid, changeKind, riskClass, scope, targetRef, relPath,
			baseSHA, patchRev, patchSHA, fmt.Sprintf("write:%s", relPath), summary, rationale,
			marshalJSONString(payload, "{}"), marshalJSONString(discussion, "[]"), snapID,
			actor, actor, marshalJSONString(authors, "[]"),
			patchRev, patchSHA, actor, actor,
			createdAt, nowStr, actor, fmt.Sprintf("direct_apply:%s", applyCase),
		); err != nil {
			rollbackDisk()
			return "", "", false, fmt.Errorf("insert direct_apply proposal: %w", err)
		}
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

	if storeEnabled {
		if err := e.enqueueWatchEventsTx(ctx, tx, []memory.WatchEvent{{
			EventID:       e.newID("ev"),
			Kind:          "direct_apply",
			ProposalID:    pid,
			TargetRef:     targetRef,
			ChangeKind:    changeKind,
			Actor:         actor,
			Case:          applyCase,
			Summary:       summary,
			AdvisoryNotes: advisoryNotes,
			CreatedAt:     nowStr,
		}}); err != nil {
			rollbackDisk()
			return "", "", false, err
		}
	}

	if err := tx.Commit(); err != nil {
		rollbackDisk()
		return "", "", false, err
	}

	// 4. Stamp durable applied proof on mirror & re-index/delete target for recall.
	_ = e.markSnapshotMirrorApplied(pid, patchRev, snapID, nowStr, actor)
	if isDelete {
		e.deleteRemovedTarget(ctx, root.RootID, relPath)
	} else {
		e.reindexSingleTargetBestEffortWithPre(ctx, root, relPath, confined, preBytes, existed, true)
	}

	// 5. Write proposal Markdown to shared store so all other machines see it,
	//    then clear _writeback_pending and record source_file in SQLite (#217),
	//    then attempt a bounded immediate watch-event flush (#243 pts 3-4).
	updated, gerr := e.getProposalByID(ctx, pid)
	if gerr != nil {
		return pid, snapID, true, nil
	}
	if storeEnabled {
		mdPath, merr := e.writeProposalMarkdown(updated)
		if merr != nil {
			return pid, snapID, true, nil
		}
		e.clearProposalWriteBackPending(ctx, pid, mdPath)
		evCtx, evCancel := context.WithTimeout(context.Background(), watchEventImmediateWindow)
		_ = e.flushPendingWatchEventsBounded(evCtx, true)
		evCancel()
	}
	return pid, snapID, false, nil
}

// clearProposalWriteBackPending removes the _writeback_pending marker and sets
// source_file once proposals/<pid>.md is durably on disk (#217).
func (e *CoreEngine) clearProposalWriteBackPending(ctx context.Context, proposalID, mdPath string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(proposalID) == "" {
		return
	}
	var pJSON string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT payload_json FROM proposals WHERE proposal_id = ?`, proposalID).Scan(&pJSON); err != nil {
		return
	}
	pm := unmarshalMap(pJSON)
	if pm == nil {
		pm = make(map[string]any)
	}
	delete(pm, "_writeback_pending")
	if strings.TrimSpace(mdPath) != "" {
		pm["source_file"] = filepath.Clean(mdPath)
	}
	_, _ = e.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pm, "{}"), proposalID)
}

// proposalOpOrderKey returns a comparable (opSeq, timestampNano, opID, proposalID)
// ordering tuple for applied or reverted file proposals so cross-machine sync
// and direct_applies agree on "the latest operation on this target" even when
// machines' clocks differ by seconds or hours (#222, #246).
func proposalOpOrderKey(status, resolvedAt, fallbackCreated string, payload map[string]any, proposalID string) (int64, int64, string, string) {
	tsStr := ""
	if status == "reverted" {
		if v, ok := stringField(payload, "reverted_at"); ok && v != "" {
			tsStr = v
		}
	} else if status == "applied" {
		if v, ok := stringField(payload, "applied_at"); ok && v != "" {
			tsStr = v
		}
	}
	if tsStr == "" && strings.TrimSpace(resolvedAt) != "" {
		tsStr = strings.TrimSpace(resolvedAt)
	}
	if tsStr == "" {
		tsStr = strings.TrimSpace(fallbackCreated)
	}
	var ns int64
	if tsStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, tsStr); err == nil {
			ns = t.UTC().UnixNano()
		} else if t2, err2 := time.Parse(time.RFC3339, tsStr); err2 == nil {
			ns = t2.UTC().UnixNano()
		}
	}
	opSeq := int64FromPayload(payload, "op_seq")
	opID, _ := stringField(payload, "op_id")
	return opSeq, ns, strings.TrimSpace(opID), strings.TrimSpace(proposalID)
}

func opOrderAfter(aSeq, aNS int64, aOp, aPID string, bSeq, bNS int64, bOp, bPID string) bool {
	if aSeq > 0 && bSeq > 0 && aSeq != bSeq {
		return aSeq > bSeq
	}
	if aOp != "" && bOp != "" && aOp != bOp {
		if aNS != bNS {
			return aNS > bNS
		}
		return aOp > bOp
	}
	if aNS != bNS {
		return aNS > bNS
	}
	if aOp != bOp {
		return aOp > bOp
	}
	return aPID > bPID
}

// buildDirectAppliesReport lists direct-applied updates complete from the shared
// proposal_store (falling back to local SQLite ONLY when no store is configured
// or when the store cannot be read, disclosing the fallback explicitly — #210, #222, #228),
// including whether a later applied update sits on top of the same target.
func (e *CoreEngine) buildDirectAppliesReport(ctx context.Context, scopePrefix, since string) ([]memory.DirectApplyEntry, map[string]any, error) {
	var sinceTime time.Time
	hasSince := false
	if s := strings.TrimSpace(since); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t2, err2 := time.Parse(time.RFC3339Nano, s)
			if err2 != nil {
				return nil, nil, fmt.Errorf("%w: invalid since RFC3339 timestamp %q", memory.ErrInvalidInput, since)
			}
			t = t2
		}
		sinceTime = t.UTC()
		hasSince = true
	}

	meta := map[string]any{}
	var allProps []memory.Proposal
	usedStore := false
	_, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil {
		return nil, nil, err
	}
	if enabled {
		if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
			meta["direct_applies_source"] = "local_db_fallback"
			meta["direct_applies_store_warning"] = serr.Error()
		} else if entries, rerr := os.ReadDir(propDir); rerr == nil {
			usedStore = true
			meta["direct_applies_source"] = "proposal_store"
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
		} else if errors.Is(rerr, os.ErrNotExist) {
			usedStore = true
			meta["direct_applies_source"] = "proposal_store"
		} else {
			meta["direct_applies_source"] = "local_db_fallback"
			meta["direct_applies_store_warning"] = fmt.Sprintf("read proposal_store %q failed: %v", propDir, rerr)
		}
	} else {
		meta["direct_applies_source"] = "local_db"
	}
	if !usedStore {
		rows, qerr := e.handles.RO.QueryContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('applied', 'reverted')`)
		if qerr == nil {
			for rows.Next() {
				if p, serr := scanProposal(rows); serr == nil {
					allProps = append(allProps, p)
				}
			}
			rows.Close()
		}
	} else if e.handles != nil && e.handles.RO != nil {
		// #252: Even when proposal_store is readable, include any local direct
		// applies whose Markdown write-back is still pending (_writeback_pending)
		// so they are never invisible on their own machine.
		seenIDs := make(map[string]bool, len(allProps))
		for _, p := range allProps {
			seenIDs[p.ProposalID] = true
		}
		if rows, qerr := e.handles.RO.QueryContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('applied', 'reverted')`); qerr == nil {
			for rows.Next() {
				if p, serr := scanProposal(rows); serr == nil {
					if wb, _ := p.Payload["_writeback_pending"].(bool); wb && !seenIDs[p.ProposalID] {
						allProps = append(allProps, p)
						seenIDs[p.ProposalID] = true
					}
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

	// Track the newest currently-applied operation per target_ref using the
	// exact nanosecond + monotonic op_id order across ALL applied proposals
	// (direct applies AND resolved proposals — #222 pt 4).
	type latestOpKey struct {
		seq  int64
		ns   int64
		opID string
		pid  string
	}
	latestAppliedByTarget := make(map[string]latestOpKey)
	for _, p := range allProps {
		if p.Status != "applied" {
			continue
		}
		tr, _ := canonicalTargetRefAndPath(p.TargetRef, p.TargetPath)
		if tr == "" {
			continue
		}
		seq, ns, opID, pid := proposalOpOrderKey(p.Status, p.ResolvedAt, p.CreatedAt, p.Payload, p.ProposalID)
		cur, exists := latestAppliedByTarget[tr]
		if !exists || opOrderAfter(seq, ns, opID, pid, cur.seq, cur.ns, cur.opID, cur.pid) {
			latestAppliedByTarget[tr] = latestOpKey{seq: seq, ns: ns, opID: opID, pid: pid}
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

		unattr, _ := p.Payload["unattributed"].(bool)
		if !unattr {
			unattr = isAdapterDefaultActor(actor)
		}
		advNotes := stringSliceFromAny(p.Payload["advisory_notes"])

		out = append(out, memory.DirectApplyEntry{
			ProposalID:     p.ProposalID,
			Actor:          actor,
			Unattributed:   unattr,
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
			AdvisoryNotes:  advNotes,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].AppliedAt != out[j].AppliedAt {
			return out[i].AppliedAt > out[j].AppliedAt
		}
		return out[i].ProposalID > out[j].ProposalID
	})
	return out, meta, nil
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

func stringSliceFromAny(v any) []string {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case []string:
		if len(x) == 0 {
			return nil
		}
		out := make([]string, len(x))
		copy(out, x)
		return out
	case []any:
		var out []string
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
