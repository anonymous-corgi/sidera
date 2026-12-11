package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

const proposalSelectCols = `
	proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
	base_sha, patch_rev, patch_sha, signature, summary, rationale, payload_json,
	evidence_ids_json, discussion_json, snapshot_id, status, created_by,
	revised_by, authors_json, approved_patch_rev, approved_patch_sha, approved_by, applied_by,
	created_at, COALESCE(resolved_at, ''),
	COALESCE(resolved_by, ''), COALESCE(resolution_note, '')`

const targetSelectCols = `
	t.target_id, t.target_key, t.root_id, t.rel_path, r.abs_path,
	t.family_key, t.parent_skill_key, t.role, t.scope, t.title, t.summary, t.enriched_summary,
	t.tags_json, t.aliases_json, t.knowledge_kind, t.volatility, t.canonical_status, t.superseded_by,
	t.authority_weight, t.verified_at, t.enriched_hash, t.content_hash, t.content_changed_at,
	t.inlink_count, COALESCE(ts.impression_count, 0), COALESCE(ts.adoption_count, 0), COALESCE(ts.negative_count, 0),
	t.promotion_policy, t.status, t.last_indexed_at, t.updated_at`

func scanTargetSummary(scanner interface{ Scan(dest ...any) error }) (memory.TargetSummary, error) {
	var t memory.TargetSummary
	var rootAbs, tagsJSON, aliasesJSON string
	if err := scanner.Scan(
		&t.TargetID, &t.TargetKey, &t.RootID, &t.RelPath, &rootAbs,
		&t.FamilyKey, &t.ParentSkillKey, &t.Role, &t.Scope, &t.Title, &t.Summary, &t.EnrichedSummary,
		&tagsJSON, &aliasesJSON, &t.KnowledgeKind, &t.Volatility, &t.CanonicalStatus, &t.SupersededBy,
		&t.AuthorityWeight, &t.VerifiedAt, &t.EnrichedHash, &t.ContentHash, &t.ContentChangedAt,
		&t.InlinkCount, &t.ImpressionCount, &t.AdoptionCount, &t.NegativeCount,
		&t.PromotionPolicy, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
	); err != nil {
		return t, err
	}
	t.AbsPath = filepath.Join(rootAbs, t.RelPath)
	t.Tags = unmarshalStringSlice(tagsJSON)
	t.Aliases = unmarshalStringSlice(aliasesJSON)
	return t, nil
}

// Catalog implements memory.Engine.Catalog (strictly read-only).
func (e *CoreEngine) Catalog(ctx context.Context, req memory.CatalogRequest) (memory.CatalogResponse, error) {
	view := req.View
	if view == "" {
		view = "l0"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}

	pendingCount, err := e.countPendingProposals(ctx)
	if err != nil {
		return memory.CatalogResponse{}, err
	}

	resp := memory.CatalogResponse{
		View:             view,
		PendingProposals: pendingCount,
	}

	switch view {
	case "l0":
		return e.catalogL0(ctx, req, resp)
	case "index":
		return e.catalogIndex(ctx, req, resp)
	case "roots":
		scanRoots, writeRoots, err := e.listRoots(ctx, req.IncludeDormant)
		if err != nil {
			return resp, err
		}
		resp.ScanRoots = scanRoots
		resp.WriteRoots = writeRoots
		return resp, nil
	case "targets":
		targets, err := e.listTargets(ctx, req.ScopePrefix, req.Status, limit)
		if err != nil {
			return resp, err
		}
		resp.Targets = targets
		return resp, nil
	case "sources":
		sources, err := e.listSources(ctx, req.ScopePrefix, req.Status, req.IncludeDormant, limit)
		if err != nil {
			return resp, err
		}
		resp.Sources = sources
		return resp, nil
	case "proposals":
		proposals, total, err := e.listProposals(ctx, req.ScopePrefix, req.Status, limit)
		if err != nil {
			return resp, err
		}
		resp.Proposals = proposals
		resp.ProposalsTotal = total
		resp.ProposalsTruncated = total > len(proposals)
		resp.Truncated = resp.ProposalsTruncated
		return resp, nil
	case "curation_history":
		hist, warn, err := e.listCurationHistory(ctx, req.EntityID, limit)
		if err != nil {
			return resp, err
		}
		resp.CurationHistory = hist
		if warn != "" {
			if resp.Meta == nil {
				resp.Meta = map[string]any{}
			}
			resp.Meta["warning"] = warn
			resp.Meta["source"] = "local_fallback"
		}
		return resp, nil
	case "audit":
		events, err := e.listAuditEvents(ctx, req.EntityID, limit)
		if err != nil {
			return resp, err
		}
		resp.AuditEvents = events
		return resp, nil
	default:
		return resp, fmt.Errorf("unsupported catalog view %q (expected l0, index, roots, targets, sources, proposals, curation_history, or audit)", view)
	}
}

