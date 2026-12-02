package engine

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

const maxIndexedFileBytes = 256 * 1024

var (
	slugRegex       = regexp.MustCompile(`[^a-z0-9_-]+`)
	skipDirNames    = map[string]bool{".git": true, ".hg": true, ".svn": true, ".venv": true, "node_modules": true, "vendor": true, "dist": true, "build": true, "__pycache__": true, "target": true, ".idea": true, ".vscode": true}
	skipFileNames   = map[string]bool{"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "Cargo.lock": true, "poetry.lock": true}
	indexableExts   = map[string]bool{".md": true, ".mdx": true, ".txt": true, ".rst": true, ".yaml": true, ".yml": true, ".toml": true, ".json": true}
	validAccessMode = map[string]bool{"scan_only": true, "write_target": true, "read_write": true}
	validRoles      = map[string]bool{"skill": true, "rule": true, "knowledge": true, "memory": true, "domain": true, "reference": true, "custom": true}
	validPolicies   = map[string]bool{"human_review": true, "pr_only": true, "auto": true, "read_only": true, "quorum": true}
	validSourceKind = map[string]bool{"sqlite": true, "n8n_table": true, "csv": true, "json": true, "markdown_table": true, "http_api": true, "custom": true}
)

// Discover implements memory.Engine.Discover: root registration (scan_roots vs
// write_roots), blank-slate presaturate, incremental target indexing, drift
// detection (with untracked files & manifest.json), Markdown proposal sync,
// and Path-B external/self-managed table registration.
func (e *CoreEngine) Discover(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	switch mode {
	case "register_root":
		if req.Root == nil {
			return memory.DiscoverResponse{}, fmt.Errorf("root spec is required for mode=register_root")
		}
		root, err := e.registerRoot(ctx, *req.Root, "runtime", req.Actor)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		return memory.DiscoverResponse{Status: "ok", Root: &root}, nil
	case "presaturate":
		return e.discoverPresaturate(ctx, req)
	case "upsert_target":
		return e.discoverUpsertTarget(ctx, req)
	case "check_drift":
		return e.discoverCheckDrift(ctx, req)
	case "mark_missing":
		return e.discoverMarkMissing(ctx, req)
	case "sync_proposals":
		rep, err := e.syncProposalsFromMarkdown(ctx, req.ProposalStoreDir)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		var meta map[string]any
		if len(rep.Warnings) > 0 {
			meta = map[string]any{"warnings": rep.Warnings}
		}
		return memory.DiscoverResponse{
			Status:          "ok",
			SyncedProposals: rep.SyncedProposals,
			SyncedEvidence:  rep.SyncedEvidence,
			Meta:            meta,
		}, nil
	case "register_source":
		return e.discoverRegisterSource(ctx, req)
	case "update_source":
		return e.discoverUpdateSource(ctx, req)
	case "mark_source_dormant":
		return e.discoverSetSourceStatus(ctx, req.SourceID, "dormant", req.Actor)
	case "retire_source":
		return e.discoverSetSourceStatus(ctx, req.SourceID, "retired", req.Actor)
	default:
		return memory.DiscoverResponse{}, fmt.Errorf("unsupported discover mode %q", req.Mode)
	}
}

func (e *CoreEngine) registerRoot(ctx context.Context, spec memory.RootSpec, origin, actor string) (memory.RootEntry, error) {
	if strings.TrimSpace(spec.Path) == "" {
		return memory.RootEntry{}, fmt.Errorf("root path is required")
	}
	absPath, err := resolveRootPath(spec.Path)
	if err != nil {
		return memory.RootEntry{}, err
	}

	accessMode := spec.AccessMode
	if accessMode == "" {
		accessMode = "scan_only"
	}
	if !validAccessMode[accessMode] {
		return memory.RootEntry{}, fmt.Errorf("invalid access_mode %q", accessMode)
	}

	role := spec.DefaultRole
	if role == "" {
		role = "reference"
	}
	if !validRoles[role] {
		return memory.RootEntry{}, fmt.Errorf("invalid default_role %q", role)
	}

	policy := spec.PromotionPolicy
	if policy == "" {
		if accessMode == "scan_only" {
			policy = "read_only"
		} else {
			policy = "human_review"
		}
	}
	if !validPolicies[policy] {
		return memory.RootEntry{}, fmt.Errorf("invalid promotion_policy %q", policy)
	}

	policyFile := strings.TrimSpace(spec.PolicyFile)
	excludeJSON := marshalJSONString(cleanExcludeList(spec.ExcludePaths), "[]")

	// Look up existing roots by abs_path AND by requested root_id so we can:
	// (a) skip no-op writes/audit rows on read-only CLI startup, and
	// (b) cleanly handle changing a root's path when keeping the same root_id.
	var byPath memory.RootEntry
	var byPathExcludeJSON string
	hasByPath := e.handles.RO.QueryRowContext(ctx, `
		SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at
		FROM knowledge_roots WHERE abs_path = ?`, absPath).Scan(
		&byPath.RootID, &byPath.AbsPath, &byPath.AccessMode, &byPath.DefaultRole,
		&byPath.PromotionPolicy, &byPath.PolicyFile, &byPathExcludeJSON, &byPath.Origin, &byPath.Status, &byPath.CreatedAt, &byPath.UpdatedAt,
	) == nil
	byPath.ExcludePaths = unmarshalStringSlice(byPathExcludeJSON)

	reqID := strings.TrimSpace(spec.RootID)
	var byID memory.RootEntry
	var byIDExcludeJSON string
	hasByID := false
	if reqID != "" {
		hasByID = e.handles.RO.QueryRowContext(ctx, `
			SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at
			FROM knowledge_roots WHERE root_id = ?`, reqID).Scan(
			&byID.RootID, &byID.AbsPath, &byID.AccessMode, &byID.DefaultRole,
			&byID.PromotionPolicy, &byID.PolicyFile, &byIDExcludeJSON, &byID.Origin, &byID.Status, &byID.CreatedAt, &byID.UpdatedAt,
		) == nil
		byID.ExcludePaths = unmarshalStringSlice(byIDExcludeJSON)
	}

	if hasByPath && reqID != "" && byPath.RootID != reqID {
		if hasByID {
			return memory.RootEntry{}, fmt.Errorf("root conflict: path %q is already registered under root_id %q while %q points to %q",
				absPath, byPath.RootID, byID.RootID, byID.AbsPath)
		}
		return memory.RootEntry{}, fmt.Errorf("root_id conflict: path %q is already registered under root_id %q (cannot silently rename to %q)",
			absPath, byPath.RootID, reqID)
	}

	// Skip no-op DB writes and redundant root.register audit rows when nothing changed.
	if hasByPath && (reqID == "" || byPath.RootID == reqID) {
		effPolicyFile := policyFile
		if effPolicyFile == "" {
			effPolicyFile = byPath.PolicyFile
		}
		effExcludeJSON := excludeJSON
		if len(spec.ExcludePaths) == 0 && origin != "config" {
			effExcludeJSON = byPathExcludeJSON
		}
		if byPath.AccessMode == accessMode &&
			byPath.DefaultRole == role &&
			byPath.PromotionPolicy == policy &&
			byPath.PolicyFile == effPolicyFile &&
			byPathExcludeJSON == effExcludeJSON &&
			byPath.Status == "active" {
			return byPath, nil
		}
	}

	nowStr := e.nowRFC3339()

	// If root_id already exists with a different abs_path (e.g. user relocated
	// the folder in memory.yaml), update that row's abs_path in place.
	if hasByID && !hasByPath {
		effPolicyFile := policyFile
		if effPolicyFile == "" {
			effPolicyFile = byID.PolicyFile
		}
		effExcludeJSON := excludeJSON
		if len(spec.ExcludePaths) == 0 && origin != "config" {
			effExcludeJSON = byIDExcludeJSON
		}
		_, err = e.handles.RW.ExecContext(ctx, `
			UPDATE knowledge_roots
			SET abs_path = ?, access_mode = ?, default_role = ?, promotion_policy = ?,
			    policy_file = ?, exclude_paths_json = ?, status = 'active', updated_at = ?
			WHERE root_id = ?`,
			absPath, accessMode, role, policy, effPolicyFile, effExcludeJSON, nowStr, byID.RootID,
		)
		if err != nil {
			return memory.RootEntry{}, fmt.Errorf("relocate knowledge_root %q: %w", byID.RootID, err)
		}
		_ = e.logAudit(ctx, e.handles.RW, "root.register", "root", byID.RootID, actor,
			map[string]any{"abs_path": byID.AbsPath},
			map[string]any{
				"abs_path":         absPath,
				"access_mode":      accessMode,
				"promotion_policy": policy,
				"policy_file":      effPolicyFile,
				"origin":           origin,
			},
		)
		return e.getRootByID(ctx, byID.RootID)
	}

	rootID := reqID
	if hasByPath {
		rootID = byPath.RootID
	} else if rootID == "" {
		rootID = deriveRootID(absPath)
	}

	effExcludeForInsert := excludeJSON
	if hasByPath && len(spec.ExcludePaths) == 0 && origin != "config" {
		effExcludeForInsert = byPathExcludeJSON
	}

	_, err = e.handles.RW.ExecContext(ctx, `
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)
		ON CONFLICT(abs_path) DO UPDATE SET
			access_mode = excluded.access_mode,
			default_role = excluded.default_role,
			promotion_policy = excluded.promotion_policy,
			policy_file = CASE WHEN excluded.policy_file != '' THEN excluded.policy_file ELSE knowledge_roots.policy_file END,
			exclude_paths_json = excluded.exclude_paths_json,
			status = 'active',
			updated_at = excluded.updated_at`,
		rootID, absPath, accessMode, role, policy, policyFile, effExcludeForInsert, origin, nowStr, nowStr,
	)
	if err != nil {
		return memory.RootEntry{}, fmt.Errorf("upsert knowledge_root: %w", err)
	}

	_ = e.logAudit(ctx, e.handles.RW, "root.register", "root", rootID, actor, nil, map[string]any{
		"abs_path":         absPath,
		"access_mode":      accessMode,
		"promotion_policy": policy,
		"policy_file":      policyFile,
		"origin":           origin,
	})

	return e.getRootByID(ctx, rootID)
}

func (e *CoreEngine) getRootByID(ctx context.Context, rootID string) (memory.RootEntry, error) {
	var r memory.RootEntry
	var excludeJSON string
	err := e.handles.RO.QueryRowContext(ctx, `
		SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at
		FROM knowledge_roots WHERE root_id = ?`, rootID).Scan(
		&r.RootID, &r.AbsPath, &r.AccessMode, &r.DefaultRole, &r.PromotionPolicy, &r.PolicyFile, &excludeJSON, &r.Origin, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return r, fmt.Errorf("load root %q: %w", rootID, err)
	}
	r.ExcludePaths = unmarshalStringSlice(excludeJSON)
	return r, nil
}

func (e *CoreEngine) discoverPresaturate(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	var roots []memory.RootEntry
	if len(req.RootPaths) > 0 {
		mode := req.AccessMode
		if mode == "" {
			mode = "scan_only"
		}
		for _, p := range req.RootPaths {
			r, err := e.registerRoot(ctx, memory.RootSpec{
				Path:        p,
				AccessMode:  mode,
				DefaultRole: req.Role,
			}, "presaturate", req.Actor)
			if err != nil {
				return memory.DiscoverResponse{}, err
			}
			roots = append(roots, r)
		}
	} else {
		scanRoots, writeRoots, err := e.listRoots(ctx, false)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		roots = append(roots, scanRoots...)
		roots = append(roots, writeRoots...)
	}

	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}

	var resp memory.DiscoverResponse
	resp.Status = "ok"

	for _, root := range roots {
		info, err := os.Stat(root.AbsPath)
		if err != nil || !info.IsDir() {
			continue
		}
		exclPatterns, skipAbs := e.effectiveExclusionsForRoot(root, req.IgnoreGlobs, "")

		err = filepath.WalkDir(root.AbsPath, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if path == root.AbsPath {
				return nil
			}
			rel, err := filepath.Rel(root.AbsPath, path)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			depth := strings.Count(relSlash, "/") + 1

			if d.IsDir() {
				if skipDirNames[d.Name()] || strings.HasPrefix(d.Name(), ".") || depth > maxDepth ||
					isPathExcluded(path, relSlash, true, exclPatterns, skipAbs) {
					return filepath.SkipDir
				}
				return nil
			}
			if depth > maxDepth {
				return nil
			}
			if skipFileNames[d.Name()] || strings.HasPrefix(d.Name(), ".") ||
				isPathExcluded(path, relSlash, false, exclPatterns, skipAbs) {
				return nil
			}

			ext := strings.ToLower(filepath.Ext(d.Name()))
			if !indexableExts[ext] {
				return nil
			}
			fi, err := d.Info()
			if err != nil || fi.Size() > maxIndexedFileBytes || !fi.Mode().IsRegular() {
				return nil
			}

			confined, err := confinedPath(root.AbsPath, rel, false)
			if err != nil {
				return nil
			}

			meta, hashHex, err := extractFileMetadata(confined, rel, root.DefaultRole)
			if err != nil {
				return nil
			}

			scope := meta.Scope
			if scope == "" {
				scope = deriveScope(root.RootID, rel)
			}
			role := meta.Role
			if !validRoles[role] {
				role = root.DefaultRole
			}

			target, err := e.upsertTargetRow(ctx, root, filepath.ToSlash(rel), role, scope, meta.Title, meta.Summary, meta.Tags, hashHex, root.PromotionPolicy)
			if err != nil {
				return err
			}
			resp.IndexedCount++
			resp.Targets = append(resp.Targets, target)
			if meta.Unresolved {
				resp.Unresolved = append(resp.Unresolved, memory.FilePreview{
					RootID:  root.RootID,
					RelPath: filepath.ToSlash(rel),
					Title:   meta.Title,
					Snippet: meta.Snippet,
				})
			}
			return nil
		})
		if err != nil {
			return resp, fmt.Errorf("presaturate %q: %w", root.AbsPath, err)
		}
	}
	return resp, nil
}

