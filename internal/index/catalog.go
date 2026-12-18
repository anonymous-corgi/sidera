package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"gopkg.in/yaml.v3"
)

const targetSelectCols = `
	t.target_id, t.target_key, t.root_id, t.rel_path, r.abs_path,
	t.family_key, t.parent_skill_key, t.role, t.scope, t.title, t.summary,
	t.tags_json, t.aliases_json, t.knowledge_kind, t.volatility, t.canonical_status, t.superseded_by,
	t.authority_weight, t.verified_at, t.content_hash, t.content_changed_at,
	t.inlink_count, t.status, t.last_indexed_at, t.updated_at`

func keyToAbsPath(key, ownRootID, ownRootAbs string, rootAbsByID map[string]string) string {
	if id, rel, ok := strings.Cut(key, ":"); ok && id != "" && rel != "" {
		if id == ownRootID && ownRootAbs != "" {
			return filepath.Join(ownRootAbs, filepath.FromSlash(rel))
		}
		if abs := rootAbsByID[id]; abs != "" {
			return filepath.Join(abs, filepath.FromSlash(rel))
		}
	}
	return key
}

func scanTarget(scanner interface{ Scan(dest ...any) error }, rootAbsByID map[string]string) (Target, error) {
	var t Target
	var rootAbs, tagsJSON, aliasesJSON string
	if err := scanner.Scan(
		&t.TargetID, &t.targetKey, &t.RootID, &t.relPath, &rootAbs,
		&t.FamilyKey, &t.parentSkillKey, &t.Role, &t.Scope, &t.Title, &t.Summary,
		&tagsJSON, &aliasesJSON, &t.KnowledgeKind, &t.Volatility, &t.CanonicalStatus, &t.supersededByKey,
		&t.AuthorityWeight, &t.VerifiedAt, &t.ContentHash, &t.ContentChangedAt,
		&t.InlinkCount, &t.Status, &t.LastIndexedAt, &t.UpdatedAt,
	); err != nil {
		return t, err
	}
	t.Path = filepath.Join(rootAbs, filepath.FromSlash(t.relPath))
	t.ParentSkillPath = keyToAbsPath(t.parentSkillKey, t.RootID, rootAbs, rootAbsByID)
	t.SupersededBy = keyToAbsPath(t.supersededByKey, t.RootID, rootAbs, rootAbsByID)
	t.Tags = unmarshalStringSlice(tagsJSON)
	t.Aliases = unmarshalStringSlice(aliasesJSON)
	return t, nil
}

// Catalog serves views over the local index: l0, index, roots, and targets.
// Bootstraps unindexed roots on first call just like Recall.
func (idx *Index) Catalog(ctx context.Context, req CatalogRequest) (CatalogResponse, error) {
	view := strings.ToLower(strings.TrimSpace(req.View))
	hasChangedSince := strings.TrimSpace(req.ChangedSince) != ""
	if view == "" {
		if hasChangedSince {
			view = "targets"
		} else {
			view = "l0"
		}
	} else if hasChangedSince && view != "targets" {
		return CatalogResponse{View: view}, fmt.Errorf("%w: --changed-since is only supported for view=targets (got view=%q)", ErrInvalidInput, view)
	}

	if err := idx.ensureRootsIndexed(ctx); err != nil {
		return CatalogResponse{View: view}, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	resp := CatalogResponse{View: view}
	switch view {
	case "l0":
		return idx.catalogL0(ctx, req, resp)
	case "index":
		return idx.catalogIndex(ctx, req, resp)
	case "roots":
		roots, err := idx.listRoots(ctx)
		resp.Roots = roots
		return resp, err
	case "targets":
		cutoff, err := parseChangedSince(req.ChangedSince, idx.now())
		if err != nil {
			return resp, err
		}
		targets, total, err := idx.listTargets(ctx, req.Scope, cutoff, limit)
		resp.Targets = targets
		resp.TargetsTotal = total
		resp.TargetsTruncated = total > len(targets)
		resp.Truncated = resp.TargetsTruncated
		return resp, err
	default:
		return resp, fmt.Errorf("%w: unsupported catalog view %q (expected l0, index, roots, or targets)", ErrInvalidInput, view)
	}
}

func parseChangedSince(raw string, now time.Time) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC().Format(time.RFC3339), nil
		}
	}
	if strings.HasSuffix(s, "d") && len(s) > 1 {
		if days, err := strconv.ParseFloat(s[:len(s)-1], 64); err == nil && days >= 0 {
			return now.UTC().Add(-time.Duration(days * float64(24*time.Hour))).Format(time.RFC3339), nil
		}
	}
	dur, err := time.ParseDuration(s)
	if err != nil || dur < 0 {
		return "", fmt.Errorf("%w: invalid changed_since %q (expected duration like 24h/7d or RFC3339)", ErrInvalidInput, raw)
	}
	return now.UTC().Add(-dur).Format(time.RFC3339), nil
}

