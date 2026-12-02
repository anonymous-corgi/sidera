package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Reflect implements memory.Engine.Reflect.
//
//   - mode="diagnose" (default): strictly read-only diagnostic worklist for a
//     Maintenance Conversation Session (never blindly deletes or archives).
//   - mode="propose": proposal-level 4-way admission (ADD, REINFORCE, SUPERSEDE,
//     NOOP) with optional Markdown persistence in proposal_store.
//   - mode="evidence": record independent per-session typed evidence (hit,
//     verified, failed, objection) and write an immutable per-session .md file.
func (e *CoreEngine) Reflect(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "diagnose"
	}

	switch mode {
	case "diagnose":
		return e.reflectDiagnose(ctx, req)
	case "propose":
		return e.reflectPropose(ctx, req)
	case "evidence":
		return e.reflectEvidence(ctx, req)
	default:
		return memory.ReflectResponse{}, fmt.Errorf("unsupported reflect mode %q (expected diagnose, propose, or evidence)", req.Mode)
	}
}

func (e *CoreEngine) reflectDiagnose(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	tasks := req.Tasks
	if len(tasks) == 0 {
		tasks = []string{"stale", "duplicates", "suspects", "promotions", "dormant_sources", "drift"}
	}
	want := func(name string) bool {
		return slices.Contains(tasks, name)
	}

	resp := memory.ReflectResponse{Mode: "diagnose", Status: "ok"}

	if want("stale") {
		stale, err := e.findStaleMemories(ctx, req.Scope)
		if err != nil {
			return resp, err
		}
		resp.StaleMemories = stale
	}

	if want("duplicates") {
		dups, err := e.findDuplicatePairs(ctx, req.Scope)
		if err != nil {
			return resp, err
		}
		resp.DuplicatePairs = dups
	}

	if want("suspects") {
		suspects, err := e.findOverrideSuspects(ctx, req.Scope)
		if err != nil {
			return resp, err
		}
		resp.OverrideSuspects = suspects
	}

	if want("promotions") {
		clusters, err := e.findPromotionClusters(ctx, req.Scope)
		if err != nil {
			return resp, err
		}
		resp.PromotionCandidates = clusters
	}

	if want("dormant_sources") {
		dormant, err := e.findDormantSources(ctx, req.Scope)
		if err != nil {
			return resp, err
		}
		resp.DormantSources = dormant
	}

	if want("drift") {
		drift, err := e.computeDrift(ctx, "", req.Scope, false)
		if err != nil {
			return resp, err
		}
		resp.FileDrift = drift
	}

	return resp, nil
}

func (e *CoreEngine) findStaleMemories(ctx context.Context, scopePrefix string) ([]memory.MemoryCard, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.pinned = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := e.now()
	episodicCutoff := now.AddDate(0, 0, -e.cfg.Lifecycle.EpisodicTTLDays)
	candidateCutoff := now.AddDate(0, 0, -e.cfg.Lifecycle.CandidateTTLDays)

	var out []memory.MemoryCard
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) {
			continue
		}
		isStale := false
		if m.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, m.ExpiresAt); err == nil && !exp.After(now) {
				isStale = true
			}
		}
		if !isStale {
			if lastUsed, err := time.Parse(time.RFC3339, m.LastUsedAt); err == nil {
				if m.Status == "candidate" && lastUsed.Before(candidateCutoff) {
					isStale = true
				} else if m.MemoryType == "episodic" && lastUsed.Before(episodicCutoff) {
					isStale = true
				}
			}
		}
		if isStale {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) findDuplicatePairs(ctx context.Context, scopePrefix string) ([]memory.DuplicatePair, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') ORDER BY m.scope, m.created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byScope := make(map[string][]memory.MemoryCard)
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) {
			continue
		}
		byScope[m.Scope] = append(byScope[m.Scope], m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var pairs []memory.DuplicatePair
	for scope, list := range byScope {
		for i := 0; i < len(list); i++ {
			for j := i + 1; j < len(list); j++ {
				sim := jaccardSimilarity(list[i].Title+" "+list[i].Summary, list[j].Title+" "+list[j].Summary)
				if sim >= 0.55 {
					pairs = append(pairs, memory.DuplicatePair{
						Scope:      scope,
						Similarity: sim,
						First:      list[i],
						Second:     list[j],
					})
					if len(pairs) >= 25 {
						return pairs, nil
					}
				}
			}
		}
	}
	return pairs, nil
}