func (e *CoreEngine) discoverUpsertTarget(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if req.RootID == "" || req.RelPath == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("root_id and rel_path are required for upsert_target")
	}
	root, err := e.getRootByID(ctx, req.RootID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}

	confined, err := confinedPath(root.AbsPath, req.RelPath, false)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}

	meta, hashHex, err := extractFileMetadata(confined, req.RelPath, root.DefaultRole)
	if err != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("read target %q: %w", req.RelPath, err)
	}

	role := req.Role
	if role == "" {
		role = meta.Role
	}
	if !validRoles[role] {
		return memory.DiscoverResponse{}, fmt.Errorf("invalid role %q", role)
	}
	scope := req.Scope
	if scope == "" {
		scope = meta.Scope
	}
	if scope == "" {
		scope = deriveScope(root.RootID, req.RelPath)
	}
	title := req.Title
	if title == "" {
		title = meta.Title
	}
	summary := req.Summary
	if summary == "" {
		summary = meta.Summary
	}
	tags := req.Tags
	if len(tags) == 0 {
		tags = meta.Tags
	}
	policy := req.PromotionPolicy
	if policy == "" {
		policy = root.PromotionPolicy
	}
	if !validPolicies[policy] {
		return memory.DiscoverResponse{}, fmt.Errorf("invalid promotion_policy %q", policy)
	}

	target, err := e.upsertTargetRow(ctx, root, filepath.ToSlash(filepath.Clean(req.RelPath)), role, scope, title, summary, tags, hashHex, policy)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	_ = e.logAudit(ctx, e.handles.RW, "target.upsert", "target", target.TargetID, req.Actor, nil, map[string]any{
		"root_id":  target.RootID,
		"rel_path": target.RelPath,
		"role":     target.Role,
		"scope":    target.Scope,
	})
	return memory.DiscoverResponse{
		Status:       "ok",
		IndexedCount: 1,
		Targets:      []memory.TargetSummary{target},
	}, nil
}