func extractFrontmatterDescription(rootAbs, rel string) string {
	confined, err := fsutil.ConfinedPath(rootAbs, rel, false)
	if err != nil {
		return ""
	}
	data, _, err := fsutil.ReadRegularFile(confined, maxIndexedFileBytes)
	if err != nil {
		return ""
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return ""
	}
	fmRaw, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return ""
	}
	var fm struct {
		Description string `yaml:"description"`
	}
	if yaml.Unmarshal([]byte(fmRaw), &fm) != nil {
		return ""
	}
	return strings.TrimSpace(fm.Description)
}

func (idx *Index) catalogIndex(ctx context.Context, req CatalogRequest, resp CatalogResponse) (CatalogResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	rows, err := idx.ro.QueryContext(ctx, `
		SELECT t.root_id, t.rel_path, r.abs_path, COALESCE(t.parent_skill_key, ''), t.scope, t.title, t.summary
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active' AND t.canonical_status != 'archived'
		ORDER BY t.root_id ASC, t.rel_path ASC`)
	if err != nil {
		return resp, err
	}
	defer rows.Close()

	cfgAbs := resolveAbsForExclusion(idx.cfg.LoadedFrom)
	var entries []IndexEntry
	total := 0
	for rows.Next() {
		var rid, rel, rootAbs, parentSkillKey, scope, title, summary string
		if err := rows.Scan(&rid, &rel, &rootAbs, &parentSkillKey, &scope, &title, &summary); err != nil {
			return resp, err
		}
		if strings.TrimSpace(parentSkillKey) != "" || !scopePrefixMatch(scope, req.Scope) {
			continue
		}
		if cfgAbs != "" && resolveAbsForExclusion(filepath.Join(rootAbs, filepath.FromSlash(rel))) == cfgAbs {
			continue
		}
		total++
		if len(entries) >= limit {
			continue
		}
		when := extractFrontmatterDescription(rootAbs, rel)
		if when == "" {
			when = strings.TrimSpace(summary)
		}
		entries = append(entries, IndexEntry{
			Path: filepath.Join(rootAbs, filepath.FromSlash(cleanRelPath(rel))), RootID: rid,
			Title: strings.TrimSpace(title), WhenToUse: strings.Join(strings.Fields(when), " "),
		})
	}
	if err := rows.Err(); err != nil {
		return resp, err
	}
	truncated := total > len(entries)
	if req.MaxTokens > 0 {
		est := func(list []IndexEntry) int { b, _ := json.Marshal(list); return (len(b) + 3) / 4 }
		for len(entries) > 0 && est(entries) > req.MaxTokens {
			entries = entries[:len(entries)-1]
			truncated = true
		}
		resp.EstimatedTokens = est(entries)
	}
	resp.IndexEntries, resp.TargetsTotal, resp.TargetsTruncated, resp.Truncated = entries, total, truncated, truncated
	return resp, nil
}

