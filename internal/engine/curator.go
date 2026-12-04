package engine

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// normalizeTaskType canonicalizes task_type strings (case, hyphens, whitespace)
// so "cl_review", "CL_Review", and "cl-review" count as one distinct type (#60).
func normalizeTaskType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		if r == '-' || r == ' ' || r == '\t' || r == '_' {
			if !prevSep && b.Len() > 0 {
				b.WriteByte('_')
				prevSep = true
			}
			continue
		}
		b.WriteRune(r)
		prevSep = false
	}
	return strings.Trim(b.String(), "_")
}

type simTargetState struct {
	bytes      []byte
	existed    bool
	proposalID string
}

// resolveSettleQuorum implements Resolve(mode="settle_quorum", dry_run) — the
// deterministic quorum evaluator backing `sidera curator run [--dry-run]`.
func (e *CoreEngine) resolveSettleQuorum(ctx context.Context, req memory.ResolveRequest) (memory.ResolveResponse, error) {
	// Serialize live settlement runs across processes via an exclusive local flock.
	if !req.DryRun {
		unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
		if err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("acquire settlement lock: %w", err)
		}
		defer func() { _ = unlock() }()
	}

	// 1. Sync Markdown proposal_store into local SQLite unless skipped.
	var syncRep proposalSyncReport
	if !req.SkipSync {
		var err error
		syncRep, err = e.syncProposalsFromMarkdown(ctx, "")
		if err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("sync markdown proposals: %w", err)
		}
	}

	canMutate := !req.DryRun && e.cfg.Lifecycle.QuorumLiveApply

	// #36: Retry any lagging Markdown write-backs for already-committed terminal proposals.
	if canMutate && len(syncRep.NeedsWriteBack) > 0 {
		for _, pid := range syncRep.NeedsWriteBack {
			if p, perr := e.getProposalByID(ctx, pid); perr == nil {
				if _, werr := e.writeProposalMarkdown(p); werr != nil {
					syncRep.Warnings = append(syncRep.Warnings, fmt.Sprintf("retry markdown write-back for %q failed: %v", pid, werr))
				}
			}
		}
	}

	// 2. Load active roots (both scan & write) so we can distinguish non-quorum
	//    roots from unregistered/unknown root_ids (#44).
	scanRoots, writeRoots, err := e.listRoots(ctx, true)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	knownRoots := make(map[string]bool)
	for _, r := range scanRoots {
		knownRoots[r.RootID] = true
	}
	quorumRoots := make(map[string]memory.RootEntry)
	policies := make(map[string]QuorumPolicy)
	for _, r := range writeRoots {
		knownRoots[r.RootID] = true
		if r.Status != "active" || r.PromotionPolicy != "quorum" {
			continue
		}
		if req.RootID != "" && r.RootID != req.RootID {
			continue
		}
		pol, err := LoadQuorumPolicy(r.AbsPath, r.PolicyFile)
		if err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("load quorum policy for root %q: %w", r.RootID, err)
		}
		quorumRoots[r.RootID] = r
		policies[r.RootID] = pol
	}

	// 3. Load open proposals (pending, contested, or human-approved awaiting apply).
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('pending', 'contested', 'approved') ORDER BY created_at ASC`)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	var openProps []memory.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			rows.Close()
			return memory.ResolveResponse{}, err
		}
		if scopePrefixMatch(p.Scope, req.Scope) {
			openProps = append(openProps, p)
		}
	}
	rows.Close()

	actor := req.Actor
	if actor == "" {
		actor = "curator"
	}

	// #38: Per-run overlay for dry-run / non-mutating runs so multiple proposals
	// targeting the same file see simulated cooldown or simulated patched bytes.
	var simOverlay map[string]simTargetState
	if !canMutate {
		simOverlay = make(map[string]simTargetState)
	}

	var outcomes []memory.CuratorOutcome
	var affected []string

	for _, prop := range openProps {
		rootID, relPath, ok := splitTargetRef(prop)
		if !ok {
			continue
		}
		if req.RootID != "" && rootID != req.RootID {
			continue
		}
		root, isQuorum := quorumRoots[rootID]
		if !isQuorum {
			// #44: Emit an explicit skipped outcome if the root_id is unknown
			// (e.g. root renamed in memory.yaml or forgotten -c) instead of silently dropping it.
			if !knownRoots[rootID] && (prop.Kind == "file_patch" || prop.Kind == "promote_to_target") {
				outcomes = append(outcomes, memory.CuratorOutcome{
					ProposalID: prop.ProposalID,
					TargetRef:  prop.TargetRef,
					TargetPath: relPath,
					RiskClass:  prop.RiskClass,
					PatchRev:   prop.PatchRev,
					Status:     "skipped",
					Reason:     fmt.Sprintf("unknown root_id %q (not registered in knowledge_roots)", rootID),
				})
			}
			continue
		}
		pol := policies[rootID]
		outcome, appliedID := e.evaluateQuorumProposal(ctx, root, pol, prop, relPath, req.DryRun, actor, syncRep.SkipSettle[prop.ProposalID], simOverlay)
		outcomes = append(outcomes, outcome)
		if appliedID != "" {
			affected = append(affected, appliedID)
		}
	}

	status := "settled"
	if req.DryRun {
		status = "dry_run"
	}
	meta := e.attachConfigMeta(nil)
	if len(syncRep.Warnings) > 0 {
		meta["sync_warnings"] = syncRep.Warnings
	}
	return memory.ResolveResponse{
		Status:      status,
		DryRun:      req.DryRun,
		Outcomes:    outcomes,
		AffectedIDs: affected,
		Meta:        meta,
	}, nil
}

func (e *CoreEngine) evaluateQuorumProposal(
	ctx context.Context,
	root memory.RootEntry,
	pol QuorumPolicy,
	prop memory.Proposal,
	relPath string,
	dryRun bool,
	actor string,
	syncSkipReason string,
	simOverlay map[string]simTargetState,
) (memory.CuratorOutcome, string) {
	// Zero DB or Markdown side effects whenever dryRun OR quorum_live_apply is false.
	canMutate := !dryRun && e.cfg.Lifecycle.QuorumLiveApply

	out := memory.CuratorOutcome{
		ProposalID: prop.ProposalID,
		TargetRef:  prop.TargetRef,
		TargetPath: relPath,
		RiskClass:  prop.RiskClass,
		PatchRev:   prop.PatchRev,
	}

	// #23 & #26: Never settle proposals whose Markdown source file failed to parse
	// or collided on a duplicate ID.
	if malMsg, ok := stringField(prop.Payload, "_malformed_source"); ok && malMsg != "" {
		out.Status = "malformed_source"
		out.Reason = malMsg
		return out, ""
	}
	// #24: Never settle proposals that hit a sync rev/patch divergence in this run.
	if syncSkipReason != "" {
		out.Status = "skipped"
		out.Reason = syncSkipReason
		return out, ""
	}

	// 1. Parse unified diff BEFORE resolving policy so delete/add floors always
	//    use the actual diff kind (never trusting a mislabelled change_kind).
	rawPatch, _ := stringField(prop.Payload, "patch")
	var pd *ParsedDiff
	var parseErr error
	var kindMismatchErr error
	effectiveKind := strings.ToLower(strings.TrimSpace(prop.ChangeKind))

	if strings.TrimSpace(rawPatch) != "" {
		parsed, perr := ParseUnifiedDiff(rawPatch)
		if perr != nil {
			parseErr = perr
		} else {
			pd = parsed
			out.DiffLines = pd.DiffLines
			effectiveKind, kindMismatchErr = EffectiveChangeKind(pd, prop.ChangeKind)
		}
	} else if effectiveKind == "delete" {
		pd = &ParsedDiff{IsDelete: true}
	}

	// 2. Verify path confinement, symlink resolution, and root write exclusions
	//    BEFORE resolving policy so intra-root symlinks cannot smuggle writes
	//    across policy tiers or into excluded paths.
	confined, resolvedRel, hasSymlink, err := confinedPathWithRel(root.AbsPath, relPath, true)
	if err != nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{fmt.Sprintf("path_confinement: %v", err)}
		out.Reason = err.Error()
		return out, ""
	}
	if oerr := e.checkMostSpecificRoot(ctx, root, confined); oerr != nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{fmt.Sprintf("overlapping_root: %v", oerr)}
		out.Reason = oerr.Error()
		return out, ""
	}
	if xerr := e.checkRootWriteExclusion(root, relPath, resolvedRel, confined, hasSymlink, false, root.PromotionPolicy == "guardian"); xerr != nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{fmt.Sprintf("excluded_path: %v", xerr)}
		out.Reason = xerr.Error()
		return out, ""
	}

	// 3. Resolve component-wise strictest effective rule across BOTH lexical and
	//    symlink-resolved paths, declared risk_class, and derived change_kind floors.
	rule, err := pol.ResolveRuleForDualPaths(relPath, resolvedRel, prop.RiskClass, effectiveKind, root.PromotionPolicy == "guardian")
	if err != nil {
		out.Status = "skipped"
		out.Reason = err.Error()
		return out, ""
	}
	out.RiskClass = rule.RiskClass
	out.RequiredQuorum = rule.Quorum
	out.RequiredVerified = rule.RequireVerified

	actualPatchSHA := ""
	if strings.TrimSpace(rawPatch) != "" {
		actualPatchSHA = canonicalPatchSHA(rawPatch)
	}
	// #99b: Honor prior human approval ONLY while approved_patch_rev and
	// approved_patch_sha still match the synced proposal body.
	humanApproved := prop.Status == "approved" &&
		prop.ApprovedPatchRev == prop.PatchRev &&
		(actualPatchSHA == "" || strings.EqualFold(prop.ApprovedPatchSHA, actualPatchSHA))
	if !humanApproved && (rule.Protected || rule.HumanOnly) {
		out.Status = "human_required"
		out.Hints = []string{"needs_human"}
		if rule.Protected {
			out.Reason = fmt.Sprintf("path %q is protected by policy; human approval required", relPath)
		} else {
			out.Reason = fmt.Sprintf("risk_class %q is human_only", rule.RiskClass)
		}
		return out, ""
	}

	// 3. Enforce diff parse, path match, change_kind match, and deterministic linter.
	if parseErr != nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{fmt.Sprintf("invalid_diff: %v", parseErr)}
		out.Reason = "patch could not be parsed as unified diff"
		return out, ""
	}
	if pd == nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{"missing_patch: no unified diff found in proposal"}
		out.Reason = "proposal has no unified diff patch"
		return out, ""
	}
	if strings.TrimSpace(rawPatch) != "" {
		if verr := ValidateDiffTargetPath(pd, relPath); verr != nil {
			out.Status = "lint_failed"
			out.LintIssues = []string{verr.Error()}
			out.Reason = "patch header path does not match target_ref"
			return out, ""
		}
		if kindMismatchErr != nil {
			out.Status = "lint_failed"
			out.LintIssues = []string{kindMismatchErr.Error()}
			out.Reason = "declared change_kind conflicts with unified diff"
			return out, ""
		}
	} else if pd.IsDelete && strings.TrimSpace(prop.BaseSHA) == "" {
		out.Status = "lint_failed"
		out.LintIssues = []string{"missing_base_sha: delete proposal requires base_sha"}
		out.Reason = "delete proposal missing base_sha"
		return out, ""
	}

	// Read target file early so hunkless deletes count actual target lines
	// against max_removed_lines / max_diff_lines (#29).
	targetKey := root.RootID + ":" + relPath
	var curBytes []byte
	var existed bool
	var sameTargetHint string
	if simOverlay != nil {
		if st, hasOverlay := simOverlay[targetKey]; hasOverlay {
			curBytes = st.bytes
			existed = st.existed
			sameTargetHint = "same_target_as:" + st.proposalID
		}
	}
	if sameTargetHint == "" {
		b, rerr := os.ReadFile(confined)
		existed = rerr == nil
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			out.Status = "skipped"
			out.Reason = fmt.Sprintf("read target file: %v", rerr)
			return out, ""
		}
		curBytes = b
	}

	// #56 + #107 + #148: Reconcile a pending/contested/approved proposal whose pre-apply
	// snapshot mirror for (proposal_id, patch_rev) already exists ONLY when both
	// target post_sha AND patch_sha match the current proposal body.
	if mirror, merr := e.loadSnapshotMirrorExactRev(prop.ProposalID, prop.PatchRev); merr == nil && mirror != nil {
		curSHA := ""
		if existed {
			curSHA = sha256Hex(curBytes)
		}
		curPatchSHA := strings.TrimSpace(prop.PatchSHA)
		if curPatchSHA == "" && strings.TrimSpace(rawPatch) != "" {
			curPatchSHA = canonicalPatchSHA(rawPatch)
		}
		if curSHA == mirror.PostSHA && mirrorMatchesProposalPatch(*mirror, curPatchSHA, pd, prop.BaseSHA) {
			if !canMutate {
				out.Status = "skipped"
				out.Hints = []string{"reconcile_applied"}
				out.SnapshotID = mirror.SnapshotID
				out.Reason = fmt.Sprintf("pre-apply snapshot mirror %q exists and target already matches post_sha (run live curator to reconcile)", mirror.SnapshotID)
				return out, ""
			}
			if rerr := e.reconcileAppliedFromMirror(ctx, prop, *mirror, actor); rerr != nil {
				if errors.Is(rerr, ErrMarkdownWriteBack) {
					out.Status = "applied_unsynced"
					out.WrittenPath = confined
					out.SnapshotID = mirror.SnapshotID
					out.Reason = fmt.Sprintf("reconciled from snapshot mirror, but markdown write-back failed: %v", rerr)
					return out, prop.ProposalID
				}
				out.Status = "skipped"
				out.Reason = fmt.Sprintf("reconcile snapshot mirror failed: %v", rerr)
				return out, ""
			}
			out.Status = "applied"
			out.WrittenPath = confined
			out.SnapshotID = mirror.SnapshotID
			out.Reason = "reconciled from existing pre-apply snapshot mirror (target matches post_sha)"
			return out, prop.ProposalID
		}
		out.Status = "contested"
		out.Hints = []string{"needs_human"}
		out.SnapshotID = mirror.SnapshotID
		if curSHA == mirror.PostSHA {
			out.Reason = fmt.Sprintf("pre-apply snapshot mirror %q matches post_sha but patch_sha %q != current patch body %q; human review required", mirror.SnapshotID, mirror.PatchSHA, curPatchSHA)
		} else {
			out.Reason = fmt.Sprintf("pre-apply snapshot mirror %q already exists but target sha %q != mirror post_sha %q; human review required", mirror.SnapshotID, curSHA, mirror.PostSHA)
		}
		if canMutate {
			e.markProposalContested(ctx, prop, out.Reason, actor)
		}
		return out, ""
	}

	lintPD := pd
	if pd.IsDelete && pd.RemovedLines == 0 && existed {
		lineCount := countFileLines(curBytes)
		cp := *pd
		cp.RemovedLines = lineCount
		if cp.DiffLines < lineCount {
			cp.DiffLines = lineCount
		}
		lintPD = &cp
		out.DiffLines = cp.DiffLines
	}

	if issues := LintPatchWithLimits(lintPD, rawPatch, rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines); len(issues) > 0 {
		out.Status = "lint_failed"
		out.LintIssues = issues
		out.Reason = fmt.Sprintf("failed %d lint check(s)", len(issues))
		return out, ""
	}

	// 4. Cooldown & quorum vote checks (skipped when human already explicitly approved).
	propPatchSHA := strings.TrimSpace(prop.PatchSHA)
	if propPatchSHA == "" && strings.TrimSpace(rawPatch) != "" {
		propPatchSHA = canonicalPatchSHA(rawPatch)
	}
	if !humanApproved {
		if rule.CooldownDays > 0 {
			if sameTargetHint != "" {
				out.Status = "cooldown"
				out.Hints = []string{sameTargetHint}
				out.Reason = fmt.Sprintf("target %q would be modified earlier in this run by %s (within %d-day cooldown)", relPath, strings.TrimPrefix(sameTargetHint, "same_target_as:"), rule.CooldownDays)
				return out, ""
			}
			if inCooldown, lastApplied := e.targetInCooldown(ctx, root.RootID, relPath, rule.CooldownDays); inCooldown {
				out.Status = "cooldown"
				out.Reason = fmt.Sprintf("target %q was modified at %s (within %d-day cooldown)", relPath, lastApplied, rule.CooldownDays)
				return out, ""
			}
		}

		// Load ALL evidence (no 500-row cap), anchor rolling window on newest evidence,
		// resolve latest-wins vote per (root_conv_id, task_id), and check active objections.
		evidence, err := e.listProposalEvidence(ctx, prop.ProposalID, 0)
		if err != nil {
			out.Status = "skipped"
			out.Reason = fmt.Sprintf("load evidence: %v", err)
			return out, ""
		}

		now := e.now().UTC()

		type timedEvidence struct {
			ev memory.ProposalEvidence
			ts time.Time
		}
		validEv := make([]timedEvidence, 0, len(evidence))
		for _, ev := range evidence {
			t, terr := time.Parse(time.RFC3339Nano, ev.CreatedAt)
			if terr != nil {
				continue
			}
			validEv = append(validEv, timedEvidence{ev: ev, ts: t.UTC()})
		}

		windowAnchor := now
		hasAnchor := false
		for _, item := range validEv {
			if !hasAnchor || item.ts.After(windowAnchor) {
				windowAnchor = item.ts
				hasAnchor = true
			}
		}
		if !hasAnchor && prop.LastEvidenceAt != "" {
			if t, terr := time.Parse(time.RFC3339Nano, prop.LastEvidenceAt); terr == nil {
				windowAnchor = t.UTC()
			}
		}
		windowCutoff := windowAnchor.AddDate(0, 0, -pol.RollingWindowDays)
		objCutoff := now.AddDate(0, 0, -pol.ObjectionTimeoutDays)

		sort.SliceStable(validEv, func(i, j int) bool {
			if !validEv[i].ts.Equal(validEv[j].ts) {
				return validEv[i].ts.Before(validEv[j].ts)
			}
			return evidenceKindOrder(validEv[i].ev.Kind) < evidenceKindOrder(validEv[j].ev.Kind)
		})

		type sessionVote struct {
			kind           string // hit | verified | failed
			verifiedCurRev bool
			taskType       string
		}
		votesByKey := make(map[string]sessionVote)
		hintSet := make(map[string]bool)
		var activeObjections int

		for _, item := range validEv {
			ev := item.ev
			// #31: When both proposal and evidence carry patch_sha at the same
			// patch_rev, require them to match so a reused rev number can never
			// transfer votes to a different patch body.
			if ev.PatchRev == prop.PatchRev && ev.PatchSHA != "" && propPatchSHA != "" && ev.PatchSHA != propPatchSHA {
				continue
			}
			if ev.Kind == "objection" {
				if ev.PatchRev == prop.PatchRev && !item.ts.Before(objCutoff) {
					activeObjections++
					hintSet[objectionHint(ev.ObjectionType)] = true
				}
				continue
			}

			if item.ts.Before(windowCutoff) {
				continue
			}

			voteKey := ev.RootConvID + "::" + ev.TaskID
			cur := votesByKey[voteKey]
			taskType := normalizeTaskType(ev.TaskType)
			if taskType == "" {
				taskType = cur.taskType
			}

			switch ev.Kind {
			case "hit":
				if cur.kind != "verified" {
					votesByKey[voteKey] = sessionVote{kind: "hit", taskType: taskType}
				} else if cur.taskType == "" && taskType != "" {
					cur.taskType = taskType
					votesByKey[voteKey] = cur
				}
			case "verified":
				prevVerCur := cur.kind == "verified" && cur.verifiedCurRev
				votesByKey[voteKey] = sessionVote{
					kind:           "verified",
					verifiedCurRev: prevVerCur || ev.PatchRev == prop.PatchRev,
					taskType:       taskType,
				}
			case "failed":
				// #59: Only count failed votes cast against the current patch_rev
				// (matching objection semantics so SUPERSEDE to a fixed rev clears
				// failures recorded against the old broken patch).
				if ev.PatchRev == prop.PatchRev {
					votesByKey[voteKey] = sessionVote{
						kind:           "failed",
						verifiedCurRev: false,
						taskType:       "",
					}
				}
			}
		}

		var positiveVotes, failedVotes, verifiedCur int
		distinctTaskTypes := make(map[string]bool)
		for _, v := range votesByKey {
			switch v.kind {
			case "hit":
				positiveVotes++
				if v.taskType != "" {
					distinctTaskTypes[v.taskType] = true
				}
			case "verified":
				positiveVotes++
				if v.verifiedCurRev {
					verifiedCur++
				}
				if v.taskType != "" {
					distinctTaskTypes[v.taskType] = true
				}
			case "failed":
				failedVotes++
			}
		}

		out.FailedVotes = failedVotes
		out.NetVotes = positiveVotes - failedVotes
		out.VerifiedCurrentRev = verifiedCur

		if activeObjections > 0 {
			hints := sortedKeys(hintSet)
			out.Status = "contested"
			out.Hints = hints
			out.Reason = fmt.Sprintf("%d active objection(s) on patch_rev %d", activeObjections, prop.PatchRev)
			if canMutate {
				e.markProposalContested(ctx, prop, out.Reason, actor)
			}
			return out, ""
		}

		if out.NetVotes < rule.Quorum || out.VerifiedCurrentRev < rule.RequireVerified ||
			(rule.MinDistinctTaskTypes > 0 && len(distinctTaskTypes) < rule.MinDistinctTaskTypes) {
			// #37: If a previously contested proposal now has zero active objections,
			// clear contested -> pending when mutating so agents don't keep re-adjudicating it.
			if canMutate && prop.Status == "contested" {
				// Only clear if the patch itself does not still fail rebase.
				if _, _, _, checkErr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA); checkErr == nil {
					e.clearProposalContested(ctx, prop, "active objection/conflict cleared", actor)
				}
			}
			out.Status = "not_yet"
			out.Reason = fmt.Sprintf("net_votes=%d/%d, verified_current_rev=%d/%d",
				out.NetVotes, rule.Quorum, out.VerifiedCurrentRev, rule.RequireVerified)
			if rule.MinDistinctTaskTypes > 0 {
				out.Reason += fmt.Sprintf(", distinct_task_types=%d/%d", len(distinctTaskTypes), rule.MinDistinctTaskTypes)
			}
			return out, ""
		}
	}

	// 5. Verify unified diff applicability (exact or 3-way context offset).
	newBytes, isDelete, usedFuzzy, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
	if aerr != nil {
		if errors.Is(aerr, ErrNeedsRebase) {
			out.Status = "contested"
			hints := []string{"needs_rebase"}
			if sameTargetHint != "" {
				hints = append(hints, sameTargetHint)
			}
			out.Hints = hints
			out.Reason = aerr.Error()
			if canMutate {
				e.markProposalContested(ctx, prop, out.Reason, actor)
			}
			return out, ""
		}
		out.Status = "skipped"
		out.Reason = aerr.Error()
		return out, ""
	}

	// 6. Dry-run vs live-apply gate.
	if dryRun {
		out.Status = "would_apply"
		if sameTargetHint != "" {
			out.Hints = []string{sameTargetHint}
		}
		if usedFuzzy {
			out.Reason = "quorum met; patch applies cleanly via 3-way context offset (dry-run)"
		} else {
			out.Reason = "quorum met; patch applies cleanly (dry-run)"
		}
		if simOverlay != nil {
			simOverlay[targetKey] = simTargetState{bytes: newBytes, existed: !isDelete, proposalID: prop.ProposalID}
		}
		return out, ""
	}

	if !canMutate {
		out.Status = "blocked_by_config"
		if sameTargetHint != "" {
			out.Hints = []string{sameTargetHint}
		}
		out.Reason = "quorum met, but lifecycle.quorum_live_apply is false (enable explicitly in memory.yaml for live writes)"
		if simOverlay != nil {
			simOverlay[targetKey] = simTargetState{bytes: newBytes, existed: !isDelete, proposalID: prop.ProposalID}
		}
		return out, ""
	}

	// 7. Live apply with pre-write snapshot + atomic write + target re-index + audit.
	snapID, err := e.applyPatchWithSnapshot(ctx, root, prop, relPath, confined, curBytes, existed, newBytes, isDelete, actor, humanApproved, humanApproved)
	if err != nil {
		// #36: Distinguish committed apply whose Markdown write-back failed from a failed apply.
		if errors.Is(err, ErrMarkdownWriteBack) {
			out.Status = "applied_unsynced"
			out.WrittenPath = confined
			out.SnapshotID = snapID
			out.Reason = fmt.Sprintf("applied to disk & DB, but markdown write-back failed: %v", err)
			return out, prop.ProposalID
		}
		if errors.Is(err, ErrNeedsRebase) {
			out.Status = "contested"
			out.Hints = []string{"needs_rebase"}
			out.Reason = err.Error()
			e.markProposalContested(ctx, prop, out.Reason, actor)
			return out, ""
		}
		out.Status = "skipped"
		out.Reason = fmt.Sprintf("apply failed: %v", err)
		return out, ""
	}

	out.Status = "applied"
	out.WrittenPath = confined
	out.SnapshotID = snapID
	if usedFuzzy {
		out.Reason = "applied via 3-way context offset with pre-write snapshot"
	} else {
		out.Reason = "applied cleanly with pre-write snapshot"
	}
	return out, prop.ProposalID
}

// reconcileAppliedFromMirror finishes committing a proposal whose target file
// already matches an existing pre-apply snapshot mirror's post_sha (#56).
func (e *CoreEngine) reconcileAppliedFromMirror(ctx context.Context, prop memory.Proposal, mirror fileSnapshotDisk, actor string) error {
	nowStr := e.nowRFC3339()
	preBytes, _ := base64.StdEncoding.DecodeString(mirror.PreContentB64)
	if preBytes == nil {
		preBytes = []byte{}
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
	res, err := tx.ExecContext(ctx, `
		UPDATE proposals SET status = 'applied', snapshot_id = ?, resolved_at = ?, resolved_by = ?, applied_by = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested', 'approved')`,
		mirror.SnapshotID, nowStr, actor, actor, prop.ProposalID, prop.PatchRev,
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

	// Refresh target index for the reconciled write (best-effort, matching applyPatchWithSnapshot).
	if root, rerr := e.getRootByID(ctx, mirror.RootID); rerr == nil {
		relPath := cleanRelPath(mirror.RelPath)
		if mirror.PostSHA == "" {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE root_id = ? AND rel_path = ?`, e.nowRFC3339(), root.RootID, relPath)
		} else if confined, _, _, cerr := confinedPathWithRel(root.AbsPath, relPath, true); cerr == nil {
			e.reindexSingleTargetBestEffort(ctx, root, relPath, confined)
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

// clearProposalContested transitions contested -> pending when no active objection
// or rebase conflict remains, and persists the update back to Markdown (#37).
func (e *CoreEngine) clearProposalContested(ctx context.Context, prop memory.Proposal, reason, actor string) {
	if prop.Status != "contested" {
		return
	}
	disc := append([]memory.DiscussionNote{}, prop.Discussion...)
	disc = append(disc, memory.DiscussionNote{
		Timestamp: e.nowRFC3339(),
		Actor:     defaultActor(actor),
		Kind:      "uncontested",
		Body:      "Cleared contested status: " + reason,
	})
	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals SET status = 'pending', discussion_json = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status = 'contested'`,
		marshalJSONString(disc, "[]"), prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	_ = e.logAudit(ctx, e.handles.RW, "proposal.uncontested", "proposal", prop.ProposalID, actor,
		map[string]any{"status": "contested"},
		map[string]any{"status": "pending", "reason": reason},
	)
	if updated, err := e.getProposalByID(ctx, prop.ProposalID); err == nil {
		_, _ = e.writeProposalMarkdown(updated)
	}
}

// markProposalContested updates SQLite status='contested' AND writes the status
// back to proposals/<id>.md so the Markdown source of truth stays in sync.
func (e *CoreEngine) markProposalContested(ctx context.Context, prop memory.Proposal, reason, actor string) {
	if prop.Status == "contested" {
		return
	}
	disc := append([]memory.DiscussionNote{}, prop.Discussion...)
	disc = append(disc, memory.DiscussionNote{
		Timestamp: e.nowRFC3339(),
		Actor:     defaultActor(actor),
		Kind:      "contested",
		Body:      "Marked contested: " + reason,
	})
	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals SET status = 'contested', discussion_json = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		marshalJSONString(disc, "[]"), prop.ProposalID, prop.PatchRev,
	)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	_ = e.logAudit(ctx, e.handles.RW, "proposal.contested", "proposal", prop.ProposalID, actor,
		map[string]any{"status": prop.Status},
		map[string]any{"status": "contested", "reason": reason},
	)
	if updated, err := e.getProposalByID(ctx, prop.ProposalID); err == nil {
		_, _ = e.writeProposalMarkdown(updated)
	}
}