func (e *CoreEngine) upsertTargetRow(
	ctx context.Context,
	root memory.RootEntry,
	relPath, role, scope, title, summary string,
	tags []string,
	contentHash, policy string,
) (memory.TargetSummary, error) {
	nowStr := e.nowRFC3339()
	var existingID string
	_ = e.handles.RO.QueryRowContext(ctx, `SELECT target_id FROM knowledge_targets WHERE root_id = ? AND rel_path = ?`, root.RootID, relPath).Scan(&existingID)
	targetID := existingID
	if targetID == "" {
		targetID = e.newID("tgt")
	}

	_, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO knowledge_targets (
			target_id, root_id, rel_path, role, scope, title, summary,
			tags_json, content_hash, promotion_policy, status, last_indexed_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)
		ON CONFLICT(root_id, rel_path) DO UPDATE SET
			role = excluded.role,
			scope = excluded.scope,
			title = excluded.title,
			summary = excluded.summary,
			tags_json = excluded.tags_json,
			content_hash = excluded.content_hash,
			promotion_policy = excluded.promotion_policy,
			status = 'active',
			last_indexed_at = excluded.last_indexed_at,
			updated_at = excluded.updated_at`,
		targetID, root.RootID, relPath, role, scope, title, summary,
		marshalJSONString(tags, "[]"), contentHash, policy, nowStr, nowStr,
	)
	if err != nil {
		return memory.TargetSummary{}, fmt.Errorf("upsert knowledge_target: %w", err)
	}

	return memory.TargetSummary{
		TargetID:        targetID,
		RootID:          root.RootID,
		RelPath:         relPath,
		AbsPath:         filepath.Join(root.AbsPath, relPath),
		Role:            role,
		Scope:           scope,
		Title:           title,
		Summary:         summary,
		Tags:            tags,
		ContentHash:     contentHash,
		PromotionPolicy: policy,
		Status:          "active",
		LastIndexedAt:   nowStr,
		UpdatedAt:       nowStr,
	}, nil
}

type manifestEntry struct {
	RootID  string `json:"root_id"`
	RelPath string `json:"rel_path"`
	SHA256  string `json:"sha256"`
	Role    string `json:"role,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Status  string `json:"status"` // tracked | modified | missing | untracked | unreadable | escapes_root
}