func (idx *Index) catalogL0(ctx context.Context, req CatalogRequest, resp CatalogResponse) (CatalogResponse, error) {
	var err error
	if resp.Roots, err = idx.listRoots(ctx); err != nil {
		return resp, err
	}
	if resp.Scopes, err = idx.aggregateScopes(ctx, req.Scope); err != nil {
		return resp, err
	}
	var total int
	if resp.Targets, total, err = idx.listTargets(ctx, req.Scope, "", 30); err != nil {
		return resp, err
	}
	resp.TargetsTotal = total
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultL0MaxTokens
	}
	est := func(r CatalogResponse) int { b, _ := json.Marshal(r); return (len(b) + 3) / 4 }
	cur := est(resp)
	for cur > maxTokens {
		if len(resp.Targets) > 0 {
			resp.Targets = resp.Targets[:len(resp.Targets)-1]
			resp.Truncated = true
		} else if len(resp.Scopes) > 1 {
			resp.Scopes = resp.Scopes[:len(resp.Scopes)-1]
			resp.Truncated = true
		} else {
			break
		}
		cur = est(resp)
	}
	resp.EstimatedTokens = cur
	return resp, nil
}

func listRootsQ(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]Root, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT r.root_id, r.abs_path, r.config_path, r.config_hash, r.default_role, r.exclude_paths_json, r.role_rules_json, r.status, r.created_at, r.updated_at,
		       COALESCE(cnt.c, 0)
		FROM knowledge_roots r
		LEFT JOIN (SELECT root_id, count(*) AS c FROM knowledge_targets WHERE status = 'active' GROUP BY root_id) cnt
		       ON cnt.root_id = r.root_id
		WHERE r.status = 'active'
		ORDER BY r.root_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Root
	for rows.Next() {
		var r Root
		var exclJSON, rulesJSON string
		if err := rows.Scan(&r.RootID, &r.Path, &r.configPath, &r.configHash, &r.DefaultRole, &exclJSON, &rulesJSON, &r.Status, &r.CreatedAt, &r.UpdatedAt, &r.TargetCount); err != nil {
			return nil, err
		}
		r.Exclude = unmarshalStringSlice(exclJSON)
		r.RoleRules = unmarshalRoleRules(rulesJSON)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (idx *Index) listRoots(ctx context.Context) ([]Root, error) { return listRootsQ(ctx, idx.ro) }

func (idx *Index) activeRootAbsMap(ctx context.Context) map[string]string {
	m := make(map[string]string)
	if idx.ro == nil {
		return m
	}
	if roots, err := idx.listRoots(ctx); err == nil {
		for _, r := range roots {
			m[r.RootID] = r.Path
		}
	}
	return m
}

func (idx *Index) aggregateScopes(ctx context.Context, prefix string) ([]ScopeSummary, error) {
	rows, err := idx.ro.QueryContext(ctx, `
		SELECT t.scope, count(*) FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active'
		GROUP BY t.scope`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScopeSummary
	for rows.Next() {
		var s string
		var c int
		if err := rows.Scan(&s, &c); err != nil {
			return nil, err
		}
		if scopePrefixMatch(s, prefix) {
			out = append(out, ScopeSummary{Scope: s, TargetCount: c})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetCount != out[j].TargetCount {
			return out[i].TargetCount > out[j].TargetCount
		}
		return out[i].Scope < out[j].Scope
	})
	return out, nil
}

func (idx *Index) listTargets(ctx context.Context, scopePrefix, changedSinceCutoff string, limit int) ([]Target, int, error) {
	query := `SELECT ` + targetSelectCols + ` FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id = t.root_id WHERE t.status = 'active' AND r.status = 'active'`
	var args []any
	if changedSinceCutoff != "" {
		query += ` AND t.content_changed_at >= ? ORDER BY t.content_changed_at DESC, t.target_key ASC`
		args = append(args, changedSinceCutoff)
	} else {
		query += ` ORDER BY t.updated_at DESC, t.target_key ASC`
	}
	rows, err := idx.ro.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	rootAbsByID := idx.activeRootAbsMap(ctx)
	var out []Target
	total := 0
	for rows.Next() {
		t, err := scanTarget(rows, rootAbsByID)
		if err != nil {
			return nil, 0, err
		}
		if !scopePrefixMatch(t.Scope, scopePrefix) {
			continue
		}
		total++
		if len(out) < limit {
			out = append(out, t)
		}
	}
	return out, total, rows.Err()
}