func (e *CoreEngine) findOverrideSuspects(ctx context.Context, scopePrefix string) ([]memory.MemoryCard, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.override_count >= ? ORDER BY m.override_count DESC`,
		e.cfg.Lifecycle.OverrideSuspectThresh,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.MemoryCard
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, err
		}
		if scopePrefixMatch(m.Scope, scopePrefix) {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) findPromotionClusters(ctx context.Context, scopePrefix string) ([]memory.PromotionCluster, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.hit_count >= ? AND m.override_count = 0 ORDER BY m.scope, m.hit_count DESC`,
		e.cfg.Lifecycle.PromotionHitThreshold,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[string][]memory.MemoryCard)
	var scopeOrder []string
	for rows.Next() {
		m, err := scanMemoryRow(rows, true)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) {
			continue
		}
		if _, exists := grouped[m.Scope]; !exists {
			scopeOrder = append(scopeOrder, m.Scope)
		}
		grouped[m.Scope] = append(grouped[m.Scope], m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	writableTargets, _ := e.listWritableTargets(ctx)

	out := make([]memory.PromotionCluster, 0, len(scopeOrder))
	for _, sc := range scopeOrder {
		var suggested []memory.TargetSummary
		for _, t := range writableTargets {
			if ok, _ := scopeMatches(t.Scope, sc); ok {
				suggested = append(suggested, t)
			}
		}
		if len(suggested) == 0 && len(writableTargets) > 0 {
			maxSug := min(3, len(writableTargets))
			suggested = writableTargets[:maxSug]
		}
		out = append(out, memory.PromotionCluster{
			Scope:            sc,
			Memories:         grouped[sc],
			SuggestedTargets: suggested,
		})
	}
	return out, nil
}