type manifestDoc struct {
	GeneratedAt string          `json:"generated_at"`
	RootID      string          `json:"root_id,omitempty"`
	Scope       string          `json:"scope,omitempty"`
	Partial     bool            `json:"partial,omitempty"`
	Entries     []manifestEntry `json:"entries"`
}

func (e *CoreEngine) discoverCheckDrift(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}
	isUnfiltered := strings.TrimSpace(req.RootID) == "" && strings.TrimSpace(req.Scope) == "" && req.IncludeUntracked
	manifestOut := strings.TrimSpace(req.ManifestPath)
	// #46: Only write to the configured proposal_store.manifest_path on unfiltered
	// runs that include untracked files so scoped checks never overwrite the full manifest.
	if manifestOut == "" && isUnfiltered {
		manifestOut = strings.TrimSpace(e.cfg.ProposalStore.ManifestPath)
	}
	drift, entries, err := e.computeDriftDetailed(ctx, req.RootID, req.Scope, true, req.IncludeUntracked, maxDepth, req.IgnoreGlobs, manifestOut)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}

	var writtenManifest string
	if manifestOut != "" {
		exp, err := config.ExpandPath(manifestOut)
		if err != nil {
			return memory.DiscoverResponse{}, fmt.Errorf("expand manifest_path: %w", err)
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].RootID != entries[j].RootID {
				return entries[i].RootID < entries[j].RootID
			}
			return entries[i].RelPath < entries[j].RelPath
		})
		doc := manifestDoc{
			GeneratedAt: e.nowRFC3339(),
			RootID:      strings.TrimSpace(req.RootID),
			Scope:       strings.TrimSpace(req.Scope),
			Partial:     !isUnfiltered,
			Entries:     entries,
		}
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		if err := atomicWriteFile(exp, append(data, '\n'), 0o644); err != nil {
			return memory.DiscoverResponse{}, fmt.Errorf("write manifest.json: %w", err)
		}
		writtenManifest = exp
	}

	return memory.DiscoverResponse{
		Status:       "ok",
		DriftedCount: len(drift),
		Drift:        drift,
		ManifestPath: writtenManifest,
	}, nil
}

// computeDrift compares stored target hashes against disk. When markMissing is
// false, it is strictly read-only (used by Reflect).
func (e *CoreEngine) computeDrift(ctx context.Context, rootID, scopePrefix string, markMissing bool) ([]memory.DriftItem, error) {
	drift, _, err := e.computeDriftDetailed(ctx, rootID, scopePrefix, markMissing, true, 5, nil, "")
	return drift, err
}

func cleanExcludeList(raw []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, s := range raw {
		c := cleanGlobPattern(s)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func resolveAbsForExclusion(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	exp, err := config.ExpandPath(raw)
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(exp)
	if err != nil {
		return ""
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval)
	}
	// If the leaf doesn't exist yet (e.g. manifest.json), resolve its parent symlink if possible.
	if evalParent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Clean(filepath.Join(evalParent, filepath.Base(abs)))
	}
	return filepath.Clean(abs)
}

// effectiveExclusionsForRoot returns (glob/prefix patterns, internal abs paths)
// to exclude during presaturate and check_drift. Sidera automatically skips its
// own proposal_store directory, manifest_path, and .sidera-tmp-* files when
// they reside inside a root, in addition to any user-configured exclude_paths.
func (e *CoreEngine) effectiveExclusionsForRoot(root memory.RootEntry, extraGlobs []string, extraManifest string) (patterns []string, skipAbs []string) {
	patterns = append(patterns, cleanExcludeList(root.ExcludePaths)...)
	patterns = append(patterns, cleanExcludeList(extraGlobs)...)

	if base, _, _, _, enabled, err := e.resolveProposalStoreDirs(""); err == nil && enabled && base != "" {
		if p := resolveAbsForExclusion(base); p != "" {
			skipAbs = append(skipAbs, p)
		}
	}
	if mp := strings.TrimSpace(e.cfg.ProposalStore.ManifestPath); mp != "" {
		if p := resolveAbsForExclusion(mp); p != "" {
			skipAbs = append(skipAbs, p)
		}
	}
	if mp := strings.TrimSpace(extraManifest); mp != "" {
		if p := resolveAbsForExclusion(mp); p != "" {
			skipAbs = append(skipAbs, p)
		}
	}
	return patterns, skipAbs
}

func isPathExcluded(fullPath, relSlash string, isDir bool, patterns []string, skipAbs []string) bool {
	baseName := filepath.Base(relSlash)
	if strings.HasPrefix(baseName, ".sidera-tmp-") {
		return true
	}
	if fullPath != "" && len(skipAbs) > 0 {
		cleanFull := filepath.Clean(fullPath)
		for _, s := range skipAbs {
			if cleanFull == s || isUnderDir(s, cleanFull) {
				return true
			}
		}
	}
	cleanRel := cleanRelPath(relSlash)
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if cleanRel == pat || strings.HasPrefix(cleanRel, pat+"/") {
			return true
		}
		if matchGlob(pat, cleanRel) || matchGlob(pat, baseName) {
			return true
		}
		if isDir && strings.HasSuffix(pat, "/**") {
			dirPat := strings.TrimSuffix(pat, "/**")
			if dirPat != "" && (cleanRel == dirPat || matchGlob(dirPat, cleanRel)) {
				return true
			}
		}
	}
	return false
}

