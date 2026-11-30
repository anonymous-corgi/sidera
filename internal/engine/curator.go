package engine

import (
	"context"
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
	var syncWarnings []string
	if !req.SkipSync {
		var err error
		_, _, syncWarnings, err = e.syncProposalsFromMarkdown(ctx, "")
		if err != nil {
			return memory.ResolveResponse{}, fmt.Errorf("sync markdown proposals: %w", err)
		}
	}

	// 2. Load active quorum roots.
	_, writeRoots, err := e.listRoots(ctx, false)
	if err != nil {
		return memory.ResolveResponse{}, err
	}
	quorumRoots := make(map[string]memory.RootEntry)
	policies := make(map[string]QuorumPolicy)
	for _, r := range writeRoots {
		if r.PromotionPolicy != "quorum" {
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

	// 3. Load open proposals (pending or contested).
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('pending', 'contested') ORDER BY created_at ASC`)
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

	var outcomes []memory.CuratorOutcome
	var affected []string

	for _, prop := range openProps {
		rootID, relPath, ok := splitTargetRef(prop)
		if !ok {
			continue
		}
		root, isQuorum := quorumRoots[rootID]
		if !isQuorum {
			continue
		}
		pol := policies[rootID]
		outcome, appliedID := e.evaluateQuorumProposal(ctx, root, pol, prop, relPath, req.DryRun, actor)
		outcomes = append(outcomes, outcome)
		if appliedID != "" {
			affected = append(affected, appliedID)
		}
	}

	status := "settled"
	if req.DryRun {
		status = "dry_run"
	}
	var meta map[string]any
	if len(syncWarnings) > 0 {
		meta = map[string]any{"sync_warnings": syncWarnings}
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

	// 1. Resolve component-wise strictest effective rule across declared risk_class,
	//    matching path_rules, and change_kind floors (e.g. delete floor).
	rule, err := pol.ResolveRuleForChange(relPath, prop.RiskClass, prop.ChangeKind)
	if err != nil {
		out.Status = "skipped"
		out.Reason = err.Error()
		return out, ""
	}
	out.RiskClass = rule.RiskClass
	out.RequiredQuorum = rule.Quorum
	out.RequiredVerified = rule.RequireVerified

	if rule.Protected || rule.HumanOnly {
		out.Status = "human_required"
		out.Hints = []string{"needs_human"}
		if rule.Protected {
			out.Reason = fmt.Sprintf("path %q is protected by policy; human approval required", relPath)
		} else {
			out.Reason = fmt.Sprintf("risk_class %q is human_only", rule.RiskClass)
		}
		return out, ""
	}

	// 2. Parse unified diff, verify header path matches target, & run deterministic linter.
	rawPatch, _ := stringField(prop.Payload, "patch")
	var pd *ParsedDiff
	if strings.TrimSpace(rawPatch) != "" {
		parsed, perr := ParseUnifiedDiff(rawPatch)
		if perr != nil {
			out.Status = "lint_failed"
			out.LintIssues = []string{fmt.Sprintf("invalid_diff: %v", perr)}
			out.Reason = "patch could not be parsed as unified diff"
			return out, ""
		}
		if verr := ValidateDiffTargetPath(parsed, relPath); verr != nil {
			out.Status = "lint_failed"
			out.LintIssues = []string{verr.Error()}
			out.Reason = "patch header path does not match target_ref"
			return out, ""
		}
		pd = parsed
		out.DiffLines = pd.DiffLines
	} else if prop.ChangeKind == "delete" {
		if strings.TrimSpace(prop.BaseSHA) == "" {
			out.Status = "lint_failed"
			out.LintIssues = []string{"missing_base_sha: delete proposal requires base_sha"}
			out.Reason = "delete proposal missing base_sha"
			return out, ""
		}
		pd = &ParsedDiff{IsDelete: true}
	} else {
		out.Status = "lint_failed"
		out.LintIssues = []string{"missing_patch: no unified diff found in proposal"}
		out.Reason = "proposal has no unified diff patch"
		return out, ""
	}

	if issues := LintPatchWithLimits(pd, rawPatch, rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines); len(issues) > 0 {
		out.Status = "lint_failed"
		out.LintIssues = issues
		out.Reason = fmt.Sprintf("failed %d lint check(s)", len(issues))
		return out, ""
	}

	// 3. Cooldown check against recent applied snapshots on the same target path.
	if rule.CooldownDays > 0 {
		if inCooldown, lastApplied := e.targetInCooldown(ctx, root.RootID, relPath, rule.CooldownDays); inCooldown {
			out.Status = "cooldown"
			out.Reason = fmt.Sprintf("target %q was modified at %s (within %d-day cooldown)", relPath, lastApplied, rule.CooldownDays)
			return out, ""
		}
	}

	// 4. Load ALL evidence (no 500-row cap), anchor rolling window on newest evidence,
	//    resolve latest-wins vote per (root_conv_id, task_id), and check active objections.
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
			// Reject unparseable timestamps rather than letting them bypass
			// rolling windows, expiry, or latest-wins ordering.
			continue
		}
		validEv = append(validEv, timedEvidence{ev: ev, ts: t.UTC()})
	}

	// Anchor rolling_window_days on the proposal's newest evidence timestamp so
	// rare problems can keep accumulating votes; keep objection_timeout_days
	// anchored on real wall-clock now().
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

	// Sort chronologically by time.Time (never raw strings) with deterministic
	// tie-breaker (hit < verified < failed) so latest-wins per (root_conv_id, task_id)
	// handles timezone offsets and fractional seconds accurately.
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
		taskType := strings.TrimSpace(ev.TaskType)
		if taskType == "" {
			taskType = cur.taskType
		}

		switch ev.Kind {
		case "hit":
			// A subsequent hit does not downgrade an already-verified vote from the same session+task,
			// but does supersede an earlier failed vote.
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
			// Latest failed vote cancels any earlier hit/verified (including verifiedCurRev) from this session+task.
			votesByKey[voteKey] = sessionVote{
				kind:           "failed",
				verifiedCurRev: false,
				taskType:       "",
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
		out.Status = "not_yet"
		out.Reason = fmt.Sprintf("net_votes=%d/%d, verified_current_rev=%d/%d",
			out.NetVotes, rule.Quorum, out.VerifiedCurrentRev, rule.RequireVerified)
		if rule.MinDistinctTaskTypes > 0 {
			out.Reason += fmt.Sprintf(", distinct_task_types=%d/%d", len(distinctTaskTypes), rule.MinDistinctTaskTypes)
		}
		return out, ""
	}

	// 5. Verify path confinement and unified diff applicability (exact or 3-way context offset).
	confined, err := confinedPath(root.AbsPath, relPath, true)
	if err != nil {
		out.Status = "lint_failed"
		out.LintIssues = []string{fmt.Sprintf("path_confinement: %v", err)}
		out.Reason = err.Error()
		return out, ""
	}

	curBytes, rerr := os.ReadFile(confined)
	existed := rerr == nil
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		out.Status = "skipped"
		out.Reason = fmt.Sprintf("read target file: %v", rerr)
		return out, ""
	}

	newBytes, isDelete, usedFuzzy, aerr := ApplyUnifiedDiff(curBytes, existed, pd, prop.BaseSHA)
	if aerr != nil {
		if errors.Is(aerr, ErrNeedsRebase) {
			out.Status = "contested"
			out.Hints = []string{"needs_rebase"}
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
		if usedFuzzy {
			out.Reason = "quorum met; patch applies cleanly via 3-way context offset (dry-run)"
		} else {
			out.Reason = "quorum met; patch applies cleanly (dry-run)"
		}
		return out, ""
	}

	if !canMutate {
		out.Status = "blocked_by_config"
		out.Reason = "quorum met, but lifecycle.quorum_live_apply is false (enable explicitly in memory.yaml for live writes)"
		return out, ""
	}

	// 7. Live apply with pre-write snapshot + atomic write + target re-index + audit.
	snapID, err := e.applyPatchWithSnapshot(ctx, root, prop, relPath, confined, curBytes, existed, newBytes, isDelete, actor)
	if err != nil {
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
		WHERE proposal_id = ? AND status IN ('pending', 'contested')`,
		marshalJSONString(disc, "[]"), prop.ProposalID,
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
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		return parts[0], filepath.ToSlash(strings.TrimPrefix(parts[1], "./")), true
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