func (e *CoreEngine) listWritableTargets(ctx context.Context) ([]memory.TargetSummary, error) {
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT t.target_id, t.root_id, t.rel_path, r.abs_path, t.role, t.scope, t.title, t.summary,
		       t.tags_json, t.content_hash, t.promotion_policy, t.status, t.last_indexed_at, t.updated_at
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active' AND r.access_mode IN ('write_target', 'read_write')
		ORDER BY t.updated_at DESC LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.TargetSummary
	for rows.Next() {
		var t memory.TargetSummary
		var rootAbs, tagsJSON string
		if err := rows.Scan(
			&t.TargetID, &t.RootID, &t.RelPath, &rootAbs, &t.Role, &t.Scope, &t.Title, &t.Summary,
			&tagsJSON, &t.ContentHash, &t.PromotionPolicy, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		t.Tags = unmarshalStringSlice(tagsJSON)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (e *CoreEngine) findDormantSources(ctx context.Context, scopePrefix string) ([]memory.SourceEntry, error) {
	cutoff := e.now().AddDate(0, 0, -e.cfg.Lifecycle.SourceDormantDays)
	sources, err := e.listSources(ctx, scopePrefix, "active", false, 200)
	if err != nil {
		return nil, err
	}
	var out []memory.SourceEntry
	for _, s := range sources {
		ts := s.LastReferencedAt
		if ts == "" {
			ts = s.UpdatedAt
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil && t.Before(cutoff) {
			out = append(out, s)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// S2: Proposal-Level 4-Way Admission (ADD / REINFORCE / SUPERSEDE / NOOP)
// ---------------------------------------------------------------------------

func (e *CoreEngine) reflectPropose(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	if req.Proposal == nil {
		return memory.ReflectResponse{}, fmt.Errorf("proposal draft is required for mode=propose")
	}
	d := *req.Proposal

	decision := strings.ToUpper(strings.TrimSpace(d.Decision))
	mode := strings.ToLower(strings.TrimSpace(d.Mode))
	if mode == "" {
		mode = "auto_check"
	}

	// Normalize kind / change_kind / target_path / target_ref.
	d.ChangeKind = strings.ToLower(strings.TrimSpace(d.ChangeKind))
	if d.Kind == "" && (d.ChangeKind != "" || strings.TrimSpace(d.Patch) != "") {
		d.Kind = "file_patch"
	}
	if d.Kind == "add" || d.Kind == "modify" || d.Kind == "delete" {
		d.ChangeKind = d.Kind
		d.Kind = "file_patch"
	}
	if d.Kind == "file_patch" && d.ChangeKind == "" && strings.TrimSpace(d.Patch) == "" {
		d.ChangeKind = "modify"
	}

	if d.TargetPath == "" && strings.Contains(d.TargetRef, ":") {
		parts := strings.SplitN(d.TargetRef, ":", 2)
		d.TargetPath = cleanRelPath(parts[1])
	}
	if d.TargetRef == "" && d.TargetPath != "" {
		d.TargetPath = cleanRelPath(d.TargetPath)
		if rootID := e.defaultQuorumRootID(ctx); rootID != "" {
			d.TargetRef = rootID + ":" + d.TargetPath
		} else {
			d.TargetRef = d.TargetPath
		}
	}
	d.TargetRef, d.TargetPath = canonicalTargetRefAndPath(d.TargetRef, d.TargetPath)
	if d.Signature == "" {
		d.Signature = d.Summary
	}
	if d.Summary == "" {
		d.Summary = d.Signature
	}
	if d.Scope == "" && d.TargetPath != "" {
		d.Scope = "path:" + filepath.ToSlash(filepath.Dir(d.TargetPath))
	}

	if decision == "" {
		if mode == "force" {
			decision = "ADD"
		} else {
			cands, err := e.findSimilarProposals(ctx, d.TargetPath, d.TargetRef, d.Signature, d.Summary)
			if err != nil {
				return memory.ReflectResponse{}, err
			}
			if len(cands) > 0 {
				return memory.ReflectResponse{
					Mode:               "propose",
					Status:             "needs_decision",
					ProposalCandidates: cands,
					Meta: map[string]any{
						"hint": "Similar open proposals exist for this target. Re-call Reflect(mode=propose) with decision=ADD|REINFORCE|SUPERSEDE|NOOP and target_proposal_id if applicable.",
					},
				}, nil
			}
			decision = "ADD"
		}
	}

	switch decision {
	case "ADD":
		return e.proposeAdd(ctx, d, req.Actor)
	case "REINFORCE":
		return e.proposeReinforce(ctx, d, req.Actor)
	case "SUPERSEDE":
		return e.proposeSupersede(ctx, d, req.Actor)
	case "NOOP":
		_ = e.logAudit(ctx, e.handles.RW, "proposal.noop", "proposal", d.TargetProposalID, req.Actor, nil, map[string]any{
			"target_ref": d.TargetRef,
			"summary":    d.Summary,
		})
		return memory.ReflectResponse{Mode: "propose", Status: "noop", Action: "NOOP"}, nil
	default:
		return memory.ReflectResponse{}, fmt.Errorf("invalid proposal decision %q (expected ADD, REINFORCE, SUPERSEDE, or NOOP)", d.Decision)
	}
}

func (e *CoreEngine) findSimilarProposals(ctx context.Context, targetPath, targetRef, signature, summary string) ([]memory.Proposal, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('pending', 'contested') ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	normRef, normPath := canonicalTargetRefAndPath(targetRef, targetPath)
	normSig := strings.ToLower(strings.TrimSpace(signature))
	queryText := strings.TrimSpace(signature + " " + summary)
	var matches []memory.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		pRef, pPath := canonicalTargetRefAndPath(p.TargetRef, p.TargetPath)
		sameTarget := (normPath != "" && pPath == normPath) || (normRef != "" && pRef == normRef)
		if !sameTarget {
			continue
		}
		sameSig := normSig != "" && strings.ToLower(strings.TrimSpace(p.Signature)) == normSig
		sim := jaccardSimilarity(queryText, p.Signature+" "+p.Summary)
		if sameSig || sim >= 0.45 {
			matches = append(matches, p)
			if len(matches) >= 3 {
				break
			}
		}
	}
	return matches, rows.Err()
}

func validateEvidenceInput(in memory.EvidenceInput, defaultKind string) (memory.EvidenceInput, error) {
	out := in
	out.Kind = strings.ToLower(strings.TrimSpace(out.Kind))
	if out.Kind == "" && defaultKind != "" {
		out.Kind = defaultKind
	}
	validEvKinds := map[string]bool{"hit": true, "verified": true, "failed": true, "objection": true}
	if !validEvKinds[out.Kind] {
		return out, fmt.Errorf("invalid evidence kind %q (expected hit, verified, failed, or objection)", in.Kind)
	}
	out.RootConvID = strings.TrimSpace(out.RootConvID)
	out.TaskID = strings.TrimSpace(out.TaskID)
	if out.RootConvID == "" || out.TaskID == "" {
		return out, fmt.Errorf("root_conv_id and task_id are required for independent evidence")
	}
	out.ObjectionType = strings.ToLower(strings.TrimSpace(out.ObjectionType))
	if out.Kind == "objection" && out.ObjectionType != "" {
		validObj := map[string]bool{"wrong": true, "narrower": true, "conflicts": true, "outdated": true}
		if !validObj[out.ObjectionType] {
			return out, fmt.Errorf("invalid objection_type %q (expected wrong, narrower, conflicts, or outdated)", in.ObjectionType)
		}
	}
	if out.Kind != "objection" {
		out.ObjectionType = ""
	}
	return out, nil
}

func (e *CoreEngine) proposeAdd(ctx context.Context, d memory.ProposalDraft, actor string) (memory.ReflectResponse, error) {
	validKinds := map[string]bool{
		"promote_to_target": true,
		"file_patch":        true,
		"merge_memories":    true,
		"retire_source":     true,
		"flag_suspect":      true,
		"custom":            true,
	}
	if !validKinds[d.Kind] {
		return memory.ReflectResponse{}, fmt.Errorf("invalid proposal kind %q", d.Kind)
	}
	if d.ChangeKind != "" && d.ChangeKind != "add" && d.ChangeKind != "modify" && d.ChangeKind != "delete" {
		return memory.ReflectResponse{}, fmt.Errorf("invalid change_kind %q (expected add, modify, or delete)", d.ChangeKind)
	}
	if strings.TrimSpace(d.Scope) == "" || strings.TrimSpace(d.TargetRef) == "" || strings.TrimSpace(d.Summary) == "" {
		return memory.ReflectResponse{}, fmt.Errorf("scope, target_ref, and summary are required for proposal")
	}

	// #42: Validate attached evidence UP FRONT before creating the proposal
	// (defaulting empty kind to "hit", matching REINFORCE) so invalid evidence
	// never leaves behind a half-created proposal that retries duplicate.
	var validatedEv *memory.EvidenceInput
	if d.Evidence != nil {
		v, verr := validateEvidenceInput(*d.Evidence, "hit")
		if verr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("invalid attached evidence: %w", verr)
		}
		validatedEv = &v
	}

	// #43 & #44: Reject unknown root_id at propose time for file proposals so
	// misconfigured/missing memory.yaml fails loudly instead of silently writing
	// into an unconfigured local default DB.
	var targetRoot *memory.RootEntry
	var targetRelPath string
	if d.Kind == "file_patch" || d.Kind == "promote_to_target" {
		rootID, rel, hasRoot := splitTargetRef(memory.Proposal{TargetRef: d.TargetRef})
		if !hasRoot {
			return memory.ReflectResponse{}, fmt.Errorf("target_ref for %q must be '<root_id>:<rel_path>' (got %q); register a root or specify -c memory.yaml", d.Kind, d.TargetRef)
		}
		r, rerr := e.getRootByID(ctx, rootID)
		if rerr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("unknown root_id %q in target_ref %q (check memory.yaml roots or pass -c): %w", rootID, d.TargetRef, rerr)
		}
		targetRoot = &r
		targetRelPath = rel
	}

	payload := make(map[string]any)
	for k, v := range d.Payload {
		payload[k] = v
	}
	patchSHA := ""
	if strings.TrimSpace(d.Patch) != "" {
		pd, err := ParseUnifiedDiff(d.Patch)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("invalid unified diff patch: %w", err)
		}
		effKind, kerr := EffectiveChangeKind(pd, d.ChangeKind)
		if kerr != nil {
			return memory.ReflectResponse{}, kerr
		}
		d.ChangeKind = effKind
		if d.TargetPath != "" {
			if err := ValidateDiffTargetPath(pd, d.TargetPath); err != nil {
				return memory.ReflectResponse{}, err
			}
		}
		formatted := FormatUnifiedDiff(pd)
		payload["patch"] = formatted
		patchSHA = canonicalPatchSHA(formatted)
	}

	// #58: Validate risk_class against the quorum root's policy at propose time
	// so typos or unknown classes fail loudly instead of getting skipped forever.
	if targetRoot != nil && targetRoot.PromotionPolicy == "quorum" {
		pol, perr := LoadQuorumPolicy(targetRoot.AbsPath, targetRoot.PolicyFile)
		if perr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("load quorum policy for root %q: %w", targetRoot.RootID, perr)
		}
		if _, rerr := pol.ResolveRuleForChange(targetRelPath, d.RiskClass, d.ChangeKind); rerr != nil {
			return memory.ReflectResponse{}, rerr
		}
	}

	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("acquire propose lock: %w", err)
	}
	defer func() { _ = unlock() }()

	id := strings.TrimSpace(d.ProposalID)
	if id == "" {
		id = e.newID("prop")
	} else {
		// #31: Refuse ADD when proposals/<id>.md already exists on disk (e.g.
		// written by another host sharing proposal_store).
		if _, propDir, _, _, enabled, perr := e.resolveProposalStoreDirs(""); perr == nil && enabled {
			dest := filepath.Join(propDir, sanitizeFilePart(id)+".md")
			if _, serr := os.Stat(dest); serr == nil {
				return memory.ReflectResponse{}, fmt.Errorf("proposal %q already exists on disk (%s); use REINFORCE or SUPERSEDE", id, dest)
			}
		}
	}
	nowStr := e.nowRFC3339()

	_, err = e.handles.RW.ExecContext(ctx, `
		INSERT INTO proposals (
			proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
			base_sha, patch_rev, patch_sha, signature, summary, rationale,
			payload_json, evidence_ids_json, discussion_json, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, '[]', 'pending', ?)`,
		id, d.Kind, d.ChangeKind, d.RiskClass, d.Scope, d.TargetRef, d.TargetPath,
		d.BaseSHA, patchSHA, d.Signature, d.Summary, d.Rationale,
		marshalJSONString(payload, "{}"), marshalJSONString(d.EvidenceIDs, "[]"), nowStr,
	)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("insert proposal: %w", err)
	}

	_ = e.logAudit(ctx, e.handles.RW, "proposal.add", "proposal", id, actor, nil, map[string]any{
		"kind":        d.Kind,
		"change_kind": d.ChangeKind,
		"risk_class":  d.RiskClass,
		"target_ref":  d.TargetRef,
		"patch_rev":   1,
		"patch_sha":   patchSHA,
	})

	prop, err := e.getProposalByID(ctx, id)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if mdPath, merr := e.writeProposalMarkdown(prop); merr != nil {
		return memory.ReflectResponse{}, fmt.Errorf("write proposal markdown: %w", merr)
	} else if mdPath != "" {
		if prop.Payload == nil {
			prop.Payload = make(map[string]any)
		}
		prop.Payload["source_file"] = mdPath
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(prop.Payload, "{}"), id)
	}

	resp := memory.ReflectResponse{
		Mode:     "propose",
		Status:   "applied",
		Action:   "ADD",
		Proposal: &prop,
		Meta:     e.attachConfigMeta(nil),
	}

	// Optionally attach initial typed evidence if supplied in the draft.
	if validatedEv != nil {
		evIn := *validatedEv
		evIn.ProposalID = id
		if evIn.PatchRev <= 0 {
			evIn.PatchRev = 1
		}
		if evIn.PatchSHA == "" && evIn.PatchRev == 1 {
			evIn.PatchSHA = patchSHA
		}
		evResp, eerr := e.recordEvidenceLocked(ctx, evIn, actor)
		if eerr != nil {
			// #42: Proposal was already created; return it with meta.evidence_error
			// instead of dropping the response and causing duplicate ADD retries.
			resp.Meta["evidence_error"] = eerr.Error()
			return resp, nil
		}
		resp.Evidence = evResp.Evidence
		resp.EvidenceFile = evResp.EvidenceFile
	}
	return resp, nil
}