func (e *CoreEngine) computeDriftDetailed(
	ctx context.Context,
	rootID, scopePrefix string,
	markMissing, includeUntracked bool,
	maxDepth int,
	ignoreGlobs []string,
	manifestOut string,
) ([]memory.DriftItem, []manifestEntry, error) {
	query := `
		SELECT t.target_id, t.root_id, t.rel_path, r.abs_path, r.exclude_paths_json, t.role, t.scope, t.content_hash, t.status
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status IN ('active', 'missing')`
	var args []any
	if rootID != "" {
		query += ` AND t.root_id = ?`
		args = append(args, rootID)
	}

	rows, err := e.handles.RO.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		targetID, rootID, relPath, rootAbs, exclJSON, role, scope, hash, status string
	}
	var targets []row
	trackedSet := make(map[string]bool)
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.targetID, &r.rootID, &r.relPath, &r.rootAbs, &r.exclJSON, &r.role, &r.scope, &r.hash, &r.status); err != nil {
			rows.Close()
			return nil, nil, err
		}
		trackedSet[r.rootID+"::"+filepath.ToSlash(r.relPath)] = true
		if scopePrefixMatch(r.scope, scopePrefix) {
			targets = append(targets, r)
		}
	}
	rows.Close()

	var drift []memory.DriftItem
	var manifest []manifestEntry
	nowStr := e.nowRFC3339()

	exclCache := make(map[string]struct {
		patterns []string
		skipAbs  []string
	})
	getExcl := func(rid, rAbs, exclJSON string) ([]string, []string) {
		if c, ok := exclCache[rid]; ok {
			return c.patterns, c.skipAbs
		}
		p, s := e.effectiveExclusionsForRoot(memory.RootEntry{
			RootID:       rid,
			AbsPath:      rAbs,
			ExcludePaths: unmarshalStringSlice(exclJSON),
		}, ignoreGlobs, manifestOut)
		exclCache[rid] = struct {
			patterns []string
			skipAbs  []string
		}{patterns: p, skipAbs: s}
		return p, s
	}

	for _, t := range targets {
		pats, skipAbs := getExcl(t.rootID, t.rootAbs, t.exclJSON)
		fullGuess := filepath.Join(t.rootAbs, filepath.FromSlash(t.relPath))
		if isPathExcluded(fullGuess, t.relPath, false, pats, skipAbs) {
			continue
		}
		confined, err := confinedPath(t.rootAbs, t.relPath, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				drift = append(drift, memory.DriftItem{
					TargetID: t.targetID,
					RootID:   t.rootID,
					RelPath:  t.relPath,
					Kind:     "missing",
					OldHash:  t.hash,
				})
				manifest = append(manifest, manifestEntry{
					RootID: t.rootID, RelPath: t.relPath, SHA256: t.hash, Role: t.role, Scope: t.scope, Status: "missing",
				})
				if markMissing && t.status != "missing" {
					_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_id = ?`, nowStr, t.targetID)
				}
			} else {
				// #45: Report confinement / symlink-escape failures explicitly instead of silently omitting.
				drift = append(drift, memory.DriftItem{
					TargetID: t.targetID,
					RootID:   t.rootID,
					RelPath:  t.relPath,
					Kind:     "escapes_root",
					OldHash:  t.hash,
					Error:    err.Error(),
				})
				manifest = append(manifest, manifestEntry{
					RootID: t.rootID, RelPath: t.relPath, SHA256: t.hash, Role: t.role, Scope: t.scope, Status: "escapes_root",
				})
			}
			continue
		}
		data, err := os.ReadFile(confined)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				drift = append(drift, memory.DriftItem{
					TargetID: t.targetID,
					RootID:   t.rootID,
					RelPath:  t.relPath,
					Kind:     "missing",
					OldHash:  t.hash,
				})
				manifest = append(manifest, manifestEntry{
					RootID: t.rootID, RelPath: t.relPath, SHA256: t.hash, Role: t.role, Scope: t.scope, Status: "missing",
				})
				if markMissing && t.status != "missing" {
					_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_id = ?`, nowStr, t.targetID)
				}
			} else {
				// #45: Report EACCES/EISDIR/EIO read failures explicitly instead of silently dropping.
				drift = append(drift, memory.DriftItem{
					TargetID: t.targetID,
					RootID:   t.rootID,
					RelPath:  t.relPath,
					Kind:     "unreadable",
					OldHash:  t.hash,
					Error:    err.Error(),
				})
				manifest = append(manifest, manifestEntry{
					RootID: t.rootID, RelPath: t.relPath, SHA256: t.hash, Role: t.role, Scope: t.scope, Status: "unreadable",
				})
			}
			continue
		}
		if markMissing && t.status == "missing" {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'active', updated_at = ? WHERE target_id = ?`, nowStr, t.targetID)
		}
		newHash := sha256Hex(data)
		if newHash != t.hash {
			// #34: Check if the new file hash matches the latest applied proposal
			// snapshot for this target (e.g. applied by another host sharing proposal_store).
			var appliedPropID, appliedPostSHA string
			snapErr := e.handles.RO.QueryRowContext(ctx, `
				SELECT fs.proposal_id, fs.post_sha
				FROM file_snapshots fs
				JOIN proposals p ON p.proposal_id = fs.proposal_id
				WHERE fs.root_id = ? AND fs.rel_path = ? AND p.status = 'applied'
				  AND (p.snapshot_id = '' OR fs.snapshot_id = p.snapshot_id)
				ORDER BY fs.created_at DESC LIMIT 1`,
				t.rootID, cleanRelPath(t.relPath),
			).Scan(&appliedPropID, &appliedPostSHA)
			if snapErr == nil && appliedPostSHA != "" && appliedPostSHA == newHash {
				if markMissing {
					_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET content_hash = ?, updated_at = ? WHERE target_id = ?`, newHash, nowStr, t.targetID)
				}
				drift = append(drift, memory.DriftItem{
					TargetID:   t.targetID,
					RootID:     t.rootID,
					RelPath:    t.relPath,
					Kind:       "applied_elsewhere",
					OldHash:    t.hash,
					NewHash:    newHash,
					ProposalID: appliedPropID,
				})
				manifest = append(manifest, manifestEntry{
					RootID: t.rootID, RelPath: t.relPath, SHA256: newHash, Role: t.role, Scope: t.scope, Status: "tracked",
				})
				continue
			}
			drift = append(drift, memory.DriftItem{
				TargetID: t.targetID,
				RootID:   t.rootID,
				RelPath:  t.relPath,
				Kind:     "modified",
				OldHash:  t.hash,
				NewHash:  newHash,
			})
			manifest = append(manifest, manifestEntry{
				RootID: t.rootID, RelPath: t.relPath, SHA256: newHash, Role: t.role, Scope: t.scope, Status: "modified",
			})
		} else {
			manifest = append(manifest, manifestEntry{
				RootID: t.rootID, RelPath: t.relPath, SHA256: newHash, Role: t.role, Scope: t.scope, Status: "tracked",
			})
		}
	}

	// Scan active roots for untracked indexable files when requested.
	if includeUntracked {
		var roots []memory.RootEntry
		if rootID != "" {
			if r, err := e.getRootByID(ctx, rootID); err == nil {
				roots = append(roots, r)
			}
		} else {
			sr, wr, err := e.listRoots(ctx, false)
			if err == nil {
				roots = append(roots, sr...)
				roots = append(roots, wr...)
			}
		}

		for _, root := range roots {
			info, err := os.Stat(root.AbsPath)
			if err != nil || !info.IsDir() {
				continue
			}
			exclPatterns, skipAbs := e.effectiveExclusionsForRoot(root, ignoreGlobs, manifestOut)
			_ = filepath.WalkDir(root.AbsPath, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || path == root.AbsPath {
					return nil
				}
				rel, err := filepath.Rel(root.AbsPath, path)
				if err != nil {
					return nil
				}
				relSlash := filepath.ToSlash(rel)
				depth := strings.Count(relSlash, "/") + 1
				if d.IsDir() {
					if skipDirNames[d.Name()] || strings.HasPrefix(d.Name(), ".") || depth > maxDepth ||
						isPathExcluded(path, relSlash, true, exclPatterns, skipAbs) {
						return filepath.SkipDir
					}
					return nil
				}
				if depth > maxDepth || skipFileNames[d.Name()] || strings.HasPrefix(d.Name(), ".") ||
					isPathExcluded(path, relSlash, false, exclPatterns, skipAbs) {
					return nil
				}
				ext := strings.ToLower(filepath.Ext(d.Name()))
				if !indexableExts[ext] {
					return nil
				}
				fi, err := d.Info()
				if err != nil || fi.Size() > maxIndexedFileBytes || !fi.Mode().IsRegular() {
					return nil
				}
				if trackedSet[root.RootID+"::"+relSlash] {
					return nil
				}
				uScope := deriveScope(root.RootID, relSlash)
				if !scopePrefixMatch(uScope, scopePrefix) {
					return nil
				}
				confined, err := confinedPath(root.AbsPath, rel, false)
				if err != nil {
					return nil
				}
				data, err := os.ReadFile(confined)
				if err != nil {
					return nil
				}
				h := sha256Hex(data)
				drift = append(drift, memory.DriftItem{
					RootID:  root.RootID,
					RelPath: relSlash,
					Kind:    "untracked",
					NewHash: h,
				})
				manifest = append(manifest, manifestEntry{
					RootID:  root.RootID,
					RelPath: relSlash,
					SHA256:  h,
					Role:    inferGenericRole(relSlash, root.DefaultRole),
					Scope:   uScope,
					Status:  "untracked",
				})
				return nil
			})
		}
	}

	return drift, manifest, nil
}

