package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Reflect implements memory.Engine.Reflect.
//
// In default mode="diagnose", Reflect is strictly read-only: it never blindly
// deletes or archives memories. Instead, it compiles an actionable diagnostic
// worklist for an AI Maintenance Conversation Session to reason over.
// In mode="propose", it queues a structured pending proposal for human Resolve.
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
	default:
		return memory.ReflectResponse{}, fmt.Errorf("unsupported reflect mode %q (expected diagnose or propose)", req.Mode)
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

	resp := memory.ReflectResponse{Mode: "diagnose"}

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

	// Load writable targets to suggest promotion destinations.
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

func (e *CoreEngine) reflectPropose(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	if req.Proposal == nil {
		return memory.ReflectResponse{}, fmt.Errorf("proposal draft is required for mode=propose")
	}
	d := *req.Proposal
	validKinds := map[string]bool{
		"promote_to_target": true,
		"merge_memories":    true,
		"retire_source":     true,
		"flag_suspect":      true,
		"custom":            true,
	}
	if !validKinds[d.Kind] {
		return memory.ReflectResponse{}, fmt.Errorf("invalid proposal kind %q", d.Kind)
	}
	if strings.TrimSpace(d.Scope) == "" || strings.TrimSpace(d.TargetRef) == "" || strings.TrimSpace(d.Summary) == "" {
		return memory.ReflectResponse{}, fmt.Errorf("scope, target_ref, and summary are required for proposal")
	}

	id := e.newID("prop")
	nowStr := e.nowRFC3339()
	payloadJSON := marshalJSONString(d.Payload, "{}")
	evidenceJSON := marshalJSONString(d.EvidenceIDs, "[]")

	_, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO proposals (
			proposal_id, kind, scope, target_ref, summary, rationale,
			payload_json, evidence_ids_json, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		id, d.Kind, d.Scope, d.TargetRef, d.Summary, d.Rationale,
		payloadJSON, evidenceJSON, nowStr,
	)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("insert proposal: %w", err)
	}

	_ = e.logAudit(ctx, e.handles.RW, "proposal.create", "proposal", id, req.Actor, nil, map[string]any{
		"kind":       d.Kind,
		"scope":      d.Scope,
		"target_ref": d.TargetRef,
		"summary":    d.Summary,
	})

	prop, err := e.getProposalByID(ctx, id)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	return memory.ReflectResponse{
		Mode:     "propose",
		Proposal: &prop,
	}, nil
}

func (e *CoreEngine) getProposalByID(ctx context.Context, proposalID string) (memory.Proposal, error) {
	row := e.handles.RO.QueryRowContext(ctx, `
		SELECT proposal_id, kind, scope, target_ref, summary, rationale, payload_json, evidence_ids_json,
		       status, created_at, COALESCE(resolved_at, ''), COALESCE(resolved_by, ''), COALESCE(resolution_note, '')
		FROM proposals WHERE proposal_id = ?`, proposalID)
	p, err := scanProposal(row)
	if err != nil {
		return p, fmt.Errorf("load proposal %q: %w", proposalID, err)
	}
	return p, nil
}