// extractFrontmatterDescription reads only the YAML frontmatter description
// field from a Markdown file if present (used by #213 catalog --view index).
func extractFrontmatterDescription(absPath string) string {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return ""
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return ""
	}
	rest := strings.TrimPrefix(s, "---\n")
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return ""
	}
	var fm struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(rest[:idx]), &fm); err != nil {
		return ""
	}
	return strings.TrimSpace(fm.Description)
}

// catalogIndex implements #213 + #228: compact one-line-per-active-document view
// replacing hand-maintained index files. Excludes archived docs, skill sub-assets
// (folded under their parent SKILL.md), memory.yaml, and each root's policy_file.
// Returns path, title, and full when_to_use bounded at the view's max_tokens cap
// (not truncated per entry at 200 chars).
func (e *CoreEngine) catalogIndex(ctx context.Context, req memory.CatalogRequest, resp memory.CatalogResponse) (memory.CatalogResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	maxTokens := req.MaxTokens

	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT t.root_id, t.rel_path, r.abs_path, COALESCE(r.policy_file, ''), COALESCE(t.parent_skill_key, ''),
		       t.scope, t.title, t.summary, t.enriched_summary
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active' AND t.canonical_status != 'archived'
		ORDER BY t.root_id ASC, t.rel_path ASC`)
	if err != nil {
		return resp, err
	}
	defer rows.Close()

	cfgAbs := ""
	if strings.TrimSpace(e.cfg.LoadedFrom) != "" {
		cfgAbs = resolveAbsForExclusion(e.cfg.LoadedFrom)
	}

	var entries []memory.IndexEntry
	total := 0
	for rows.Next() {
		var rid, rel, rootAbs, policyFile, parentSkillKey, scope, title, summary, enriched string
		if err := rows.Scan(&rid, &rel, &rootAbs, &policyFile, &parentSkillKey, &scope, &title, &summary, &enriched); err != nil {
			return resp, err
		}
		// #228: Exclude skill sub-assets folded under their parent SKILL.md.
		if strings.TrimSpace(parentSkillKey) != "" {
			continue
		}
		// #228: Exclude Sidera's own config (memory.yaml) and the root's policy_file.
		fullPath := filepath.Join(rootAbs, filepath.FromSlash(rel))
		fullResolved := resolveAbsForExclusion(fullPath)
		if cfgAbs != "" && fullResolved == cfgAbs {
			continue
		}
		if strings.TrimSpace(policyFile) != "" {
			polPath := policyFile
			if !filepath.IsAbs(polPath) && !strings.HasPrefix(polPath, "~/") {
				polPath = filepath.Join(rootAbs, polPath)
			}
			if polAbs := resolveAbsForExclusion(polPath); polAbs != "" && fullResolved == polAbs {
				continue
			}
		}
		if !scopePrefixMatch(scope, req.ScopePrefix) {
			continue
		}
		total++
		if len(entries) >= limit {
			continue
		}
		when := extractFrontmatterDescription(fullPath)
		if when == "" {
			when = strings.TrimSpace(enriched)
		}
		if when == "" {
			when = strings.TrimSpace(summary)
		}
		// Keep compact single-line representation without an arbitrary per-entry 200-char cap (#228).
		when = strings.Join(strings.Fields(when), " ")
		entries = append(entries, memory.IndexEntry{
			RootID:    rid,
			RelPath:   cleanRelPath(rel),
			Title:     strings.TrimSpace(title),
			WhenToUse: when,
		})
	}
	if err := rows.Err(); err != nil {
		return resp, err
	}

	truncated := total > len(entries)
	if maxTokens > 0 {
		estimate := func(list []memory.IndexEntry) int {
			b, _ := json.Marshal(list)
			return (len(b) + 3) / 4
		}
		for len(entries) > 0 && estimate(entries) > maxTokens {
			entries = entries[:len(entries)-1]
			truncated = true
		}
		resp.EstimatedTokens = estimate(entries)
	}

	resp.IndexEntries = entries
	resp.TargetsTotal = total
	resp.TargetsTruncated = truncated
	resp.Truncated = truncated
	return resp, nil
}

func (e *CoreEngine) catalogL0(ctx context.Context, req memory.CatalogRequest, resp memory.CatalogResponse) (memory.CatalogResponse, error) {
	scanRoots, writeRoots, err := e.listRoots(ctx, req.IncludeDormant)
	if err != nil {
		return resp, err
	}
	scopes, err := e.aggregateScopes(ctx, req.ScopePrefix)
	if err != nil {
		return resp, err
	}
	sources, err := e.listSources(ctx, req.ScopePrefix, "", req.IncludeDormant, 30)
	if err != nil {
		return resp, err
	}
	targets, err := e.listTargets(ctx, req.ScopePrefix, "active", 30)
	if err != nil {
		return resp, err
	}

	resp.ScanRoots = scanRoots
	resp.WriteRoots = writeRoots
	resp.Scopes = scopes
	resp.Sources = sources
	resp.Targets = targets

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = e.cfg.Search.CatalogMaxTokens
	}

	estimate := func(r memory.CatalogResponse) int {
		b, _ := json.Marshal(r)
		return (len(b) + 3) / 4
	}
	est := estimate(resp)
	for est > maxTokens {
		if len(resp.Targets) > 0 {
			resp.Targets = resp.Targets[:len(resp.Targets)-1]
			resp.Truncated = true
		} else if len(resp.Sources) > 0 {
			resp.Sources = resp.Sources[:len(resp.Sources)-1]
			resp.Truncated = true
		} else if len(resp.Scopes) > 1 {
			resp.Scopes = resp.Scopes[:len(resp.Scopes)-1]
			resp.Truncated = true
		} else {
			break
		}
		est = estimate(resp)
	}
	resp.EstimatedTokens = est
	return resp, nil
}

func (e *CoreEngine) countPendingProposals(ctx context.Context) (int, error) {
	var n int
	err := e.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM proposals WHERE status IN ('pending', 'contested')`).Scan(&n)
	return n, err
}