func (e *CoreEngine) discoverMarkMissing(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if req.RootID == "" || req.RelPath == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("root_id and rel_path are required for mark_missing")
	}
	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE knowledge_targets SET status = 'missing', updated_at = ?
		WHERE root_id = ? AND rel_path = ?`,
		e.nowRFC3339(), req.RootID, filepath.ToSlash(filepath.Clean(req.RelPath)),
	)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	n, _ := res.RowsAffected()
	return memory.DiscoverResponse{Status: "ok", DriftedCount: int(n)}, nil
}

// Path B: Register external / self-managed task tables with reuse-first check.
func (e *CoreEngine) discoverRegisterSource(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if req.Source == nil {
		return memory.DiscoverResponse{}, fmt.Errorf("source spec is required for register_source")
	}
	s := *req.Source
	if err := validateSourceSpec(&s); err != nil {
		return memory.DiscoverResponse{}, err
	}

	if !req.Force {
		existing, err := e.findDuplicateSources(ctx, s.SourceID, s.Scope, s.Location)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		if len(existing) > 0 {
			return memory.DiscoverResponse{
				Status:          "duplicate_detected",
				ExistingSources: existing,
				Meta: map[string]any{
					"hint": "An active source with matching source_id or (scope, location) already exists. Reuse it, call update_source, or pass force=true.",
				},
			}, nil
		}
	}

	nowStr := e.nowRFC3339()
	_, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO source_registry (
			source_id, scope, kind, provider, location, description, when_to_use,
			field_spec_json, access_hint, meta_json, status, created_at, updated_at, last_referenced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			scope = excluded.scope,
			kind = excluded.kind,
			provider = excluded.provider,
			location = excluded.location,
			description = excluded.description,
			when_to_use = excluded.when_to_use,
			field_spec_json = excluded.field_spec_json,
			access_hint = excluded.access_hint,
			meta_json = excluded.meta_json,
			status = 'active',
			updated_at = excluded.updated_at`,
		s.SourceID, s.Scope, s.Kind, s.Provider, s.Location, s.Description, s.WhenToUse,
		marshalJSONString(s.FieldSpec, "{}"), s.AccessHint, marshalJSONString(s.Meta, "{}"),
		nowStr, nowStr, nowStr,
	)
	if err != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("register source: %w", err)
	}

	_ = e.logAudit(ctx, e.handles.RW, "source.register", "source", s.SourceID, req.Actor, nil, map[string]any{
		"scope":    s.Scope,
		"kind":     s.Kind,
		"location": s.Location,
	})

	entry, err := e.getSourceByID(ctx, s.SourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	return memory.DiscoverResponse{Status: "ok", Source: &entry}, nil
}