func (e *CoreEngine) proposeReinforce(ctx context.Context, d memory.ProposalDraft, actor string) (memory.ReflectResponse, error) {
	targetID := strings.TrimSpace(d.TargetProposalID)
	if targetID == "" && d.Evidence != nil {
		targetID = strings.TrimSpace(d.Evidence.ProposalID)
	}
	if targetID == "" {
		return memory.ReflectResponse{}, fmt.Errorf("target_proposal_id is required for proposal REINFORCE")
	}
	if d.Evidence == nil {
		return memory.ReflectResponse{}, fmt.Errorf("evidence (root_conv_id, task_id, kind) is required to REINFORCE proposal %q", targetID)
	}
	evIn, verr := validateEvidenceInput(*d.Evidence, "hit")
	if verr != nil {
		return memory.ReflectResponse{}, verr
	}

	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("acquire reinforce lock: %w", err)
	}
	defer func() { _ = unlock() }()

	// #31: Sync this proposal from Markdown before reading patch_rev / patch_sha.
	if err := e.syncSingleProposalFromDisk(ctx, targetID); err != nil {
		return memory.ReflectResponse{}, err
	}

	prop, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	evIn.ProposalID = prop.ProposalID
	if evIn.PatchRev <= 0 {
		evIn.PatchRev = prop.PatchRev
	}
	evResp, err := e.recordEvidenceLocked(ctx, evIn, actor)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	updated, _ := e.getProposalByID(ctx, prop.ProposalID)
	evResp.Mode = "propose"
	evResp.Action = "REINFORCE"
	evResp.Proposal = &updated
	evResp.Meta = e.attachConfigMeta(evResp.Meta)
	return evResp, nil
}