func (e *CoreEngine) listRoots(ctx context.Context, includeDisabled bool) (scanRoots, writeRoots []memory.RootEntry, err error) {
	query := `SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at FROM knowledge_roots`
	if !includeDisabled {
		query += ` WHERE status = 'active'`
	}
	query += ` ORDER BY root_id ASC`

	rows, err := e.handles.RO.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var r memory.RootEntry
		var excludeJSON, roleRulesJSON string
		if err := rows.Scan(&r.RootID, &r.AbsPath, &r.AccessMode, &r.DefaultRole, &r.PromotionPolicy, &r.PolicyFile, &excludeJSON, &roleRulesJSON, &r.Origin, &r.Status, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, nil, err
		}
		r.ExcludePaths = unmarshalStringSlice(excludeJSON)
		r.RoleRules = unmarshalRoleRules(roleRulesJSON)
		if r.AccessMode == "scan_only" {
			scanRoots = append(scanRoots, r)
		} else {
			writeRoots = append(writeRoots, r)
		}
	}
	return scanRoots, writeRoots, rows.Err()
}

func (e *CoreEngine) aggregateScopes(ctx context.Context, prefix string) ([]memory.ScopeSummary, error) {
	byScope := make(map[string]*memory.ScopeSummary)
	get := func(s string) *memory.ScopeSummary {
		if !scopePrefixMatch(s, prefix) {
			return nil
		}
		entry, ok := byScope[s]
		if !ok {
			entry = &memory.ScopeSummary{Scope: s}
			byScope[s] = entry
		}
		return entry
	}

	nowStr := e.nowRFC3339()
	if rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT scope, count(*) FROM memories
		WHERE status IN ('active', 'candidate')
		  AND (expires_at IS NULL OR expires_at = '' OR expires_at > ?)
		GROUP BY scope`, nowStr); err == nil {
		for rows.Next() {
			var s string
			var c int
			if err := rows.Scan(&s, &c); err == nil {
				if e := get(s); e != nil {
					e.MemoryCount = c
				}
			}
		}
		rows.Close()
	} else {
		return nil, err
	}

	if rows, err := e.handles.RO.QueryContext(ctx, `SELECT scope, count(*) FROM knowledge_targets WHERE status = 'active' GROUP BY scope`); err == nil {
		for rows.Next() {
			var s string
			var c int
			if err := rows.Scan(&s, &c); err == nil {
				if e := get(s); e != nil {
					e.TargetCount = c
				}
			}
		}
		rows.Close()
	} else {
		return nil, err
	}

	if rows, err := e.handles.RO.QueryContext(ctx, `SELECT scope, count(*) FROM source_registry WHERE status = 'active' GROUP BY scope`); err == nil {
		for rows.Next() {
			var s string
			var c int
			if err := rows.Scan(&s, &c); err == nil {
				if e := get(s); e != nil {
					e.SourceCount = c
				}
			}
		}
		rows.Close()
	} else {
		return nil, err
	}

	out := make([]memory.ScopeSummary, 0, len(byScope))
	for _, s := range byScope {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := out[i].MemoryCount + out[i].TargetCount + out[i].SourceCount
		tj := out[j].MemoryCount + out[j].TargetCount + out[j].SourceCount
		if ti != tj {
			return ti > tj
		}
		return out[i].Scope < out[j].Scope
	})
	return out, nil
}

func (e *CoreEngine) listTargets(ctx context.Context, scopePrefix, status string, limit int) ([]memory.TargetSummary, error) {
	query := `
		SELECT ` + targetSelectCols + `
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE 1=1`
	var args []any
	if status != "" {
		query += ` AND t.status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY t.updated_at DESC`

	rows, err := e.handles.RO.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.TargetSummary
	for rows.Next() {
		t, err := scanTargetSummary(rows)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(t.Scope, scopePrefix) {
			continue
		}
		out = append(out, t)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) listSources(ctx context.Context, scopePrefix, status string, includeDormant bool, limit int) ([]memory.SourceEntry, error) {
	query := `
		SELECT source_id, scope, kind, provider, location, description, when_to_use,
		       field_spec_json, access_hint, meta_json, status, created_at, updated_at, COALESCE(last_referenced_at, '')
		FROM source_registry
		WHERE 1=1`
	var args []any
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	} else if includeDormant {
		query += ` AND status IN ('active', 'dormant')`
	} else {
		query += ` AND status = 'active'`
	}
	query += ` ORDER BY COALESCE(last_referenced_at, updated_at) DESC`

	rows, err := e.handles.RO.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.SourceEntry
	for rows.Next() {
		var s memory.SourceEntry
		var fieldJSON, metaJSON string
		if err := rows.Scan(
			&s.SourceID, &s.Scope, &s.Kind, &s.Provider, &s.Location, &s.Description, &s.WhenToUse,
			&fieldJSON, &s.AccessHint, &metaJSON, &s.Status, &s.CreatedAt, &s.UpdatedAt, &s.LastReferencedAt,
		); err != nil {
			return nil, err
		}
		if !scopePrefixMatch(s.Scope, scopePrefix) {
			continue
		}
		s.FieldSpec = unmarshalMap(fieldJSON)
		s.Meta = unmarshalMap(metaJSON)
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) listProposals(ctx context.Context, scopePrefix, status string, limit int) ([]memory.Proposal, int, error) {
	query := `SELECT ` + proposalSelectCols + ` FROM proposals WHERE 1=1`
	var args []any
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := e.handles.RO.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []memory.Proposal
	total := 0
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, 0, err
		}
		if !scopePrefixMatch(p.Scope, scopePrefix) {
			continue
		}
		total++
		if len(out) < limit {
			out = append(out, p)
		}
	}
	return out, total, rows.Err()
}

func scanProposal(scanner interface {
	Scan(dest ...any) error
}) (memory.Proposal, error) {
	var p memory.Proposal
	var payloadJSON, evidenceJSON, discussionJSON, authorsJSON string
	err := scanner.Scan(
		&p.ProposalID, &p.Kind, &p.ChangeKind, &p.RiskClass, &p.Scope, &p.TargetRef, &p.TargetPath,
		&p.BaseSHA, &p.PatchRev, &p.PatchSHA, &p.Signature, &p.Summary, &p.Rationale, &payloadJSON,
		&evidenceJSON, &discussionJSON, &p.SnapshotID, &p.Status, &p.CreatedBy,
		&p.RevisedBy, &authorsJSON, &p.ApprovedPatchRev, &p.ApprovedPatchSHA, &p.ApprovedBy, &p.AppliedBy,
		&p.CreatedAt, &p.ResolvedAt, &p.ResolvedBy, &p.ResolutionNote,
	)
	if err != nil {
		return p, err
	}
	p.Payload = unmarshalMap(payloadJSON)
	p.EvidenceIDs = unmarshalStringSlice(evidenceJSON)
	p.Discussion = unmarshalDiscussion(discussionJSON)
	p.Authors = unmarshalStringSlice(authorsJSON)
	return p, nil
}

func (e *CoreEngine) listAuditEvents(ctx context.Context, entityID string, limit int) ([]memory.AuditEvent, error) {
	query := `
		SELECT event_id, event_type, entity_type, entity_id, actor, COALESCE(before_json, ''), COALESCE(after_json, ''), created_at
		FROM audit_events
		WHERE 1=1`
	var args []any
	if entityID != "" {
		query += ` AND entity_id = ?`
		args = append(args, entityID)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := e.handles.RO.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.AuditEvent
	for rows.Next() {
		var ev memory.AuditEvent
		var beforeJSON, afterJSON string
		if err := rows.Scan(&ev.EventID, &ev.EventType, &ev.EntityType, &ev.EntityID, &ev.Actor, &beforeJSON, &afterJSON, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Before = unmarshalMap(beforeJSON)
		ev.After = unmarshalMap(afterJSON)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func scanMemoryRow(rows *sql.Rows, includePayload bool) (memory.MemoryCard, error) {
	var m memory.MemoryCard
	var tagsJSON, entitiesJSON, payloadJSON string
	var pinnedInt int
	err := rows.Scan(
		&m.ID, &m.Scope, &m.SourceID, &m.MemoryType, &m.Title, &m.Summary,
		&tagsJSON, &entitiesJSON, &payloadJSON, &m.Status, &pinnedInt,
		&m.Confidence, &m.HitCount, &m.OverrideCount,
		&m.ValidFrom, &m.ValidUntil, &m.SupersededBy, &m.SourceRef,
		&m.CreatedAt, &m.UpdatedAt, &m.LastUsedAt, &m.ExpiresAt,
	)
	if err != nil {
		return m, err
	}
	m.Pinned = pinnedInt == 1
	m.Tags = unmarshalStringSlice(tagsJSON)
	m.Entities = unmarshalStringSlice(entitiesJSON)
	if includePayload {
		m.Payload = unmarshalMap(payloadJSON)
	}
	return m, nil
}