func (e *CoreEngine) upsertConfigSource(ctx context.Context, s memory.SourceSpec) error {
	if err := validateSourceSpec(&s); err != nil {
		return err
	}
	fieldSpecJSON := marshalJSONString(s.FieldSpec, "{}")
	metaJSON := marshalJSONString(s.Meta, "{}")

	// Skip no-op DB writes on startup when the config source is unchanged.
	var curScope, curKind, curProv, curLoc, curDesc, curWhen, curField, curHint, curMeta string
	err := e.handles.RO.QueryRowContext(ctx, `
		SELECT scope, kind, provider, location, description, when_to_use, field_spec_json, access_hint, meta_json
		FROM source_registry WHERE source_id = ?`, s.SourceID).Scan(
		&curScope, &curKind, &curProv, &curLoc, &curDesc, &curWhen, &curField, &curHint, &curMeta,
	)
	if err == nil &&
		curScope == s.Scope && curKind == s.Kind && curProv == s.Provider &&
		curLoc == s.Location && curDesc == s.Description && curWhen == s.WhenToUse &&
		curField == fieldSpecJSON && curHint == s.AccessHint && curMeta == metaJSON {
		return nil
	}

	nowStr := e.nowRFC3339()
	_, err = e.handles.RW.ExecContext(ctx, `
		INSERT INTO source_registry (
			source_id, scope, kind, provider, location, description, when_to_use,
			field_spec_json, access_hint, meta_json, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			scope = excluded.scope,
			kind = excluded.kind,
			provider = excluded.provider,
			location = excluded.location,
			description = excluded.description,
			when_to_use = excluded.when_to_use,
			field_spec_json = excluded.field_spec_json,
			access_hint = excluded.access_hint,
			meta_json = excluded.meta_json,
			updated_at = excluded.updated_at`,
		s.SourceID, s.Scope, s.Kind, s.Provider, s.Location, s.Description, s.WhenToUse,
		fieldSpecJSON, s.AccessHint, metaJSON,
		nowStr, nowStr,
	)
	return err
}