func (e *CoreEngine) proposeSupersede(ctx context.Context, d memory.ProposalDraft, actor string) (memory.ReflectResponse, error) {
	targetID := strings.TrimSpace(d.TargetProposalID)
	if targetID == "" {
		return memory.ReflectResponse{}, fmt.Errorf("target_proposal_id is required for proposal SUPERSEDE")
	}
	var validatedEv *memory.EvidenceInput
	if d.Evidence != nil {
		v, verr := validateEvidenceInput(*d.Evidence, "hit")
		if verr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("invalid attached evidence: %w", verr)
		}
		validatedEv = &v
	}

	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("acquire supersede lock: %w", err)
	}
	defer func() { _ = unlock() }()

	// #31: Refresh proposal from Markdown under lock so SUPERSEDE increments
	// from disk's latest patch_rev and never overwrites another host's rev.
	if err := e.syncSingleProposalFromDisk(ctx, targetID); err != nil {
		return memory.ReflectResponse{}, err
	}

	oldProp, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if oldProp.Status != "pending" && oldProp.Status != "contested" {
		return memory.ReflectResponse{}, fmt.Errorf("cannot SUPERSEDE proposal %q in status %q (expected pending or contested)", targetID, oldProp.Status)
	}

	newRev := oldProp.PatchRev + 1
	payload := make(map[string]any)
	for k, v := range oldProp.Payload {
		payload[k] = v
	}
	for k, v := range d.Payload {
		payload[k] = v
	}
	delete(payload, "_malformed_source")

	changeKind := d.ChangeKind
	patchSHA := oldProp.PatchSHA
	if strings.TrimSpace(d.Patch) != "" {
		pd, err := ParseUnifiedDiff(d.Patch)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("invalid unified diff patch: %w", err)
		}
		effKind, kerr := EffectiveChangeKind(pd, changeKind)
		if kerr != nil {
			return memory.ReflectResponse{}, kerr
		}
		changeKind = effKind
		targetPath := d.TargetPath
		if targetPath == "" {
			targetPath = oldProp.TargetPath
		}
		if targetPath == "" {
			if _, rel, ok := splitTargetRef(oldProp); ok {
				targetPath = rel
			}
		}
		if targetPath != "" {
			if err := ValidateDiffTargetPath(pd, targetPath); err != nil {
				return memory.ReflectResponse{}, err
			}
		}
		formatted := FormatUnifiedDiff(pd)
		payload["patch"] = formatted
		patchSHA = canonicalPatchSHA(formatted)
	}
	if changeKind == "" {
		changeKind = oldProp.ChangeKind
	}

	baseSHA := d.BaseSHA
	if baseSHA == "" {
		baseSHA = oldProp.BaseSHA
	}
	summary := d.Summary
	if summary == "" {
		summary = oldProp.Summary
	}
	rationale := d.Rationale
	if rationale == "" {
		rationale = oldProp.Rationale
	}
	signature := d.Signature
	if signature == "" {
		signature = oldProp.Signature
	}
	riskClass := d.RiskClass
	if riskClass == "" {
		riskClass = oldProp.RiskClass
	}
	// #58: Validate risk_class on quorum roots during SUPERSEDE too.
	if rootID, rel, ok := splitTargetRef(oldProp); ok && (oldProp.Kind == "file_patch" || oldProp.Kind == "promote_to_target") {
		if r, rerr := e.getRootByID(ctx, rootID); rerr == nil && r.PromotionPolicy == "quorum" {
			pol, perr := LoadQuorumPolicy(r.AbsPath, r.PolicyFile)
			if perr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("load quorum policy for root %q: %w", r.RootID, perr)
			}
			if _, rrErr := pol.ResolveRuleForChange(rel, riskClass, changeKind); rrErr != nil {
				return memory.ReflectResponse{}, rrErr
			}
		}
	}

	nowStr := e.nowRFC3339()
	disc := append([]memory.DiscussionNote{}, oldProp.Discussion...)
	disc = append(disc, memory.DiscussionNote{
		Timestamp: nowStr,
		Actor:     defaultActor(actor),
		Kind:      "supersede",
		Body:      fmt.Sprintf("Superseded to patch_rev %d: %s", newRev, summary),
	})

	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals
		SET change_kind = ?, risk_class = ?, base_sha = ?, patch_rev = ?, patch_sha = ?, signature = ?,
		    summary = ?, rationale = ?, payload_json = ?, discussion_json = ?, status = 'pending'
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		changeKind, riskClass, baseSHA, newRev, patchSHA, signature,
		summary, rationale, marshalJSONString(payload, "{}"), marshalJSONString(disc, "[]"), targetID, oldProp.PatchRev,
	)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("supersede proposal: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ReflectResponse{}, fmt.Errorf("cannot SUPERSEDE proposal %q: concurrent status or patch_rev change", targetID)
	}

	_ = e.logAudit(ctx, e.handles.RW, "proposal.supersede", "proposal", targetID, actor,
		map[string]any{"patch_rev": oldProp.PatchRev, "patch_sha": oldProp.PatchSHA, "status": oldProp.Status},
		map[string]any{"patch_rev": newRev, "patch_sha": patchSHA, "status": "pending"},
	)

	updated, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if mdPath, merr := e.writeProposalMarkdown(updated); merr != nil {
		return memory.ReflectResponse{}, fmt.Errorf("update proposal markdown: %w", merr)
	} else if mdPath != "" {
		if updated.Payload == nil {
			updated.Payload = make(map[string]any)
		}
		updated.Payload["source_file"] = mdPath
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(updated.Payload, "{}"), targetID)
	}

	resp := memory.ReflectResponse{
		Mode:     "propose",
		Status:   "applied",
		Action:   "SUPERSEDE",
		Proposal: &updated,
		Meta:     e.attachConfigMeta(nil),
	}
	if validatedEv != nil {
		evIn := *validatedEv
		evIn.ProposalID = targetID
		evIn.PatchRev = newRev
		evIn.PatchSHA = patchSHA
		evResp, eerr := e.recordEvidenceLocked(ctx, evIn, actor)
		if eerr != nil {
			resp.Meta["evidence_error"] = eerr.Error()
			return resp, nil
		}
		resp.Evidence = evResp.Evidence
		resp.EvidenceFile = evResp.EvidenceFile
	}
	return resp, nil
}