func evidenceKindOrder(kind string) int {
	switch kind {
	case "hit":
		return 1
	case "verified":
		return 2
	case "failed":
		return 3
	default:
		return 4
	}
}

func (e *CoreEngine) targetInCooldown(ctx context.Context, rootID, relPath string, cooldownDays int) (bool, string) {
	relPath = cleanRelPath(relPath)
	cutoff := e.now().UTC().AddDate(0, 0, -cooldownDays)
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT s.created_at
		FROM file_snapshots s
		JOIN proposals p ON p.proposal_id = s.proposal_id
		WHERE s.root_id = ? AND s.rel_path = ? AND p.status = 'applied' AND s.snapshot_id = p.snapshot_id`,
		rootID, relPath,
	)
	if err != nil {
		return false, ""
	}
	defer rows.Close()
	var latest time.Time
	hasLatest := false
	for rows.Next() {
		var ts string
		if err := rows.Scan(&ts); err == nil {
			if parsed, perr := time.Parse(time.RFC3339Nano, ts); perr == nil && parsed.After(cutoff) {
				if !hasLatest || parsed.After(latest) {
					latest = parsed.UTC()
					hasLatest = true
				}
			}
		}
	}
	if !hasLatest {
		return false, ""
	}
	return true, latest.Format(time.RFC3339Nano)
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

func objectionHint(objectionType string) string {
	switch strings.ToLower(strings.TrimSpace(objectionType)) {
	case "narrower":
		return "needs_scope_merge"
	case "conflicts":
		return "needs_judge"
	case "wrong":
		return "needs_ab_test"
	case "outdated":
		return "needs_rebase"
	default:
		return "needs_judge"
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