func (e *CoreEngine) discoverUpdateSource(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if req.Source == nil {
		return memory.DiscoverResponse{}, fmt.Errorf("source spec is required for update_source")
	}
	s := *req.Source
	if err := validateSourceSpec(&s); err != nil {
		return memory.DiscoverResponse{}, err
	}
	before, err := e.getSourceByID(ctx, s.SourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	nowStr := e.nowRFC3339()
	_, err = e.handles.RW.ExecContext(ctx, `
		UPDATE source_registry
		SET scope = ?, kind = ?, provider = ?, location = ?, description = ?, when_to_use = ?,
		    field_spec_json = ?, access_hint = ?, meta_json = ?, updated_at = ?
		WHERE source_id = ?`,
		s.Scope, s.Kind, s.Provider, s.Location, s.Description, s.WhenToUse,
		marshalJSONString(s.FieldSpec, "{}"), s.AccessHint, marshalJSONString(s.Meta, "{}"), nowStr, s.SourceID,
	)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	_ = e.logAudit(ctx, e.handles.RW, "source.update", "source", s.SourceID, req.Actor, before, s)
	after, err := e.getSourceByID(ctx, s.SourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	return memory.DiscoverResponse{Status: "ok", Source: &after}, nil
}

func (e *CoreEngine) discoverSetSourceStatus(ctx context.Context, sourceID, status, actor string) (memory.DiscoverResponse, error) {
	if sourceID == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("source_id is required")
	}
	before, err := e.getSourceByID(ctx, sourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	_, err = e.handles.RW.ExecContext(ctx, `UPDATE source_registry SET status = ?, updated_at = ? WHERE source_id = ?`, status, e.nowRFC3339(), sourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	_ = e.logAudit(ctx, e.handles.RW, "source."+status, "source", sourceID, actor, map[string]any{"status": before.Status}, map[string]any{"status": status})
	after, err := e.getSourceByID(ctx, sourceID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	return memory.DiscoverResponse{Status: "ok", Source: &after}, nil
}

func (e *CoreEngine) findDuplicateSources(ctx context.Context, sourceID, scope, location string) ([]memory.SourceEntry, error) {
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT source_id, scope, kind, provider, location, description, when_to_use,
		       field_spec_json, access_hint, meta_json, status, created_at, updated_at, COALESCE(last_referenced_at, '')
		FROM source_registry
		WHERE status = 'active' AND (source_id = ? OR (scope = ? AND location = ?))`,
		sourceID, scope, location,
	)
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
		s.FieldSpec = unmarshalMap(fieldJSON)
		s.Meta = unmarshalMap(metaJSON)
		out = append(out, s)
	}
	return out, rows.Err()
}

func (e *CoreEngine) getSourceByID(ctx context.Context, sourceID string) (memory.SourceEntry, error) {
	var s memory.SourceEntry
	var fieldJSON, metaJSON string
	err := e.handles.RO.QueryRowContext(ctx, `
		SELECT source_id, scope, kind, provider, location, description, when_to_use,
		       field_spec_json, access_hint, meta_json, status, created_at, updated_at, COALESCE(last_referenced_at, '')
		FROM source_registry WHERE source_id = ?`, sourceID).Scan(
		&s.SourceID, &s.Scope, &s.Kind, &s.Provider, &s.Location, &s.Description, &s.WhenToUse,
		&fieldJSON, &s.AccessHint, &metaJSON, &s.Status, &s.CreatedAt, &s.UpdatedAt, &s.LastReferencedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s, fmt.Errorf("source %q not found", sourceID)
		}
		return s, err
	}
	s.FieldSpec = unmarshalMap(fieldJSON)
	s.Meta = unmarshalMap(metaJSON)
	return s, nil
}

func validateSourceSpec(s *memory.SourceSpec) error {
	if strings.TrimSpace(s.SourceID) == "" {
		return fmt.Errorf("source_id is required")
	}
	if strings.TrimSpace(s.Scope) == "" {
		return fmt.Errorf("scope is required")
	}
	if s.Kind == "" {
		s.Kind = "custom"
	}
	if !validSourceKind[s.Kind] {
		return fmt.Errorf("invalid source kind %q", s.Kind)
	}
	if s.Provider == "" {
		s.Provider = "agent"
	}
	if strings.TrimSpace(s.Location) == "" {
		return fmt.Errorf("location is required")
	}
	if strings.TrimSpace(s.Description) == "" {
		return fmt.Errorf("description is required")
	}
	if strings.TrimSpace(s.WhenToUse) == "" {
		s.WhenToUse = s.Description
	}
	return nil
}

func resolveRootPath(raw string) (string, error) {
	abs, err := config.ExpandPath(raw)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	}
	parent := filepath.Dir(abs)
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Clean(filepath.Join(realParent, filepath.Base(abs))), nil
	}
	return abs, nil
}

func confinedPath(rootAbs, relPath string, allowMissing bool) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", fmt.Errorf("empty rel_path")
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("rel_path %q must be relative", relPath)
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path traversal rejected: %q", relPath)
	}

	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			rootReal = filepath.Clean(rootAbs)
		} else {
			return "", fmt.Errorf("resolve root %q: %w", rootAbs, err)
		}
	}
	rootReal = filepath.Clean(rootReal)

	joined := filepath.Join(rootReal, cleaned)

	targetReal, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if !allowMissing || !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		cur := filepath.Dir(joined)
		var tail []string
		tail = append(tail, filepath.Base(joined))
		for {
			if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
				parts := append([]string{resolved}, reverseStrings(tail)...)
				targetReal = filepath.Clean(filepath.Join(parts...))
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return "", fmt.Errorf("cannot resolve ancestor for %q", relPath)
			}
			tail = append(tail, filepath.Base(cur))
			cur = parent
		}
	}

	relCheck, err := filepath.Rel(rootReal, targetReal)
	if err != nil {
		return "", fmt.Errorf("path confinement check failed: %w", err)
	}
	if relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes root %q via symlink or traversal", relPath, rootAbs)
	}
	return targetReal, nil
}

func reverseStrings(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func deriveRootID(absPath string) string {
	base := strings.ToLower(filepath.Base(absPath))
	slug := slugRegex.ReplaceAllString(base, "-")
	slug = strings.Trim(slug, "-_")
	if slug == "" {
		slug = "root"
	}
	sum := sha256.Sum256([]byte(absPath))
	return fmt.Sprintf("%s-%s", slug, hex.EncodeToString(sum[:3]))
}

func deriveScope(rootID, relPath string) string {
	slash := filepath.ToSlash(filepath.Clean(relPath))
	dir := filepath.Dir(slash)
	if dir == "." || dir == "" {
		return "root:" + rootID
	}
	top := strings.Split(dir, "/")[0]
	return "root:" + rootID + ":" + strings.ToLower(slugRegex.ReplaceAllString(top, "-"))
}

type parsedFileMeta struct {
	Title      string
	Summary    string
	Tags       []string
	Role       string
	Scope      string
	Snippet    string
	Unresolved bool
}

func extractFileMetadata(absPath, relPath, defaultRole string) (parsedFileMeta, string, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return parsedFileMeta{}, "", err
	}
	hashHex := sha256Hex(data)

	meta := parsedFileMeta{
		Role: inferGenericRole(relPath, defaultRole),
	}

	body := string(data)
	hasFrontmatterSummary := false

	if strings.HasPrefix(body, "---\n") || strings.HasPrefix(body, "---\r\n") {
		rest := strings.TrimPrefix(body, "---\r\n")
		rest = strings.TrimPrefix(rest, "---\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fmRaw := rest[:idx]
			body = rest[idx+4:]
			var fm struct {
				Title       string   `yaml:"title"`
				Name        string   `yaml:"name"`
				Description string   `yaml:"description"`
				Summary     string   `yaml:"summary"`
				Role        string   `yaml:"role"`
				Scope       string   `yaml:"scope"`
				Tags        []string `yaml:"tags"`
			}
			if err := yaml.Unmarshal([]byte(fmRaw), &fm); err == nil {
				if fm.Title != "" {
					meta.Title = fm.Title
				} else if fm.Name != "" {
					meta.Title = fm.Name
				}
				if fm.Summary != "" {
					meta.Summary = fm.Summary
					hasFrontmatterSummary = true
				} else if fm.Description != "" {
					meta.Summary = fm.Description
					hasFrontmatterSummary = true
				}
				if validRoles[strings.ToLower(fm.Role)] {
					meta.Role = strings.ToLower(fm.Role)
				}
				if fm.Scope != "" {
					meta.Scope = fm.Scope
				}
				meta.Tags = fm.Tags
			}
		}
	}

	sc := bufio.NewScanner(strings.NewReader(body))
	var previewLines []string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		if meta.Title == "" && strings.HasPrefix(line, "#") {
			meta.Title = strings.TrimSpace(strings.TrimLeft(line, "#"))
			continue
		}
		if !strings.HasPrefix(line, "#") {
			previewLines = append(previewLines, line)
			if len(previewLines) >= 2 {
				break
			}
		}
	}

	if meta.Title == "" {
		meta.Title = strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
	}
	meta.Snippet = truncateRunes(strings.Join(previewLines, " "), 200)
	if meta.Summary == "" {
		if meta.Snippet != "" {
			meta.Summary = meta.Snippet
		} else {
			meta.Summary = meta.Title
		}
	}
	if !hasFrontmatterSummary {
		meta.Unresolved = true
	}
	return meta, hashHex, nil
}

func inferGenericRole(relPath, defaultRole string) string {
	base := strings.ToUpper(filepath.Base(relPath))
	switch base {
	case "SKILL.MD", "CLAUDE.MD", "AGENTS.MD":
		return "skill"
	case "README.MD":
		return "knowledge"
	default:
		if validRoles[defaultRole] {
			return defaultRole
		}
		return "reference"
	}
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-1]) + "…"
}