// ---------------------------------------------------------------------------
// S2: Typed Independent Evidence Recording
// ---------------------------------------------------------------------------

func (e *CoreEngine) reflectEvidence(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	if req.Evidence == nil {
		return memory.ReflectResponse{}, fmt.Errorf("evidence is required for mode=evidence")
	}
	return e.recordEvidence(ctx, *req.Evidence, req.Actor)
}

func (e *CoreEngine) recordEvidence(ctx context.Context, in memory.EvidenceInput, actor string) (memory.ReflectResponse, error) {
	if strings.TrimSpace(in.ProposalID) == "" {
		return memory.ReflectResponse{}, fmt.Errorf("proposal_id is required for evidence")
	}
	unlock, err := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("acquire evidence lock: %w", err)
	}
	defer func() { _ = unlock() }()

	// #31: Sync target proposal from Markdown before defaulting patch_rev / patch_sha.
	if err := e.syncSingleProposalFromDisk(ctx, in.ProposalID); err != nil {
		return memory.ReflectResponse{}, err
	}
	return e.recordEvidenceLocked(ctx, in, actor)
}

func (e *CoreEngine) recordEvidenceLocked(ctx context.Context, in memory.EvidenceInput, actor string) (memory.ReflectResponse, error) {
	if strings.TrimSpace(in.ProposalID) == "" {
		return memory.ReflectResponse{}, fmt.Errorf("proposal_id is required for evidence")
	}
	v, err := validateEvidenceInput(in, "")
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	kind := v.Kind
	objType := v.ObjectionType

	prop, err := e.getProposalByID(ctx, in.ProposalID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}

	patchRev := in.PatchRev
	if patchRev <= 0 {
		patchRev = prop.PatchRev
	}
	patchSHA := strings.TrimSpace(in.PatchSHA)
	if patchSHA == "" && patchRev == prop.PatchRev {
		patchSHA = strings.TrimSpace(prop.PatchSHA)
		if patchSHA == "" {
			if rawPatch, ok := stringField(prop.Payload, "patch"); ok {
				patchSHA = canonicalPatchSHA(rawPatch)
			}
		}
	}

	nowStr := e.nowRFC3339()
	ev := memory.ProposalEvidence{
		EvidenceID:    e.newID("evi"),
		ProposalID:    prop.ProposalID,
		Kind:          kind,
		PatchRev:      patchRev,
		PatchSHA:      patchSHA,
		RootConvID:    v.RootConvID,
		TaskID:        v.TaskID,
		TaskType:      strings.TrimSpace(in.TaskType),
		Identity:      strings.TrimSpace(in.Identity),
		ObjectionType: objType,
		Note:          strings.TrimSpace(in.Note),
		CreatedAt:     nowStr,
	}

	// Compute deterministic Markdown destination path before opening the DB tx
	// so the immediate DB transaction atomically claims the unique slot BEFORE
	// writing to disk (eliminating the file-before-DB TOCTOU race).
	plannedMDFile, mdEnabled, err := e.evidenceMarkdownPath(ev)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("resolve evidence markdown path: %w", err)
	}
	ev.SourceFile = plannedMDFile

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO proposal_evidence (
			evidence_id, proposal_id, kind, patch_rev, patch_sha, root_conv_id, task_id,
			task_type, identity, objection_type, note, source_file, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(proposal_id, patch_rev, root_conv_id, task_id, kind) DO NOTHING`,
		ev.EvidenceID, ev.ProposalID, ev.Kind, ev.PatchRev, ev.PatchSHA, ev.RootConvID, ev.TaskID,
		ev.TaskType, ev.Identity, ev.ObjectionType, ev.Note, ev.SourceFile, ev.CreatedAt,
	)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("insert proposal_evidence: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var existingID string
		_ = tx.QueryRowContext(ctx, `
			SELECT evidence_id FROM proposal_evidence
			WHERE proposal_id = ? AND patch_rev = ? AND root_conv_id = ? AND task_id = ? AND kind = ?`,
			ev.ProposalID, ev.PatchRev, ev.RootConvID, ev.TaskID, ev.Kind,
		).Scan(&existingID)
		return memory.ReflectResponse{
			Mode:   "evidence",
			Status: "duplicate",
			Action: strings.ToUpper(kind),
			Meta: e.attachConfigMeta(map[string]any{
				"existing_evidence_id": existingID,
				"hint":                 "Independent evidence already recorded for this (proposal_id, patch_rev, root_conv_id, task_id, kind).",
			}),
		}, nil
	}

	if _, err := tx.ExecContext(ctx, `UPDATE proposals SET last_evidence_at = ? WHERE proposal_id = ?`, nowStr, prop.ProposalID); err != nil {
		return memory.ReflectResponse{}, err
	}

	if err := e.logAudit(ctx, tx, "evidence.add", "proposal", prop.ProposalID, actor, nil, map[string]any{
		"evidence_id":    ev.EvidenceID,
		"kind":           ev.Kind,
		"patch_rev":      ev.PatchRev,
		"patch_sha":      ev.PatchSHA,
		"root_conv_id":   ev.RootConvID,
		"task_id":        ev.TaskID,
		"objection_type": ev.ObjectionType,
	}); err != nil {
		return memory.ReflectResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return memory.ReflectResponse{}, err
	}

	var mdFile string
	if mdEnabled {
		mdFile, err = e.writeEvidenceMarkdown(ev, in.CounterPatch)
		if err != nil {
			// Roll back DB evidence row if Markdown source-of-truth write failed.
			_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM proposal_evidence WHERE evidence_id = ?`, ev.EvidenceID)
			return memory.ReflectResponse{}, fmt.Errorf("write evidence markdown: %w", err)
		}
	}

	return memory.ReflectResponse{
		Mode:         "evidence",
		Status:       "applied",
		Action:       strings.ToUpper(kind),
		Evidence:     &ev,
		EvidenceFile: mdFile,
		Meta:         e.attachConfigMeta(nil),
	}, nil
}

func (e *CoreEngine) getProposalByID(ctx context.Context, proposalID string) (memory.Proposal, error) {
	row := e.handles.RO.QueryRowContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE proposal_id = ?`, proposalID)
	p, err := scanProposal(row)
	if err != nil {
		return p, fmt.Errorf("load proposal %q: %w", proposalID, err)
	}
	return p, nil
}
