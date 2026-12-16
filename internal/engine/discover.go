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
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

const (
	maxIndexedFileBytes = 256 * 1024
	maxBodyExcerptRunes = 16384
)

var (
	slugRegex       = regexp.MustCompile(`[^a-z0-9_-]+`)
	skipDirNames    = map[string]bool{".git": true, ".hg": true, ".svn": true, ".venv": true, "node_modules": true, "vendor": true, "dist": true, "build": true, "__pycache__": true, "target": true, ".idea": true, ".vscode": true}
	skipFileNames   = map[string]bool{"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "Cargo.lock": true, "poetry.lock": true}
	indexableExts   = map[string]bool{".md": true, ".mdx": true, ".txt": true, ".rst": true, ".yaml": true, ".yml": true, ".toml": true, ".json": true}
	validAccessMode = map[string]bool{"scan_only": true, "write_target": true, "read_write": true}
	validRoles      = map[string]bool{"skill": true, "rule": true, "knowledge": true, "memory": true, "domain": true, "reference": true, "custom": true}
	validPolicies   = map[string]bool{"human_review": true, "pr_only": true, "auto": true, "read_only": true, "guardian": true}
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
			return memory.DiscoverResponse{}, fmt.Errorf("%w: root spec is required for mode=register_root", memory.ErrInvalidInput)
		}
		root, err := e.registerRoot(ctx, *req.Root, "runtime", req.Actor)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		return memory.DiscoverResponse{Status: "ok", Root: &root}, nil
	case "retire_root":
		return e.discoverRetireRoot(ctx, req)
	case "presaturate":
		return e.discoverPresaturate(ctx, req)
	case "upsert_target":
		return e.discoverUpsertTarget(ctx, req)
	case "remove_curation":
		return e.discoverRemoveCuration(ctx, req)
	case "rename_curation":
		return e.discoverRenameCuration(ctx, req)
	case "restore_curation":
		return e.discoverRestoreCuration(ctx, req)
	case "recompute_ranks":
		edges, err := e.recomputeLinksAndFamilies(ctx)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		return memory.DiscoverResponse{
			Status: "ok",
			Meta:   map[string]any{"links_indexed": edges},
		}, nil
	case "prune_telemetry":
		prunedLogs, prunedImp := e.pruneRecallTelemetry(ctx)
		return memory.DiscoverResponse{
			Status: "ok",
			Meta: map[string]any{
				"pruned_recall_logs":        prunedLogs,
				"pruned_recall_impressions": prunedImp,
			},
		}, nil
	case "check_drift":
		return e.discoverCheckDrift(ctx, req)
	case "mark_missing":
		return e.discoverMarkMissing(ctx, req)
	case "sync_proposals":
		rep, err := e.syncProposalsFromMarkdown(ctx, req.ProposalStoreDir)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		// #106: Retry lagging Markdown write-backs for already-committed terminal
		// proposals automatically during sync_proposals.
		repaired := 0
		if len(rep.NeedsWriteBack) > 0 {
			var wbWarn []string
			repaired, wbWarn = e.retryPendingWriteBacks(ctx, rep.NeedsWriteBack)
			rep.Warnings = append(rep.Warnings, wbWarn...)
		}
		// #211 + #216: Bootstrap any empty active roots and incrementally reconcile
		// targets modified, added, deleted, or reverted by Sidera on other machines.
		bootstrapped, targetsSynced, targetsRemoved, recWarns := e.reconcileTargetsAfterProposalSync(ctx)
		rep.Warnings = append(rep.Warnings, recWarns...)
		// #212, #240, #243: Flush any locally-buffered offline usage signals,
		// curation history records, and watch events into the shared store (bounded).
		signalsFlushed := e.flushPendingUsageSignals(ctx)
		curHistFlushed := e.flushPendingCurationHistory(ctx)
		eventsFlushed := e.flushPendingWatchEvents(ctx)
		var meta map[string]any
		if len(rep.Warnings) > 0 || repaired > 0 || bootstrapped > 0 || targetsSynced > 0 || targetsRemoved > 0 || signalsFlushed > 0 || curHistFlushed > 0 || eventsFlushed > 0 {
			meta = map[string]any{}
			if len(rep.Warnings) > 0 {
				meta["warnings"] = rep.Warnings
			}
			if repaired > 0 {
				meta["writebacks_repaired"] = repaired
			}
			if bootstrapped > 0 {
				meta["bootstrapped_roots"] = bootstrapped
			}
			if targetsSynced > 0 {
				meta["targets_synced"] = targetsSynced
			}
			if targetsRemoved > 0 {
				meta["targets_removed"] = targetsRemoved
			}
			if signalsFlushed > 0 {
				meta["signals_flushed"] = signalsFlushed
			}
			if curHistFlushed > 0 {
				meta["curation_history_flushed"] = curHistFlushed
			}
			if eventsFlushed > 0 {
				meta["events_flushed"] = eventsFlushed
			}
		}
		return memory.DiscoverResponse{
			Status:          "ok",
			IndexedCount:    targetsSynced,
			SyncedProposals: rep.SyncedProposals,
			Meta:            meta,
		}, nil
	case "repair_store_marker":
		return e.discoverRepairStoreMarker(ctx, req)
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
		return memory.RootEntry{}, fmt.Errorf("%w: invalid access_mode %q", memory.ErrInvalidInput, accessMode)
	}

	role := spec.DefaultRole
	if role == "" {
		role = "reference"
	}
	if !validRoles[role] {
		return memory.RootEntry{}, fmt.Errorf("%w: invalid default_role %q", memory.ErrInvalidInput, role)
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
		return memory.RootEntry{}, fmt.Errorf("%w: invalid promotion_policy %q", memory.ErrInvalidInput, policy)
	}

	policyFile := strings.TrimSpace(spec.PolicyFile)
	excludeJSON := marshalJSONString(cleanExcludeList(spec.ExcludePaths), "[]")
	roleRulesJSON := marshalJSONString(spec.RoleRules, "[]")

	// Look up existing roots by abs_path AND by requested root_id so we can:
	// (a) skip no-op writes/audit rows on read-only CLI startup, and
	// (b) cleanly handle changing a root's path when keeping the same root_id.
	var byPath memory.RootEntry
	var byPathExcludeJSON, byPathRoleRulesJSON string
	hasByPath := e.handles.RO.QueryRowContext(ctx, `
		SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at
		FROM knowledge_roots WHERE abs_path = ?`, absPath).Scan(
		&byPath.RootID, &byPath.AbsPath, &byPath.AccessMode, &byPath.DefaultRole,
		&byPath.PromotionPolicy, &byPath.PolicyFile, &byPathExcludeJSON, &byPathRoleRulesJSON, &byPath.Origin, &byPath.Status, &byPath.CreatedAt, &byPath.UpdatedAt,
	) == nil
	byPath.ExcludePaths = unmarshalStringSlice(byPathExcludeJSON)
	byPath.RoleRules = unmarshalRoleRules(byPathRoleRulesJSON)

	reqID := strings.TrimSpace(spec.RootID)
	var byID memory.RootEntry
	var byIDExcludeJSON, byIDRoleRulesJSON string
	hasByID := false
	if reqID != "" {
		hasByID = e.handles.RO.QueryRowContext(ctx, `
			SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at
			FROM knowledge_roots WHERE root_id = ?`, reqID).Scan(
			&byID.RootID, &byID.AbsPath, &byID.AccessMode, &byID.DefaultRole,
			&byID.PromotionPolicy, &byID.PolicyFile, &byIDExcludeJSON, &byIDRoleRulesJSON, &byID.Origin, &byID.Status, &byID.CreatedAt, &byID.UpdatedAt,
		) == nil
		byID.ExcludePaths = unmarshalStringSlice(byIDExcludeJSON)
		byID.RoleRules = unmarshalRoleRules(byIDRoleRulesJSON)
	}

	if hasByPath && reqID != "" && byPath.RootID != reqID {
		if hasByID {
			return memory.RootEntry{}, fmt.Errorf("%w: root conflict: path %q is already registered under root_id %q while %q points to %q",
				memory.ErrConflict, absPath, byPath.RootID, byID.RootID, byID.AbsPath)
		}
		// #81: If an ad-hoc (non-config) root was created first by presaturate/runtime
		// and memory.yaml now declares an explicit root_id for that exact path, adopt
		// the declared root_id atomically across SQLite and curation.yaml.
		if origin == "config" && byPath.Origin != "config" {
			effPolicyFile := policyFile
			if effPolicyFile == "" {
				effPolicyFile = byPath.PolicyFile
			}
			if err := e.adoptRootID(ctx, byPath.RootID, reqID, absPath, accessMode, role, policy, effPolicyFile, excludeJSON, roleRulesJSON, actor); err != nil {
				return memory.RootEntry{}, err
			}
			return e.getRootByID(ctx, reqID)
		}
		return memory.RootEntry{}, fmt.Errorf("%w: root_id conflict: path %q is already registered under root_id %q (cannot silently rename to %q)",
			memory.ErrConflict, absPath, byPath.RootID, reqID)
	}

	// #104a: Reject overlapping active writable roots so an outer root can never
	// bypass an inner guardian root's path rules, Tier 2 protection, or exclusions.
	if accessMode != "scan_only" {
		selfID := reqID
		if hasByPath {
			selfID = byPath.RootID
		} else if selfID == "" {
			selfID = deriveRootID(absPath)
		}
		if oRows, oerr := e.handles.RO.QueryContext(ctx, `
			SELECT root_id, abs_path FROM knowledge_roots
			WHERE status = 'active' AND access_mode IN ('write_target', 'read_write')`); oerr == nil {
			var overlapErr error
			for oRows.Next() {
				var otherID, otherAbs string
				if oRows.Scan(&otherID, &otherAbs) == nil {
					if otherID == selfID || filepath.Clean(otherAbs) == filepath.Clean(absPath) {
						continue
					}
					if isUnderDir(otherAbs, absPath) || isUnderDir(absPath, otherAbs) {
						sentinel := memory.ErrConflict
						hint := ""
						if origin == "config" {
							sentinel = memory.ErrInvalidInput
							hint = fmt.Sprintf(" (retire the overlapping runtime root with 'sidera discover --retire-root %s --actor guardian-agent' or adjust memory.yaml)", otherID)
						}
						overlapErr = fmt.Errorf("%w: overlapping writable roots rejected: %q (%s) overlaps active writable root %q (%s)%s",
							sentinel, selfID, absPath, otherID, otherAbs, hint)
						break
					}
				}
			}
			oRows.Close()
			if overlapErr != nil {
				return memory.RootEntry{}, overlapErr
			}
		}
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
		effRoleRulesJSON := roleRulesJSON
		if len(spec.RoleRules) == 0 && origin != "config" {
			effRoleRulesJSON = byPathRoleRulesJSON
		}
		if byPath.AccessMode == accessMode &&
			byPath.DefaultRole == role &&
			byPath.PromotionPolicy == policy &&
			byPath.PolicyFile == effPolicyFile &&
			byPathExcludeJSON == effExcludeJSON &&
			byPathRoleRulesJSON == effRoleRulesJSON &&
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
		effRoleRulesJSON := roleRulesJSON
		if len(spec.RoleRules) == 0 && origin != "config" {
			effRoleRulesJSON = byIDRoleRulesJSON
		}
		_, err = e.handles.RW.ExecContext(ctx, `
			UPDATE knowledge_roots
			SET abs_path = ?, access_mode = ?, default_role = ?, promotion_policy = ?,
			    policy_file = ?, exclude_paths_json = ?, role_rules_json = ?, status = 'active', updated_at = ?
			WHERE root_id = ?`,
			absPath, accessMode, role, policy, effPolicyFile, effExcludeJSON, effRoleRulesJSON, nowStr, byID.RootID,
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
	effRoleRulesForInsert := roleRulesJSON
	if hasByPath && len(spec.RoleRules) == 0 && origin != "config" {
		effRoleRulesForInsert = byPathRoleRulesJSON
	}

	_, err = e.handles.RW.ExecContext(ctx, `
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)
		ON CONFLICT(abs_path) DO UPDATE SET
			access_mode = excluded.access_mode,
			default_role = excluded.default_role,
			promotion_policy = excluded.promotion_policy,
			policy_file = CASE WHEN excluded.policy_file != '' THEN excluded.policy_file ELSE knowledge_roots.policy_file END,
			exclude_paths_json = excluded.exclude_paths_json,
			role_rules_json = excluded.role_rules_json,
			status = 'active',
			updated_at = excluded.updated_at`,
		rootID, absPath, accessMode, role, policy, policyFile, effExcludeForInsert, effRoleRulesForInsert, origin, nowStr, nowStr,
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

// adoptRootID atomically migrates a non-config root (e.g. created by ad-hoc
// presaturate) to an explicit config-declared root_id (#81), preserving all
// indexed targets, links, stats, feedback, proposals, snapshots, and curation.yaml.
func (e *CoreEngine) adoptRootID(
	ctx context.Context,
	oldID, newID, absPath, accessMode, role, policy, policyFile, excludeJSON, roleRulesJSON, actor string,
) error {
	nowStr := e.nowRFC3339()
	oldPrefix := oldID + ":"
	newPrefix := newID + ":"
	oldPrefLen := len(oldPrefix)

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin adopt root_id tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Move old row's abs_path temporarily to satisfy UNIQUE(abs_path) without
	// triggering ON DELETE CASCADE on knowledge_targets before repointing them.
	if _, err := tx.ExecContext(ctx, `UPDATE knowledge_roots SET abs_path = ? WHERE root_id = ?`, absPath+"\x00adopt:"+oldID, oldID); err != nil {
		return fmt.Errorf("stage old root %q: %w", oldID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, 'config', 'active', created_at, ?
		FROM knowledge_roots WHERE root_id = ?`,
		newID, absPath, accessMode, role, policy, policyFile, excludeJSON, roleRulesJSON, nowStr, oldID,
	); err != nil {
		return fmt.Errorf("insert adopted root %q: %w", newID, err)
	}

	// Re-key knowledge_targets rows belonging to oldID with new target_key and deterministic target_id.
	type tgtRow struct{ oldTID, relPath string }
	var toUpdate []tgtRow
	rows, err := tx.QueryContext(ctx, `SELECT target_id, rel_path FROM knowledge_targets WHERE root_id = ?`, oldID)
	if err != nil {
		return fmt.Errorf("query targets for adopt root_id: %w", err)
	}
	for rows.Next() {
		var tr tgtRow
		if err := rows.Scan(&tr.oldTID, &tr.relPath); err != nil {
			rows.Close()
			return err
		}
		toUpdate = append(toUpdate, tr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, tr := range toUpdate {
		nk := makeTargetKey(newID, tr.relPath)
		ntid := deterministicTargetID(nk)
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_targets
			SET root_id = ?, target_key = ?, target_id = ?, updated_at = ?
			WHERE target_id = ?`,
			newID, nk, ntid, nowStr, tr.oldTID,
		); err != nil {
			return fmt.Errorf("rekey target %q: %w", tr.relPath, err)
		}
	}

	// Rewrite cross-target references, derived scopes (#194), links, stats, impressions, feedback, snapshots, and proposals.
	oldScopePrefix := "root:" + oldID
	newScopePrefix := "root:" + newID
	oldScopeLen := len(oldScopePrefix)
	rewriteStmts := []struct {
		sql  string
		args []any
	}{
		{
			`UPDATE knowledge_targets SET scope = ? || SUBSTR(scope, ?) WHERE root_id = ? AND (scope = ? OR SUBSTR(scope, 1, ?) = ?)`,
			[]any{newScopePrefix, oldScopeLen + 1, newID, oldScopePrefix, oldScopeLen + 1, oldScopePrefix + ":"},
		},
		{
			`UPDATE knowledge_targets SET parent_skill_key = ? || SUBSTR(parent_skill_key, ?) WHERE SUBSTR(parent_skill_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE knowledge_targets SET superseded_by = ? || SUBSTR(superseded_by, ?) WHERE SUBSTR(superseded_by, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE knowledge_links SET src_key = ? || SUBSTR(src_key, ?) WHERE src_type = 'target' AND SUBSTR(src_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE knowledge_links SET dst_key = ? || SUBSTR(dst_key, ?) WHERE SUBSTR(dst_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE target_stats SET target_key = ? || SUBSTR(target_key, ?) WHERE SUBSTR(target_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE target_feedback_events SET target_key = ? || SUBSTR(target_key, ?) WHERE SUBSTR(target_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE recall_impressions SET target_key = ? || SUBSTR(target_key, ?) WHERE SUBSTR(target_key, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE file_snapshots SET root_id = ? WHERE root_id = ?`,
			[]any{newID, oldID},
		},
		{
			`UPDATE proposals SET target_ref = ? || SUBSTR(target_ref, ?) WHERE SUBSTR(target_ref, 1, ?) = ?`,
			[]any{newPrefix, oldPrefLen + 1, oldPrefLen, oldPrefix},
		},
		{
			`UPDATE sidera_meta SET key = ? WHERE key = ?`,
			[]any{rootFullScannedMetaPrefix + newID, rootFullScannedMetaPrefix + oldID},
		},
		{
			`UPDATE sidera_meta SET key = ? WHERE key = ?`,
			[]any{rootPartialOnlyMetaPrefix + newID, rootPartialOnlyMetaPrefix + oldID},
		},
	}
	for _, st := range rewriteStmts {
		if _, err := tx.ExecContext(ctx, st.sql, st.args...); err != nil {
			return fmt.Errorf("adopt root_id rewrite: %w", err)
		}
	}

	// Arch P2: Also rewrite durable "_applied_binding.root_id" inside proposals.payload_json
	// atomically in the same transaction, and collect affected proposal/snapshot IDs so
	// shared proposal_store mirrors & Markdown files stay consistent after commit.
	var adoptedPropIDs []string
	adoptedPropSeen := make(map[string]bool)
	if pRows, perr := tx.QueryContext(ctx, `SELECT proposal_id, target_ref, payload_json FROM proposals`); perr == nil {
		type bindingUpdate struct {
			pid         string
			payloadJSON string
		}
		var updates []bindingUpdate
		for pRows.Next() {
			var pid, tref, pjson string
			if pRows.Scan(&pid, &tref, &pjson) != nil {
				continue
			}
			if strings.HasPrefix(tref, newPrefix) && !adoptedPropSeen[pid] {
				adoptedPropSeen[pid] = true
				adoptedPropIDs = append(adoptedPropIDs, pid)
			}
			pm := unmarshalMap(pjson)
			if b, ok := extractAppliedBinding(pm); ok && b.RootID == oldID {
				b.RootID = newID
				pm = withAppliedBinding(pm, b)
				updates = append(updates, bindingUpdate{pid: pid, payloadJSON: marshalJSONString(pm, "{}")})
				if !adoptedPropSeen[pid] {
					adoptedPropSeen[pid] = true
					adoptedPropIDs = append(adoptedPropIDs, pid)
				}
			}
		}
		pRows.Close()
		for _, u := range updates {
			if _, uerr := tx.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, u.payloadJSON, u.pid); uerr != nil {
				return fmt.Errorf("adopt root_id rewrite applied_binding for %q: %w", u.pid, uerr)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_roots WHERE root_id = ?`, oldID); err != nil {
		return fmt.Errorf("remove old root %q after adopt: %w", oldID, err)
	}
	if err := e.logAudit(ctx, tx, "root.adopt_id", "root", newID, defaultActor(actor),
		map[string]any{"root_id": oldID, "abs_path": absPath},
		map[string]any{"root_id": newID, "abs_path": absPath, "targets_migrated": len(toUpdate)},
	); err != nil {
		return fmt.Errorf("log adopt root_id audit: %w", err)
	}
	// Arch P2a: Persist a durable pending publication entry inside the adoption tx
	// whenever proposal_store is configured so store outages are retried cleanly on
	// later Open / sync_proposals runs without leaving shared mirrors stranded.
	if strings.TrimSpace(e.cfg.ProposalStore.Dir) != "" {
		if err := enqueuePendingRootAdoptionTx(ctx, tx, pendingRootAdoption{
			ID:          e.newID("radopt"),
			OldID:       oldID,
			NewID:       newID,
			ProposalIDs: adoptedPropIDs,
			CreatedAt:   nowStr,
		}); err != nil {
			return fmt.Errorf("enqueue pending root adoption: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit adopt root_id: %w", err)
	}

	// #204, Arch P2a, Arch P2b: Publish adopted root_id to proposal_store mirrors &
	// Markdown files safely (updating existing .md in place from disk so shared
	// discussion notes and approvals survive). Any failure leaves the entry queued
	// in sidera_meta for automatic retry on later Open / sync_proposals.
	_, _ = e.flushPendingRootAdoptions(ctx, "")

	// #260: Migrate per-target operation sequence files under <store>/seq/ (or
	// legacy .locks/) so adopted roots keep strictly monotonic op_seq values.
	if base, _, _, enabled, serr := e.resolveProposalStoreDirs(""); serr == nil && enabled {
		for _, item := range toUpdate {
			oldName := targetOpSeqFileName(oldID, item.relPath)
			newName := targetOpSeqFileName(newID, item.relPath)
			if oldName == newName {
				continue
			}
			var oldSt, newSt targetOpSeqState
			if raw, rerr := os.ReadFile(filepath.Join(base, "seq", oldName)); rerr == nil {
				_ = json.Unmarshal(raw, &oldSt)
			} else if raw, rerr := os.ReadFile(filepath.Join(base, ".locks", oldName)); rerr == nil {
				_ = json.Unmarshal(raw, &oldSt)
			}
			if oldSt.Seq <= 0 {
				continue
			}
			newPath := filepath.Join(base, "seq", newName)
			if raw, rerr := os.ReadFile(newPath); rerr == nil {
				_ = json.Unmarshal(raw, &newSt)
			}
			if oldSt.Seq > newSt.Seq {
				if data, merr := json.Marshal(oldSt); merr == nil {
					_ = os.MkdirAll(filepath.Dir(newPath), 0o755)
					_ = atomicWriteFile(newPath, data, 0o644)
				}
			}
		}
	}

	// Best-effort rekey matching entries in curation.yaml as well.
	if curPath := e.CurationFilePath(); curPath != "" {
		if unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, actor); lerr == nil {
			if ov, oerr := e.loadCurationOverlay(); oerr == nil && len(ov.Targets) > 0 {
				changed := false
				updated := make(map[string]CurationEntry, len(ov.Targets))
				for k, v := range ov.Targets {
					nk := k
					if strings.HasPrefix(k, oldPrefix) {
						nk = newPrefix + strings.TrimPrefix(k, oldPrefix)
						changed = true
					}
					if strings.HasPrefix(v.SupersededBy, oldPrefix) {
						v.SupersededBy = newPrefix + strings.TrimPrefix(v.SupersededBy, oldPrefix)
						changed = true
					}
					updated[nk] = v
				}
				if changed && verifyLock() == nil {
					ov.Targets = updated
					_ = e.saveCurationOverlay(ov)
				}
			}
			_ = unlock()
		}
	}
	return nil
}

func (e *CoreEngine) getRootByID(ctx context.Context, rootID string) (memory.RootEntry, error) {
	var r memory.RootEntry
	var excludeJSON, roleRulesJSON string
	err := e.handles.RO.QueryRowContext(ctx, `
		SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at
		FROM knowledge_roots WHERE root_id = ?`, rootID).Scan(
		&r.RootID, &r.AbsPath, &r.AccessMode, &r.DefaultRole, &r.PromotionPolicy, &r.PolicyFile, &excludeJSON, &roleRulesJSON, &r.Origin, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, fmt.Errorf("%w: root %q not found", memory.ErrNotFound, rootID)
		}
		return r, fmt.Errorf("load root %q: %w", rootID, err)
	}
	r.ExcludePaths = unmarshalStringSlice(excludeJSON)
	r.RoleRules = unmarshalRoleRules(roleRulesJSON)
	return r, nil
}

// checkMostSpecificRoot enforces #104a defense-in-depth: if a strictly more
// specific active writable or config-origin root owns confinedAbs, refuse
// addressing the file through an enclosing outer root. (#135: runtime scan_only
// roots are ignored so an ad-hoc scan never locks out a configured guardian root.)
func (e *CoreEngine) checkMostSpecificRoot(ctx context.Context, root memory.RootEntry, confinedAbs string) error {
	cleanConfined := filepath.Clean(confinedAbs)
	cleanRoot := filepath.Clean(root.AbsPath)
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT root_id, abs_path FROM knowledge_roots
		WHERE status = 'active' AND (origin = 'config' OR access_mode IN ('write_target', 'read_write'))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var otherID, otherAbs string
		if rows.Scan(&otherID, &otherAbs) != nil {
			continue
		}
		otherClean := filepath.Clean(otherAbs)
		if otherID == root.RootID || otherClean == cleanRoot {
			continue
		}
		if len(otherClean) > len(cleanRoot) && isUnderDir(otherClean, cleanConfined) {
			return fmt.Errorf("%w: path %q belongs to more specific root %q (%s); address it through %q instead of %q",
				memory.ErrForbidden, cleanConfined, otherID, otherClean, otherID, root.RootID)
		}
	}
	return rows.Err()
}

// discoverRetireRoot disables a non-config root (e.g. an ad-hoc presaturate or
// runtime root) and marks its targets missing (#135).
func (e *CoreEngine) discoverRetireRoot(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if !e.isCurationAuthorized(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: retire_root requires a guardian/admin/human actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	rid := strings.TrimSpace(req.RootID)
	if rid == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: root_id is required for mode=retire_root", memory.ErrInvalidInput)
	}
	root, err := e.getRootByID(ctx, rid)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	if root.Origin == "config" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: root %q is declared in memory.yaml (origin=config); remove it from memory.yaml instead of retiring at runtime", memory.ErrForbidden, rid)
	}
	// #200: When opened via OpenForRetireRoot (skipping syncConfigSeeds), also
	// refuse retiring any root whose id or path is declared in memory.yaml.
	for _, rc := range append(append([]config.RootConfig(nil), e.cfg.ScanRoots...), e.cfg.WriteRoots...) {
		if strings.EqualFold(strings.TrimSpace(rc.ID), rid) {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: root %q is declared in memory.yaml (origin=config); remove it from memory.yaml instead of retiring at runtime", memory.ErrForbidden, rid)
		}
		if exp, perr := config.ExpandPath(rc.Path); perr == nil {
			if abs, aerr := filepath.Abs(exp); aerr == nil && filepath.Clean(abs) == filepath.Clean(root.AbsPath) {
				return memory.DiscoverResponse{}, fmt.Errorf("%w: root %q (%s) is declared in memory.yaml; remove it from memory.yaml instead of retiring at runtime", memory.ErrForbidden, rid, root.AbsPath)
			}
		}
	}
	nowStr := e.nowRFC3339()
	if _, err := e.handles.RW.ExecContext(ctx, `UPDATE knowledge_roots SET status = 'disabled', updated_at = ? WHERE root_id = ?`, nowStr, rid); err != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("disable root %q: %w", rid, err)
	}
	res, _ := e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE root_id = ? AND status = 'active'`, nowStr, rid)
	affected, _ := res.RowsAffected()
	e.clearRootFullScanned(ctx, rid)
	_ = e.logAudit(ctx, e.handles.RW, "root.retire", "root", rid, defaultActor(req.Actor),
		map[string]any{"status": root.Status, "origin": root.Origin},
		map[string]any{"status": "disabled", "targets_marked_missing": affected},
	)
	updated, _ := e.getRootByID(ctx, rid)
	return memory.DiscoverResponse{
		Status: "ok",
		Root:   &updated,
		Meta: map[string]any{
			"retired_root_id":        rid,
			"targets_marked_missing": affected,
		},
	}, nil
}

func (e *CoreEngine) discoverPresaturate(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	type presatTarget struct {
		root      memory.RootEntry
		walkRoot  string // equals root.AbsPath for full crawl, or a nested subfolder for prefix crawl (#135)
		subPrefix string // relative prefix inside root when crawling a subfolder
	}
	var targets []presatTarget

	if len(req.RootPaths) > 0 {
		mode := req.AccessMode
		if mode == "" {
			mode = "scan_only"
		}
		scanRoots, writeRoots, _ := e.listRoots(ctx, false)
		existingActive := append(scanRoots, writeRoots...)

		for _, p := range req.RootPaths {
			// #104c / #82 / #135: Reuse exact match OR enclosing registered root
			// (prefix-crawling the subfolder instead of registering a nested duplicate root!).
			if absP, aerr := resolveRootPath(p); aerr == nil {
				cleanP := filepath.Clean(absP)
				var bestRoot *memory.RootEntry
				for i := range existingActive {
					er := &existingActive[i]
					erClean := filepath.Clean(er.AbsPath)
					if erClean == cleanP || isUnderDir(erClean, cleanP) {
						if bestRoot == nil || len(erClean) > len(filepath.Clean(bestRoot.AbsPath)) {
							bestRoot = er
						}
					}
				}
				if bestRoot != nil {
					subRel := ""
					if filepath.Clean(bestRoot.AbsPath) != cleanP {
						if rel, rerr := filepath.Rel(bestRoot.AbsPath, cleanP); rerr == nil {
							subRel = cleanRelPath(rel)
						}
					}
					targets = append(targets, presatTarget{
						root:      *bestRoot,
						walkRoot:  cleanP,
						subPrefix: subRel,
					})
					continue
				}
			}
			r, err := e.registerRoot(ctx, memory.RootSpec{
				Path:        p,
				AccessMode:  mode,
				DefaultRole: req.Role,
			}, "presaturate", req.Actor)
			if err != nil {
				return memory.DiscoverResponse{}, err
			}
			existingActive = append(existingActive, r)
			targets = append(targets, presatTarget{root: r, walkRoot: r.AbsPath})
		}
	} else {
		scanRoots, writeRoots, err := e.listRoots(ctx, false)
		if err != nil {
			return memory.DiscoverResponse{}, err
		}
		for _, r := range append(scanRoots, writeRoots...) {
			targets = append(targets, presatTarget{root: r, walkRoot: r.AbsPath})
		}
	}

	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}

	ov, err := e.loadCurationOverlay()
	if err != nil {
		return memory.DiscoverResponse{}, err
	}

	var resp memory.DiscoverResponse
	resp.Status = "ok"
	var warnings []string
	var skippedRoots []string
	skippedFiles := 0
	missingMarked := 0
	curationExported := 0
	unacceptedEdits := 0

	if dualWarn := e.dualCurationOverlayWarning(); dualWarn != "" {
		warnings = append(warnings, dualWarn)
	}

	// #158b: When curation.file is explicitly set and its parent directory does
	// not exist (e.g. unmounted or unavailable shared dir), do NOT create the
	// directory or export a stale overlay; warn and preserve SQLite curation.
	explicitCurMissingDir := false
	if strings.TrimSpace(e.cfg.Curation.File) != "" {
		if curPath, cerr := e.curationFilePath(); cerr == nil && curPath != "" {
			if _, statErr := os.Stat(filepath.Dir(curPath)); errors.Is(statErr, os.ErrNotExist) {
				explicitCurMissingDir = true
				warnings = append(warnings, fmt.Sprintf("explicit curation.file %q parent directory %q does not exist; skipping overlay export and preserving existing SQLite curation for this run", curPath, filepath.Dir(curPath)))
			}
		}
	}

	// #139 + #143 + #158: If curation.yaml does not exist yet but SQLite holds
	// curated rows (e.g. upgrade from pre-overlay DB or missing overlay file),
	// export ALL curated columns into curation.yaml and warn instead of wiping.
	if !explicitCurMissingDir {
		if expCnt, expWarn, expErr := e.exportSQLiteCurationIfMissing(ctx, &ov); expErr == nil && expCnt > 0 {
			curationExported = expCnt
			if expWarn != "" {
				warnings = append(warnings, expWarn)
			}
		}
	}

	preserveCurated := e.CurationFilePath() == "" || explicitCurMissingDir

	for _, pt := range targets {
		root := pt.root
		walkRoot := pt.walkRoot
		info, err := os.Stat(walkRoot)
		if err != nil || !info.IsDir() {
			skippedRoots = append(skippedRoots, root.RootID)
			if root.Origin == "config" {
				warnings = append(warnings, fmt.Sprintf("root %q (%s) unavailable or not a directory; skipped", root.RootID, walkRoot))
			} else {
				warnings = append(warnings, fmt.Sprintf("non-config root %q (%s) unavailable or not a directory; skipped (run 'sidera discover --retire-root %s --actor guardian-agent' to retire it)", root.RootID, walkRoot, root.RootID))
			}
			continue
		}
		// #141: Keep memory.yaml and policy_file visible to crawl/recall/drift (forWrite=false).
		exclPatterns, skipAbs := e.effectiveExclusionsForRoot(root, req.IgnoreGlobs, "", false, false)
		seenRelPaths := make(map[string]bool)
		walkHadErr := false

		// #211 point 4 + #224 point 3: A root that this DB has never full-scanned
		// takes disk as its initial baseline (even if an earlier write inserted a
		// single row). Once full-scanned, only privileged actors accept out-of-band edits.
		hadFullScanBefore := e.isRootFullScanned(ctx, root.RootID)
		acceptBaseline := !hadFullScanBefore || e.canAcceptDriftBaseline(req.Actor, req)

		err = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				walkHadErr = true
				if rel, rerr := filepath.Rel(root.AbsPath, path); rerr == nil {
					seenRelPaths[cleanRelPath(filepath.ToSlash(rel))] = true
				}
				skippedFiles++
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
			cleanRel := cleanRelPath(relSlash)
			depth := strings.Count(cleanRel, "/") + 1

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
			// #140a: Files skipped due to stat error, size > maxIndexedFileBytes,
			// non-regular mode, confinement failure, or read error are still present
			// on disk — count them as seen so they are NOT falsely marked missing!
			fi, err := d.Info()
			if err != nil || fi.Size() > maxIndexedFileBytes || !fi.Mode().IsRegular() {
				seenRelPaths[cleanRel] = true
				skippedFiles++
				if err == nil && fi.Size() > maxIndexedFileBytes {
					warnings = append(warnings, fmt.Sprintf("skipped oversized file %s:%s (%d bytes > %d limit)", root.RootID, cleanRel, fi.Size(), maxIndexedFileBytes))
				}
				return nil
			}

			confined, err := confinedPath(root.AbsPath, rel, false)
			if err != nil {
				seenRelPaths[cleanRel] = true
				skippedFiles++
				return nil
			}

			meta, hashHex, err := extractFileMetadata(confined, relSlash, root)
			if err != nil {
				seenRelPaths[cleanRel] = true
				skippedFiles++
				warnings = append(warnings, fmt.Sprintf("skipped unreadable file %s:%s: %v", root.RootID, cleanRel, err))
				return nil
			}

			seenRelPaths[cleanRel] = true
			rowInput := mergeTargetPrecedence(root, relSlash, meta, hashHex, ov.Targets[makeTargetKey(root.RootID, relSlash)], nil)
			target, unaccepted, err := e.upsertTargetRowWithBaseline(ctx, root, rowInput, preserveCurated, acceptBaseline)
			if err != nil {
				return err
			}
			if unaccepted {
				unacceptedEdits++
			}
			resp.IndexedCount++
			resp.Targets = append(resp.Targets, target)
			if meta.Unresolved {
				resp.Unresolved = append(resp.Unresolved, memory.FilePreview{
					RootID:  root.RootID,
					RelPath: relSlash,
					Title:   meta.Title,
					Snippet: meta.Snippet,
				})
			}
			return nil
		})
		if err != nil {
			return resp, fmt.Errorf("presaturate %q: %w", walkRoot, err)
		}
		if walkHadErr {
			skippedRoots = append(skippedRoots, root.RootID)
			warnings = append(warnings, fmt.Sprintf("root %q encountered walk errors; skipped mark-missing for safety", root.RootID))
		}

		// #111 + #135 + #140 + #159a: Only mark missing on a full-root unfiltered clean walk;
		// rows now matching root.ExcludePaths are always marked missing, while remaining
		// missing rows respect maxDepth and the empty/50% safety guards.
		if pt.subPrefix == "" && len(req.IgnoreGlobs) == 0 && !walkHadErr {
			nowStr := e.nowRFC3339()
			if activeRows, qerr := e.handles.RO.QueryContext(ctx,
				`SELECT target_id, rel_path, content_hash FROM knowledge_targets WHERE root_id = ? AND status = 'active'`,
				root.RootID); qerr == nil {
				type staleRow struct{ id, rel, hash string }
				var toMarkExcluded []staleRow
				var toDeleteUnaccepted []staleRow
				var toMark []staleRow
				prevWithinDepth := 0
				for activeRows.Next() {
					var id, rp, ch string
					if activeRows.Scan(&id, &rp, &ch) == nil {
						cRel := cleanRelPath(rp)
						fullAbs := filepath.Join(root.AbsPath, filepath.FromSlash(cRel))
						if isPathExcluded(fullAbs, cRel, false, exclPatterns, skipAbs) {
							toMarkExcluded = append(toMarkExcluded, staleRow{id: id, rel: cRel, hash: ch})
							continue
						}
						// #140a: Never mark rows deeper than current maxDepth missing!
						if strings.Count(cRel, "/")+1 > maxDepth {
							continue
						}
						if !seenRelPaths[cRel] {
							if ch == "" {
								// #224 pt 2(c): An unaccepted new file that was deleted from
								// disk was never part of the accepted baseline — drop its row
								// cleanly so it leaves recall and index immediately.
								toDeleteUnaccepted = append(toDeleteUnaccepted, staleRow{id: id, rel: cRel, hash: ch})
								continue
							}
							prevWithinDepth++
							toMark = append(toMark, staleRow{id: id, rel: cRel, hash: ch})
							continue
						}
						if ch != "" {
							prevWithinDepth++
						}
					}
				}
				activeRows.Close()

				for _, sr := range toDeleteUnaccepted {
					e.deleteRemovedTarget(ctx, root.RootID, sr.rel)
				}
				for _, sr := range toMarkExcluded {
					if _, uerr := e.handles.RW.ExecContext(ctx,
						`UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_id = ?`,
						nowStr, sr.id); uerr == nil {
						missingMarked++
					}
				}
				if len(toMark) > 0 {
					if !acceptBaseline {
						// #211 point 4: Unprivileged bare discover never accepts out-of-band
						// deletions into the drift baseline; keep rows active so check_drift reports them.
						unacceptedEdits += len(toMark)
					} else if len(seenRelPaths) == 0 && prevWithinDepth > 0 && !req.Force {
						warnings = append(warnings, fmt.Sprintf("root %q yielded 0 indexable files (previously had %d active targets); skipped mark-missing to protect against unmounted/empty mount (pass force=true to override)", root.RootID, prevWithinDepth))
					} else if prevWithinDepth >= 4 && len(toMark)*2 > prevWithinDepth && !req.Force {
						warnings = append(warnings, fmt.Sprintf("root %q would mark %d/%d active targets missing (>50%%); skipped bulk mark-missing for safety (pass force=true to override)", root.RootID, len(toMark), prevWithinDepth))
					} else {
						for _, sr := range toMark {
							if _, uerr := e.handles.RW.ExecContext(ctx,
								`UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_id = ?`,
								nowStr, sr.id); uerr == nil {
								missingMarked++
							}
						}
					}
				}
			}
			// #224 pt 3: Record full-scan completion for this root in sidera_meta.
			e.markRootFullScanned(ctx, root.RootID)
		} else if !hadFullScanBefore {
			// #262: Subdirectory or filtered presaturate on a fresh root MUST mark
			// root_partial_only so the first recall or sync_proposals indexes the
			// rest of the root while preserving #245 for pre-0.5.0 DBs.
			e.markRootPartialOnly(ctx, root.RootID)
		}
	}

	resp.Meta = map[string]any{}
	if linksCount, rerr := e.recomputeLinksAndFamilies(ctx); rerr == nil {
		resp.Meta["links_indexed"] = linksCount
	}
	if missingMarked > 0 {
		resp.Meta["missing_marked"] = missingMarked
	}
	if unacceptedEdits > 0 {
		resp.Meta["unaccepted_edits"] = unacceptedEdits
	}
	if skippedFiles > 0 {
		resp.Meta["skipped_files"] = skippedFiles
	}
	if len(skippedRoots) > 0 {
		resp.Meta["skipped_roots"] = skippedRoots
	}
	if curationExported > 0 {
		resp.Meta["curation_exported"] = curationExported
	}
	if len(warnings) > 0 {
		resp.Meta["warnings"] = warnings
	}
	// #126: Run telemetry retention pruning during presaturate (instead of inside read-only diagnose).
	e.pruneRecallTelemetry(ctx)
	return resp, nil
}

// pruneRecallTelemetry enforces search.recall_log_retention_days outside read-only paths (#126).
func (e *CoreEngine) pruneRecallTelemetry(ctx context.Context) (logsDeleted, impressionsDeleted int64) {
	retDays := e.cfg.Search.RecallLogRetentionDays
	if retDays <= 0 {
		retDays = 90
	}
	retCutoff := e.now().AddDate(0, 0, -retDays)
	if res, err := e.handles.RW.ExecContext(ctx, `DELETE FROM recall_logs WHERE created_at < ?`, retCutoff.Format(time.RFC3339)); err == nil {
		logsDeleted, _ = res.RowsAffected()
	}
	if res, err := e.handles.RW.ExecContext(ctx, `DELETE FROM recall_impressions WHERE day_utc < ?`, retCutoff.Format("2006-01-02")); err == nil {
		impressionsDeleted, _ = res.RowsAffected()
	}
	return logsDeleted, impressionsDeleted
}

func (e *CoreEngine) discoverUpsertTarget(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if strings.TrimSpace(req.RestoreChangeID) != "" {
		return e.discoverRestoreCuration(ctx, req)
	}
	if req.RemoveCuration {
		return e.discoverRemoveCuration(ctx, req)
	}
	if strings.TrimSpace(req.RenameTo) != "" {
		return e.discoverRenameCuration(ctx, req)
	}
	if req.RootID == "" || req.RelPath == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: root_id and rel_path are required for upsert_target", memory.ErrInvalidInput)
	}

	hasCuration := HasCurationFields(req)
	// #236 (Decision 9): Any named session can curate document metadata with
	// cross-machine history tracking; only unattributed/default actors are refused.
	// Changing target promotion_policy remains a privileged governance action.
	if strings.TrimSpace(req.PromotionPolicy) != "" && !e.isCurationAuthorized(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: mutating target promotion_policy requires a configured human or guardian/maintenance actor", memory.ErrForbidden)
	}
	if hasCuration && isAdapterDefaultActor(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: curation metadata writes require an explicit non-default actor (got %q)", memory.ErrForbidden, req.Actor)
	}

	if req.KnowledgeKind != "" && !validKnowledgeKinds[strings.ToLower(strings.TrimSpace(req.KnowledgeKind))] {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid knowledge_kind %q (expected fact_sheet, ledger, design, or note)", memory.ErrInvalidInput, req.KnowledgeKind)
	}
	if req.Volatility != "" && !validVolatilities[strings.ToLower(strings.TrimSpace(req.Volatility))] {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid volatility %q (expected evergreen or stateful)", memory.ErrInvalidInput, req.Volatility)
	}
	if req.CanonicalStatus != "" && !validCanonicalStatuses[strings.ToLower(strings.TrimSpace(req.CanonicalStatus))] {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid canonical_status %q", memory.ErrInvalidInput, req.CanonicalStatus)
	}
	if req.VerifiedAt != "" {
		if _, err := normalizeRFC3339UTC(req.VerifiedAt, ""); err != nil {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid verified_at timestamp: %v", memory.ErrInvalidInput, err)
		}
	}
	if req.Role != "" && !validRoles[strings.ToLower(strings.TrimSpace(req.Role))] {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid role %q", memory.ErrInvalidInput, req.Role)
	}
	if req.PromotionPolicy != "" {
		pp := strings.ToLower(strings.TrimSpace(req.PromotionPolicy))
		if !validPolicies[pp] {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: invalid promotion_policy %q", memory.ErrInvalidInput, req.PromotionPolicy)
		}
	}

	root, err := e.getRootByID(ctx, req.RootID)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}

	relSlash := cleanRelPath(req.RelPath)
	confined, err := confinedPath(root.AbsPath, relSlash, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: target %q not found under root %q", memory.ErrNotFound, req.RelPath, root.RootID)
		}
		return memory.DiscoverResponse{}, err
	}

	meta, hashHex, err := extractFileMetadata(confined, relSlash, root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: target %q not found", memory.ErrNotFound, req.RelPath)
		}
		return memory.DiscoverResponse{}, fmt.Errorf("read target %q: %w", req.RelPath, err)
	}

	targetKey := makeTargetKey(root.RootID, relSlash)
	nowStr := e.nowRFC3339()
	curPath := e.CurationFilePath()

	var overlayEntry CurationEntry
	var beforeEntry CurationEntry
	var curationChangeID string
	var curationHistoryPending bool
	var curationHistoryWarning string
	if hasCuration {
		unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, req.Actor)
		if lerr != nil {
			return memory.DiscoverResponse{}, fmt.Errorf("acquire curation lock: %w", lerr)
		}
		ov, oerr := e.loadCurationOverlay()
		if oerr != nil {
			_ = unlock()
			return memory.DiscoverResponse{}, oerr
		}
		cur := ov.Targets[targetKey]
		beforeEntry = cloneCurationEntry(cur)
		if req.ClearRole {
			cur.Role = ""
		} else if req.Role != "" {
			cur.Role = strings.ToLower(strings.TrimSpace(req.Role))
		}
		if req.ClearScope {
			cur.Scope = ""
		} else if strings.TrimSpace(req.Scope) != "" {
			cur.Scope = strings.TrimSpace(req.Scope)
		}
		if req.ClearTitle {
			cur.Title = ""
		} else if strings.TrimSpace(req.Title) != "" {
			cur.Title = strings.TrimSpace(req.Title)
		}
		if req.ClearSummary {
			cur.Summary = ""
		} else if strings.TrimSpace(req.Summary) != "" {
			cur.Summary = strings.TrimSpace(req.Summary)
		}
		if req.KnowledgeKind != "" {
			cur.KnowledgeKind = strings.ToLower(strings.TrimSpace(req.KnowledgeKind))
		}
		if req.Volatility != "" {
			cur.Volatility = strings.ToLower(strings.TrimSpace(req.Volatility))
		}
		normCanon := strings.ToLower(strings.TrimSpace(req.CanonicalStatus))
		normSup := strings.TrimSpace(req.SupersededBy)
		// #115: Reject contradictory canonical/active + superseded_by in the same call.
		if normSup != "" && (normCanon == "canonical" || normCanon == "active") {
			_ = unlock()
			return memory.DiscoverResponse{}, fmt.Errorf("%w: cannot set both canonical_status=%q and superseded_by=%q", memory.ErrInvalidInput, normCanon, normSup)
		}
		if req.ClearCanonicalStatus {
			cur.CanonicalStatus = ""
		} else if normCanon != "" {
			cur.CanonicalStatus = normCanon
			if (cur.CanonicalStatus == "canonical" || cur.CanonicalStatus == "active") && normSup == "" {
				cur.SupersededBy = ""
			}
		}
		if req.ClearSupersededBy {
			cur.SupersededBy = ""
		} else if normSup != "" {
			if cerr := e.detectSupersededByCycle(ctx, ov, targetKey, normSup); cerr != nil {
				_ = unlock()
				return memory.DiscoverResponse{}, cerr
			}
			cur.SupersededBy = normSup
			// #115: Setting superseded_by automatically transitions active/unset -> superseded.
			if normCanon == "" && (cur.CanonicalStatus == "" || cur.CanonicalStatus == "active" || cur.CanonicalStatus == "superseded_heuristic") {
				cur.CanonicalStatus = "superseded"
			}
		}
		if req.AuthorityWeight != nil {
			clamped := clampAuthorityWeight(*req.AuthorityWeight)
			cur.AuthorityWeight = &clamped
		}
		if req.ClearEnrichedSummary {
			cur.EnrichedSummary = ""
		} else if strings.TrimSpace(req.EnrichedSummary) != "" {
			cur.EnrichedSummary = strings.TrimSpace(req.EnrichedSummary)
		}
		if req.ClearAliases {
			cur.Aliases = nil
		} else if len(req.Aliases) > 0 {
			cur.Aliases = req.Aliases
		}
		if len(req.AddAliases) > 0 {
			cur.Aliases = unionFoldedStrings(cur.Aliases, req.AddAliases)
		}
		if req.ClearTags {
			cur.Tags = nil
		} else if len(req.Tags) > 0 {
			cur.Tags = req.Tags
		}
		if req.ClearVerifiedAt {
			cur.VerifiedAt = ""
		} else if req.VerifiedAt != "" {
			normV, _ := normalizeRFC3339UTC(req.VerifiedAt, nowStr)
			cur.VerifiedAt = normV
		}
		// #114a: Stamp enriched_hash ONLY when THIS call explicitly enriches
		// (mark_enriched, enriched_summary, or aliases) — never as a side effect
		// of unrelated curation fields or previously stored summaries.
		if req.MarkEnriched || strings.TrimSpace(req.EnrichedSummary) != "" || len(req.Aliases) > 0 || len(req.AddAliases) > 0 {
			cur.EnrichedHash = hashHex
		} else if req.ClearEnrichedSummary && len(cur.Aliases) == 0 {
			cur.EnrichedHash = ""
		}
		cur.UpdatedAt = nowStr
		cur.UpdatedBy = defaultActor(req.Actor)
		ov.Targets[targetKey] = cur
		if verr := verifyLock(); verr != nil {
			_ = unlock()
			return memory.DiscoverResponse{}, fmt.Errorf("curation overlay lock lost before write: %w", verr)
		}
		overlayEntry = cur
		stagedRec, stagedBuf := e.stageCurationChange(ctx, "upsert", targetKey, "", req.Actor, &beforeEntry, &overlayEntry, nil, nil, nil, nil)
		if serr := e.saveCurationOverlay(ov); serr != nil {
			if stagedBuf {
				e.unstagePendingCurationHistory(ctx, stagedRec.ChangeID)
			}
			_ = unlock()
			return memory.DiscoverResponse{}, serr
		}
		_ = unlock()
		curationChangeID, curationHistoryPending, curationHistoryWarning = e.finalizeCurationChange(ctx, stagedRec, stagedBuf)
	} else {
		ov, oerr := e.loadCurationOverlay()
		if oerr == nil {
			overlayEntry = ov.Targets[targetKey]
		}
	}

	// #224 pt 1: Only drift-baseline-authorized actors (maintenance/human) may
	// accept an out-of-band file edit or new file into the drift baseline via
	// upsert_target (except direct non-MCP initialization of a brand-new empty root).
	isMCPUnpriv, _ := req.Options["mcp_unprivileged"].(bool)
	var existingRootTargets int
	_ = e.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets WHERE root_id = ?`, root.RootID).Scan(&existingRootTargets)
	acceptBaseline := e.canAcceptDriftBaseline(req.Actor, req) || (!isMCPUnpriv && existingRootTargets == 0 && !e.isRootFullScanned(ctx, root.RootID))
	effectiveHash := hashHex
	if !acceptBaseline {
		var prevHash string
		if e.handles.RO.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ?`, targetKey).Scan(&prevHash) == nil {
			effectiveHash = prevHash
		} else {
			effectiveHash = ""
		}
	}

	// #245: If this brand-new root has never been scanned in full and currently
	// has 0 active rows, mark it partial-only before inserting a single target so
	// recall / sync_proposals still bootstrap the rest of the root without
	// affecting pre-0.5.0 DBs that already have indexed rows.
	if !e.isRootFullScanned(ctx, root.RootID) {
		e.markRootPartialOnly(ctx, root.RootID)
	}
	rowInput := mergeTargetPrecedence(root, relSlash, meta, effectiveHash, overlayEntry, &req)
	// When curation.yaml is active (or a curation write just occurred), write the
	// exact resolved values without carrying forward stale cleared SQLite columns (#110).
	preserveCurated := curPath == "" && !hasCuration
	target, err := e.upsertTargetRowWithOpts(ctx, root, rowInput, preserveCurated)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	_ = e.recomputeSingleTargetAndFamily(ctx, root, targetKey, relSlash)

	// Re-read the target row so returned TargetSummary includes updated family/inlink/stats fields.
	if refreshed, rerr := e.getTargetByKey(ctx, targetKey); rerr == nil {
		target = refreshed
	}

	auditAfter := map[string]any{
		"target_id":        target.TargetID,
		"root_id":          target.RootID,
		"rel_path":         target.RelPath,
		"role":             target.Role,
		"scope":            target.Scope,
		"canonical_status": target.CanonicalStatus,
		"curation_write":   hasCuration,
		"curation_file":    curPath,
	}
	if hasCuration {
		auditAfter["curation_entry"] = overlayEntry
	}
	_ = e.logAudit(ctx, e.handles.RW, "target.upsert", "target", target.TargetKey, req.Actor, nil, auditAfter)
	respMeta := map[string]any{}
	if curPath != "" {
		respMeta["curation_file"] = curPath
	}
	if curationChangeID != "" {
		respMeta["change_id"] = curationChangeID
	}
	if curationHistoryPending {
		respMeta["history_pending"] = true
	}
	if curationHistoryWarning != "" {
		respMeta["history_warning"] = curationHistoryWarning
	}
	// #144: Warn when --superseded-by names no active live target.
	if hasCuration && strings.TrimSpace(req.SupersededBy) != "" {
		sb := strings.TrimSpace(req.SupersededBy)
		if succ, serr := e.getTargetByKey(ctx, sb); serr != nil || succ.Status != "active" {
			respMeta["warning"] = fmt.Sprintf("superseded_by %q does not match any active indexed target", sb)
		} else if succ.CanonicalStatus == "archived" || succ.CanonicalStatus == "superseded" {
			respMeta["warning"] = fmt.Sprintf("superseded_by %q points to a target with canonical_status=%q", sb, succ.CanonicalStatus)
		}
	}
	return memory.DiscoverResponse{
		Status:       "ok",
		IndexedCount: 1,
		Targets:      []memory.TargetSummary{target},
		Meta:         respMeta,
	}, nil
}

// discoverRemoveCuration deletes a target's curation.yaml entry WITHOUT requiring
// the target file to still exist on disk (#111). If the file still exists, it is
// re-indexed cleanly without the overlay; otherwise any DB row is marked missing.
func (e *CoreEngine) discoverRemoveCuration(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if isAdapterDefaultActor(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: remove_curation requires an explicit non-default actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	if strings.TrimSpace(req.RootID) == "" || strings.TrimSpace(req.RelPath) == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: root_id and rel_path are required for remove_curation", memory.ErrInvalidInput)
	}
	relSlash := cleanRelPath(req.RelPath)
	targetKey := makeTargetKey(strings.TrimSpace(req.RootID), relSlash)
	curPath := e.CurationFilePath()

	unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, req.Actor)
	if lerr != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("acquire curation lock: %w", lerr)
	}
	ov, oerr := e.loadCurationOverlay()
	if oerr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, oerr
	}
	beforeEntry, existedInOverlay := ov.Targets[targetKey]
	var stagedRec memory.CurationChangeRecord
	var stagedBuf bool
	if existedInOverlay {
		beforeEntry = cloneCurationEntry(beforeEntry)
		delete(ov.Targets, targetKey)
		if verr := verifyLock(); verr != nil {
			_ = unlock()
			return memory.DiscoverResponse{}, fmt.Errorf("curation overlay lock lost before write: %w", verr)
		}
		stagedRec, stagedBuf = e.stageCurationChange(ctx, "remove", targetKey, "", req.Actor, &beforeEntry, nil, nil, nil, nil, nil)
		if serr := e.saveCurationOverlay(ov); serr != nil {
			if stagedBuf {
				e.unstagePendingCurationHistory(ctx, stagedRec.ChangeID)
			}
			_ = unlock()
			return memory.DiscoverResponse{}, serr
		}
	}
	_ = unlock()
	changeID := ""
	historyPending := false
	historyWarning := ""
	if existedInOverlay {
		changeID, historyPending, historyWarning = e.finalizeCurationChange(ctx, stagedRec, stagedBuf)
	}

	// Refresh DB row if target exists on disk (preserving drift baseline for
	// unprivileged workers — #224); otherwise mark missing cleanly.
	var targets []memory.TargetSummary
	if root, rerr := e.getRootByID(ctx, strings.TrimSpace(req.RootID)); rerr == nil {
		if confined, cerr := confinedPath(root.AbsPath, relSlash, false); cerr == nil {
			if meta, hashHex, merr := extractFileMetadata(confined, relSlash, root); merr == nil {
				effHash := hashHex
				if !e.canAcceptDriftBaseline(req.Actor, req) {
					var prevHash string
					if e.handles.RO.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ?`, targetKey).Scan(&prevHash) == nil {
						effHash = prevHash
					} else {
						effHash = ""
					}
				}
				rowInput := mergeTargetPrecedence(root, relSlash, meta, effHash, CurationEntry{}, nil)
				if t, uerr := e.upsertTargetRowWithOpts(ctx, root, rowInput, false); uerr == nil {
					_ = e.recomputeSingleTargetAndFamily(ctx, root, targetKey, relSlash)
					if refreshed, gerr := e.getTargetByKey(ctx, targetKey); gerr == nil {
						t = refreshed
					}
					targets = append(targets, t)
				}
			} else {
				_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_key = ?`, e.nowRFC3339(), targetKey)
			}
		} else {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_key = ?`, e.nowRFC3339(), targetKey)
		}
	}

	_ = e.logAudit(ctx, e.handles.RW, "target.curation_remove", "target", targetKey, defaultActor(req.Actor),
		map[string]any{"existed_in_overlay": existedInOverlay, "before": beforeEntry},
		map[string]any{"removed": existedInOverlay, "curation_file": curPath, "change_id": changeID},
	)
	metaOut := map[string]any{
		"removed_key":        targetKey,
		"existed_in_overlay": existedInOverlay,
		"curation_file":      curPath,
	}
	if changeID != "" {
		metaOut["change_id"] = changeID
	}
	if historyPending {
		metaOut["history_pending"] = true
	}
	if historyWarning != "" {
		metaOut["history_warning"] = historyWarning
	}
	return memory.DiscoverResponse{
		Status:  "ok",
		Targets: targets,
		Meta:    metaOut,
	}, nil
}

// discoverRenameCuration migrates a curation.yaml entry from an old (possibly
// deleted) path to a new target_key (and rewrites superseded_by pointers, #111).
func (e *CoreEngine) discoverRenameCuration(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if isAdapterDefaultActor(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: rename_curation requires an explicit non-default actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	if strings.TrimSpace(req.RootID) == "" || strings.TrimSpace(req.RelPath) == "" || strings.TrimSpace(req.RenameTo) == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: root_id, rel_path, and rename_to are required for rename_curation", memory.ErrInvalidInput)
	}
	oldRootID := strings.TrimSpace(req.RootID)
	oldRel := cleanRelPath(req.RelPath)
	oldKey := makeTargetKey(oldRootID, oldRel)

	newRootID := oldRootID
	newRel := cleanRelPath(req.RenameTo)
	if idx := strings.Index(strings.TrimSpace(req.RenameTo), ":"); idx > 0 {
		newRootID = strings.TrimSpace(req.RenameTo[:idx])
		newRel = cleanRelPath(req.RenameTo[idx+1:])
	}
	newKey := makeTargetKey(newRootID, newRel)
	if newKey == oldKey {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: rename_to %q is identical to source %q", memory.ErrInvalidInput, newKey, oldKey)
	}
	curPath := e.CurationFilePath()

	unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, req.Actor)
	if lerr != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("acquire curation lock: %w", lerr)
	}
	ov, oerr := e.loadCurationOverlay()
	if oerr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, oerr
	}
	origEntry, ok := ov.Targets[oldKey]
	if !ok {
		_ = unlock()
		return memory.DiscoverResponse{}, fmt.Errorf("%w: curation entry %q not found in curation.yaml", memory.ErrNotFound, oldKey)
	}
	origEntry = cloneCurationEntry(origEntry)
	entry := cloneCurationEntry(origEntry)
	// #142: Refuse silently overwriting an existing curated destination unless --merge or --force is given.
	destEntry, destExists := ov.Targets[newKey]
	var destBeforePtr *CurationEntry
	if destExists {
		dc := cloneCurationEntry(destEntry)
		destBeforePtr = &dc
	}
	merged := false
	overwritten := false
	if destExists {
		if !req.Force && !req.MergeCuration {
			_ = unlock()
			return memory.DiscoverResponse{}, fmt.Errorf("%w: destination curation entry %q already exists in curation.yaml (pass --merge to keep existing destination fields or --force to overwrite)", memory.ErrConflict, newKey)
		}
		if req.MergeCuration && !req.Force {
			entry = mergeCurationEntries(destEntry, entry)
			merged = true
		} else {
			overwritten = true
		}
	}
	nowStr := e.nowRFC3339()
	entry.UpdatedAt = nowStr
	entry.UpdatedBy = defaultActor(req.Actor)
	delete(ov.Targets, oldKey)
	ov.Targets[newKey] = entry
	type rewrittenRef struct {
		key   string
		entry CurationEntry
	}
	var rewrittenList []rewrittenRef
	var affectedBefore, affectedAfter map[string]CurationEntry
	for k, v := range ov.Targets {
		if v.SupersededBy == oldKey {
			if affectedBefore == nil {
				affectedBefore = make(map[string]CurationEntry)
				affectedAfter = make(map[string]CurationEntry)
			}
			affectedBefore[k] = cloneCurationEntry(v)
			v.SupersededBy = newKey
			v.UpdatedAt = nowStr
			v.UpdatedBy = defaultActor(req.Actor)
			ov.Targets[k] = v
			affectedAfter[k] = cloneCurationEntry(v)
			rewrittenList = append(rewrittenList, rewrittenRef{key: k, entry: v})
		}
	}
	sort.Slice(rewrittenList, func(i, j int) bool { return rewrittenList[i].key < rewrittenList[j].key })
	rewrittenRefs := len(rewrittenList)
	if verr := verifyLock(); verr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, fmt.Errorf("curation overlay lock lost before write: %w", verr)
	}
	stagedRec, stagedBuf := e.stageCurationChange(ctx, "rename", oldKey, newKey, req.Actor, &origEntry, nil, destBeforePtr, &entry, affectedBefore, affectedAfter)
	if serr := e.saveCurationOverlay(ov); serr != nil {
		if stagedBuf {
			e.unstagePendingCurationHistory(ctx, stagedRec.ChangeID)
		}
		_ = unlock()
		return memory.DiscoverResponse{}, serr
	}
	_ = unlock()
	changeID, historyPending, historyWarning := e.finalizeCurationChange(ctx, stagedRec, stagedBuf)

	// Mark old DB row missing if old file is gone, rewrite DB superseded_by, and re-index new file if present.
	_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET superseded_by = ?, updated_at = ? WHERE superseded_by = ?`, newKey, nowStr, oldKey)
	if oldRoot, rerr := e.getRootByID(ctx, oldRootID); rerr == nil {
		if _, cerr := confinedPath(oldRoot.AbsPath, oldRel, false); cerr != nil {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET status = 'missing', updated_at = ? WHERE target_key = ?`, nowStr, oldKey)
		}
	}
	var targets []memory.TargetSummary
	if newRoot, rerr := e.getRootByID(ctx, newRootID); rerr == nil {
		if confined, cerr := confinedPath(newRoot.AbsPath, newRel, false); cerr == nil {
			if meta, hashHex, merr := extractFileMetadata(confined, newRel, newRoot); merr == nil {
				effHash := hashHex
				if !e.canAcceptDriftBaseline(req.Actor, req) {
					var prevHash string
					if e.handles.RO.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ?`, newKey).Scan(&prevHash) == nil {
						effHash = prevHash
					} else {
						effHash = ""
					}
				}
				rowInput := mergeTargetPrecedence(newRoot, newRel, meta, effHash, entry, nil)
				if t, uerr := e.upsertTargetRowWithOpts(ctx, newRoot, rowInput, false); uerr == nil {
					_ = e.recomputeSingleTargetAndFamily(ctx, newRoot, newKey, newRel)
					if refreshed, gerr := e.getTargetByKey(ctx, newKey); gerr == nil {
						t = refreshed
					}
					targets = append(targets, t)
				}
			}
		}
	}

	_ = e.logAudit(ctx, e.handles.RW, "target.curation_rename", "target", newKey, defaultActor(req.Actor),
		map[string]any{"old_key": oldKey, "before": origEntry},
		map[string]any{"new_key": newKey, "rewritten_superseded_by": rewrittenRefs, "merged": merged, "overwritten": overwritten, "curation_file": curPath, "curation_entry": entry, "change_id": changeID},
	)
	for _, rw := range rewrittenList {
		_ = e.logAudit(ctx, e.handles.RW, "target.curation_update", "target", rw.key, defaultActor(req.Actor),
			map[string]any{"superseded_by": oldKey},
			map[string]any{"superseded_by": newKey, "reason": "rename_curation_rewrite", "curation_file": curPath, "curation_entry": rw.entry},
		)
	}
	renameMeta := map[string]any{
		"change_id":               changeID,
		"old_key":                 oldKey,
		"new_key":                 newKey,
		"rewritten_superseded_by": rewrittenRefs,
		"merged":                  merged,
		"overwritten":             overwritten,
		"curation_file":           curPath,
	}
	if historyPending {
		renameMeta["history_pending"] = true
	}
	if historyWarning != "" {
		renameMeta["history_warning"] = historyWarning
	}
	return memory.DiscoverResponse{
		Status:       "ok",
		IndexedCount: len(targets),
		Targets:      targets,
		Meta:         renameMeta,
	}, nil
}

func mergeCurationEntries(dest, src CurationEntry) CurationEntry {
	out := dest
	if out.Role == "" {
		out.Role = src.Role
	}
	if out.Scope == "" {
		out.Scope = src.Scope
	}
	if out.Title == "" {
		out.Title = src.Title
	}
	if out.Summary == "" {
		out.Summary = src.Summary
	}
	if out.KnowledgeKind == "" {
		out.KnowledgeKind = src.KnowledgeKind
	}
	if out.Volatility == "" {
		out.Volatility = src.Volatility
	}
	if out.CanonicalStatus == "" {
		out.CanonicalStatus = src.CanonicalStatus
	}
	if out.SupersededBy == "" {
		out.SupersededBy = src.SupersededBy
	}
	if out.AuthorityWeight == nil {
		out.AuthorityWeight = src.AuthorityWeight
	}
	if out.EnrichedSummary == "" {
		out.EnrichedSummary = src.EnrichedSummary
	}
	if out.VerifiedAt == "" {
		out.VerifiedAt = src.VerifiedAt
	}
	if out.EnrichedHash == "" {
		out.EnrichedHash = src.EnrichedHash
	}
	out.Aliases = unionFoldedStrings(out.Aliases, src.Aliases)
	out.Tags = unionFoldedStrings(out.Tags, src.Tags)
	return out
}

func unionFoldedStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			t := strings.TrimSpace(s)
			if t == "" {
				continue
			}
			k := strings.ToLower(t)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}

// reindexSingleTargetWithPre refreshes one target's full indexed metadata
// (title, summary, headings, body excerpt, FTS5/trigram, and family/links).
//
// Missing/unparseable overlay handling (#176, #180, Arch P2b):
//   - When curation.yaml is missing or unparseable and pre-write bytes are
//     available, diff existing SQLite columns against a crawl of the pre-write
//     file (plus replayCurationAudit for config-dependent role/kind/volatility)
//     so genuine curation (including curated title/summary/tags) survives while
//     non-curated frontmatter edits follow the new file and never create a
//     spurious curation.yaml.
//
// Atomic hash advance (Arch P3a):
//   - Tx 1 stages updated target content while leaving content_hash at prevHash
//     (or "" for a brand-new row); tx 2 commits links, inlinks, family status,
//     AND advances content_hash atomically in one transaction. Zero compensating
//     write is needed if tx 2 fails or ctx is cancelled.
func (e *CoreEngine) reindexSingleTargetWithPre(
	ctx context.Context,
	root memory.RootEntry,
	relPath, confined string,
	preBytes []byte,
	preExisted, hasPre bool,
) error {
	meta, hashHex, merr := extractFileMetadata(confined, relPath, root)
	if merr != nil {
		return merr
	}
	targetKey := makeTargetKey(root.RootID, relPath)
	// #245: If this root has never been scanned in full yet (0 active indexed
	// rows), mark it partial-only before inserting this single target so recall
	// and sync_proposals still bootstrap the remaining pre-existing files on disk
	// without re-scanning upgraded pre-0.5.0 DBs.
	if !e.isRootFullScanned(ctx, root.RootID) {
		e.markRootPartialOnly(ctx, root.RootID)
	}

	var prevHash, prevChangedAt, prevRole, prevScope, prevTitle, prevSummary, prevTags string
	var prevKnowledgeKind, prevVolatility, prevCanonicalStatus, prevSupersededBy string
	var prevEnrichedSummary, prevAliases, prevVerifiedAt, prevEnrichedHash string
	var prevAuthWeight float64
	hasExisting := e.handles.RO.QueryRowContext(ctx, `
		SELECT content_hash, content_changed_at, role, scope, title, summary, tags_json,
		       knowledge_kind, volatility, canonical_status, superseded_by, authority_weight,
		       enriched_summary, aliases_json, verified_at, enriched_hash
		FROM knowledge_targets WHERE target_key = ?`, targetKey).Scan(
		&prevHash, &prevChangedAt, &prevRole, &prevScope, &prevTitle, &prevSummary, &prevTags,
		&prevKnowledgeKind, &prevVolatility, &prevCanonicalStatus, &prevSupersededBy, &prevAuthWeight,
		&prevEnrichedSummary, &prevAliases, &prevVerifiedAt, &prevEnrichedHash,
	) == nil

	curPath := e.CurationFilePath()
	overlayMissingOrBroken := curPath == ""
	if !overlayMissingOrBroken {
		if _, statErr := os.Stat(curPath); statErr != nil {
			overlayMissingOrBroken = true
		}
	}
	ov, oerr := e.loadCurationOverlay()
	var ovEntry CurationEntry
	preserveCurated := false
	if oerr != nil {
		overlayMissingOrBroken = true
	} else if !overlayMissingOrBroken {
		ovEntry = ov.Targets[targetKey]
	}

	if overlayMissingOrBroken {
		auditEntries, legacyAudit := e.replayCurationAudit(ctx)
		ae, hasAudit := auditEntries[targetKey]
		if hasAudit && isEmptyCurationEntry(ae) {
			hasAudit = false
		}
		isLegacy := legacyAudit[targetKey]

		// #190 & Arch P2b: Diff existing SQLite columns against pre-write bytes
		// ONLY when the existing row was actually indexed from those exact pre-write
		// bytes (prevHash == sha256(preBytes)). If the row lags two or more writes
		// behind (or frontmatter was hand-edited before apply), its history relative
		// to preBytes is unknown — merge trusted audit_events + SQLite-only enriched
		// fields and let all other columns follow the new file.
		preMatchesIndexed := hasExisting && hasPre && preExisted && prevHash != "" && strings.EqualFold(prevHash, sha256Hex(preBytes))
		switch {
		case preMatchesIndexed:
			preMeta, preHash := extractFileMetadataFromBytes(preBytes, "", relPath, root)
			preBase := mergeTargetPrecedence(root, relPath, preMeta, preHash, CurationEntry{}, nil)
			prevAliasesSlice := unmarshalStringSlice(prevAliases)
			prevTagsSlice := unmarshalStringSlice(prevTags)

			if strings.TrimSpace(prevEnrichedSummary) != "" {
				ovEntry.EnrichedSummary = strings.TrimSpace(prevEnrichedSummary)
			}
			if strings.TrimSpace(prevEnrichedHash) != "" {
				ovEntry.EnrichedHash = strings.TrimSpace(prevEnrichedHash)
			}
			if len(prevAliasesSlice) > 0 && !sameFoldedStringSet(prevAliasesSlice, preBase.Aliases) {
				ovEntry.Aliases = prevAliasesSlice
			}
			if strings.TrimSpace(prevVerifiedAt) != "" && strings.TrimSpace(prevVerifiedAt) != strings.TrimSpace(preBase.VerifiedAt) {
				ovEntry.VerifiedAt = strings.TrimSpace(prevVerifiedAt)
			}
			if isCuratedStatusDiff(relPath, prevCanonicalStatus, prevSupersededBy, preBase.CanonicalStatus, preBase.SupersededBy, ae.CanonicalStatus) {
				ovEntry.CanonicalStatus = prevCanonicalStatus
				if strings.TrimSpace(prevSupersededBy) != "" {
					ovEntry.SupersededBy = strings.TrimSpace(prevSupersededBy)
				}
			}
			if prevAuthWeight >= 0.5 && prevAuthWeight <= 2.0 && math.Abs(prevAuthWeight-preBase.AuthorityWeight) > 0.0001 {
				w := clampAuthorityWeight(prevAuthWeight)
				ovEntry.AuthorityWeight = &w
			}
			if prevScope != "" && prevScope != preBase.Scope {
				ovEntry.Scope = prevScope
			}
			if prevTitle != "" && prevTitle != preBase.Title {
				ovEntry.Title = prevTitle
			}
			if prevSummary != "" && prevSummary != preBase.Summary {
				ovEntry.Summary = prevSummary
			}
			if len(prevTagsSlice) > 0 && !sameFoldedStringSet(prevTagsSlice, preBase.Tags) {
				ovEntry.Tags = prevTagsSlice
			}
			if (isLegacy || ae.Role != "") && prevRole != "" && prevRole != preBase.Role {
				ovEntry.Role = prevRole
			}
			if (isLegacy || ae.KnowledgeKind != "") && prevKnowledgeKind != "" && prevKnowledgeKind != preBase.KnowledgeKind {
				ovEntry.KnowledgeKind = prevKnowledgeKind
			}
			if (isLegacy || ae.Volatility != "") && prevVolatility != "" && prevVolatility != preBase.Volatility {
				ovEntry.Volatility = prevVolatility
			}
		case hasAudit || hasPre:
			if hasAudit {
				ovEntry = ae
			}
			if hasExisting {
				if ovEntry.EnrichedSummary == "" && strings.TrimSpace(prevEnrichedSummary) != "" {
					ovEntry.EnrichedSummary = strings.TrimSpace(prevEnrichedSummary)
				}
				if ovEntry.EnrichedHash == "" && strings.TrimSpace(prevEnrichedHash) != "" {
					ovEntry.EnrichedHash = strings.TrimSpace(prevEnrichedHash)
				}
			}
		default:
			preserveCurated = true
		}
	}

	finalChangedAt := e.nowRFC3339()
	if hasExisting && prevHash == hashHex && prevChangedAt != "" {
		finalChangedAt = prevChangedAt
	} else if !hasExisting && meta.ModTime != "" {
		finalChangedAt = meta.ModTime
	}

	// Arch P3a: Stage row update with unadvanced content_hash (prevHash or ""),
	// then atomically advance content_hash together with links & family in tx 2.
	stagedHash := ""
	if hasExisting {
		stagedHash = prevHash
	}
	rowInput := mergeTargetPrecedence(root, relPath, meta, stagedHash, ovEntry, nil)
	if _, uerr := e.upsertTargetRowWithOpts(ctx, root, rowInput, preserveCurated); uerr != nil {
		return uerr
	}
	if rerr := e.recomputeSingleTargetAndFamilyWithHash(ctx, root, targetKey, relPath, hashHex, finalChangedAt); rerr != nil {
		return fmt.Errorf("recompute links and family for %q: %w", targetKey, rerr)
	}
	return nil
}

// reindexSingleTargetBestEffortWithPre refreshes one target after apply/revert
// without failing the already-committed file transition.
func (e *CoreEngine) reindexSingleTargetBestEffortWithPre(
	ctx context.Context,
	root memory.RootEntry,
	relPath, confined string,
	preBytes []byte,
	preExisted, hasPre bool,
) {
	_ = e.reindexSingleTargetWithPre(ctx, root, relPath, confined, preBytes, preExisted, hasPre)
}

type targetUpsertInput struct {
	RelPath         string
	FamilyKey       string
	Role            string
	Scope           string
	Title           string
	Summary         string
	EnrichedSummary string
	HeadingsText    string
	BodyExcerpt     string
	Tags            []string
	Aliases         []string
	KnowledgeKind   string
	Volatility      string
	CanonicalStatus string
	SupersededBy    string
	AuthorityWeight float64
	VerifiedAt      string
	EnrichedHash    string
	ContentHash     string
	FileModTime     string
	PromotionPolicy string
}

// mergeTargetPrecedence enforces the explicit precedence contract:
// curation.yaml overlay > explicit request / YAML frontmatter > role_rules / crawl heuristic > default.
func mergeTargetPrecedence(
	root memory.RootEntry,
	relSlash string,
	meta parsedFileMeta,
	contentHash string,
	overlay CurationEntry,
	req *memory.DiscoverRequest,
) targetUpsertInput {
	fam := computeVersionFamily(relSlash)

	// Base: crawl heuristic + role_rules + frontmatter (already merged inside extractFileMetadata).
	role := meta.Role
	if !validRoles[role] {
		role = root.DefaultRole
	}
	scope := meta.Scope
	if scope == "" {
		scope = deriveScope(root.RootID, relSlash)
	}
	title := meta.Title
	summary := meta.Summary
	tags := meta.Tags
	aliases := meta.Aliases
	knowledgeKind := meta.KnowledgeKind
	volatility := meta.Volatility
	canonicalStatus := meta.CanonicalStatus
	supersededBy := meta.SupersededBy
	authorityWeight := clampAuthorityWeight(meta.AuthorityWeight)
	verifiedAt := meta.VerifiedAt
	enrichedSummary := ""
	enrichedHash := ""
	policy := root.PromotionPolicy

	// Apply non-curation request overrides if provided (title, summary, tags, scope, role, policy).
	if req != nil {
		if req.Role != "" && validRoles[req.Role] {
			role = req.Role
		}
		if req.Scope != "" {
			scope = req.Scope
		}
		if req.Title != "" {
			title = req.Title
		}
		if req.Summary != "" {
			summary = req.Summary
		}
		if len(req.Tags) > 0 {
			tags = req.Tags
		}
		if req.PromotionPolicy != "" && validPolicies[req.PromotionPolicy] {
			policy = req.PromotionPolicy
		}
	}

	// Highest precedence: curation.yaml overlay (which also captured authorized req curation fields).
	if overlay.Role != "" && validRoles[overlay.Role] {
		role = overlay.Role
	}
	if overlay.Scope != "" {
		scope = overlay.Scope
	}
	if overlay.Title != "" {
		title = overlay.Title
	}
	if overlay.Summary != "" {
		summary = overlay.Summary
	}
	if overlay.KnowledgeKind != "" && validKnowledgeKinds[overlay.KnowledgeKind] {
		knowledgeKind = overlay.KnowledgeKind
	}
	if overlay.Volatility != "" && validVolatilities[overlay.Volatility] {
		volatility = overlay.Volatility
	}
	if overlay.CanonicalStatus != "" && validCanonicalStatuses[overlay.CanonicalStatus] {
		canonicalStatus = overlay.CanonicalStatus
	}
	if overlay.SupersededBy != "" {
		supersededBy = overlay.SupersededBy
	} else if overlay.CanonicalStatus == "canonical" || overlay.CanonicalStatus == "active" {
		supersededBy = ""
	}
	if overlay.AuthorityWeight != nil {
		authorityWeight = clampAuthorityWeight(*overlay.AuthorityWeight)
	}
	if overlay.EnrichedSummary != "" {
		enrichedSummary = overlay.EnrichedSummary
	}
	// #231: Always merge curated aliases WITH live frontmatter aliases so adding
	// or curating aliases never hides frontmatter aliases, and frontmatter edits
	// keep taking effect without copying frontmatter values into curation.yaml.
	if len(overlay.Aliases) > 0 {
		aliases = unionFoldedStrings(aliases, overlay.Aliases)
	}
	if len(overlay.Tags) > 0 {
		tags = overlay.Tags
	}
	if overlay.VerifiedAt != "" {
		verifiedAt = overlay.VerifiedAt
	}
	if overlay.EnrichedHash != "" {
		enrichedHash = overlay.EnrichedHash
	}

	// Final safety defaults (#115): standalone files default to "active" until a
	// multi-member version family is computed in recomputeLinksAndFamilies.
	if canonicalStatus == "" {
		canonicalStatus = "active"
	}
	if !validVolatilities[volatility] {
		volatility = "evergreen"
	}
	if role == "rule" {
		volatility = "evergreen"
	}

	return targetUpsertInput{
		RelPath:         relSlash,
		FamilyKey:       fam.FamilyKey,
		Role:            role,
		Scope:           scope,
		Title:           title,
		Summary:         summary,
		EnrichedSummary: enrichedSummary,
		HeadingsText:    meta.HeadingsText,
		BodyExcerpt:     meta.BodyExcerpt,
		Tags:            tags,
		Aliases:         aliases,
		KnowledgeKind:   knowledgeKind,
		Volatility:      volatility,
		CanonicalStatus: canonicalStatus,
		SupersededBy:    supersededBy,
		AuthorityWeight: authorityWeight,
		VerifiedAt:      verifiedAt,
		EnrichedHash:    enrichedHash,
		ContentHash:     contentHash,
		FileModTime:     meta.ModTime,
		PromotionPolicy: policy,
	}
}

func (e *CoreEngine) getTargetByKey(ctx context.Context, targetKey string) (memory.TargetSummary, error) {
	row := e.handles.RO.QueryRowContext(ctx, `
		SELECT `+targetSelectCols+`
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE t.target_key = ?`, targetKey)
	return scanTargetSummary(row)
}

// deleteRemovedTarget removes a target row and its links after Sidera itself
// removed the file via an applied delete proposal or the revert of an add (#216).
func (e *CoreEngine) deleteRemovedTarget(ctx context.Context, rootID, relPath string) {
	if e.handles == nil || e.handles.RW == nil {
		return
	}
	rel := cleanRelPath(relPath)
	tkey := makeTargetKey(rootID, rel)
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM knowledge_targets WHERE root_id = ? AND rel_path = ?`, rootID, rel)
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM knowledge_links WHERE src_key = ? OR dst_key = ?`, tkey, tkey)
}

// canAcceptDriftBaseline reports whether actor/request may advance the drift
// baseline for out-of-band file edits during a bare discover (#211 point 4).
// Unprivileged worker MCP calls (without --enable-resolve) NEVER accept.
func (e *CoreEngine) canAcceptDriftBaseline(actor string, req memory.DiscoverRequest) bool {
	if req.Options != nil {
		if unpriv, ok := req.Options["mcp_unprivileged"].(bool); ok && unpriv {
			return false
		}
	}
	return e.isCurationAuthorized(actor)
}

// rootHasIndexableFile returns true as soon as it finds one indexable,
// non-excluded regular file inside root (O(1) fast path for #211 bootstrap).
func (e *CoreEngine) rootHasIndexableFile(root memory.RootEntry) bool {
	info, err := os.Stat(root.AbsPath)
	if err != nil || !info.IsDir() {
		return false
	}
	exclPatterns, skipAbs := e.effectiveExclusionsForRoot(root, nil, "", false, false)
	found := false
	errStop := errors.New("found")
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
			if skipDirNames[d.Name()] || strings.HasPrefix(d.Name(), ".") || depth > 5 ||
				isPathExcluded(path, relSlash, true, exclPatterns, skipAbs) {
				return filepath.SkipDir
			}
			return nil
		}
		if depth > 5 || skipFileNames[d.Name()] || strings.HasPrefix(d.Name(), ".") ||
			isPathExcluded(path, relSlash, false, exclPatterns, skipAbs) {
			return nil
		}
		if !indexableExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Size() > maxIndexedFileBytes || !fi.Mode().IsRegular() {
			return nil
		}
		found = true
		return errStop
	})
	return found
}

const (
	rootFullScannedMetaPrefix = "root_full_scanned:"
	rootPartialOnlyMetaPrefix = "root_partial_only:"
)

// isRootFullScanned reports whether rootID has already been scanned in full
// (#224 pt 3, #245). Pre-c401a29 DBs that already hold active indexed rows for
// rootID without a root_partial_only marker are treated as already scanned in
// full (with zero DB writes, keeping read-only recall working cleanly!).
func (e *CoreEngine) isRootFullScanned(ctx context.Context, rootID string) bool {
	if e.handles == nil || e.handles.RO == nil || strings.TrimSpace(rootID) == "" {
		return false
	}
	var val string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+rootID).Scan(&val) == nil && strings.TrimSpace(val) != "" {
		return true
	}
	var partial string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, rootPartialOnlyMetaPrefix+rootID).Scan(&partial) == nil && strings.TrimSpace(partial) != "" {
		return false
	}
	var cnt int
	if e.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets WHERE root_id = ? AND status = 'active'`, rootID).Scan(&cnt) == nil && cnt > 0 {
		return true
	}
	return false
}

func (e *CoreEngine) markRootPartialOnly(ctx context.Context, rootID string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(rootID) == "" {
		return
	}
	_, _ = e.handles.RW.ExecContext(ctx, `
		INSERT INTO sidera_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		rootPartialOnlyMetaPrefix+rootID, e.nowRFC3339(),
	)
}

func (e *CoreEngine) markRootFullScanned(ctx context.Context, rootID string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(rootID) == "" {
		return
	}
	_, _ = e.handles.RW.ExecContext(ctx, `
		INSERT INTO sidera_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		rootFullScannedMetaPrefix+rootID, e.nowRFC3339(),
	)
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, rootPartialOnlyMetaPrefix+rootID)
}

func (e *CoreEngine) clearRootFullScanned(ctx context.Context, rootID string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(rootID) == "" {
		return
	}
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+rootID)
	_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, rootPartialOnlyMetaPrefix+rootID)
}

// ensureRootsIndexedForRecall guarantees that recall never silently answers 0
// results with exit 0 on a machine whose active root has never been scanned in
// full while indexable files exist on disk (#211 point 1, #224 point 3).
func (e *CoreEngine) ensureRootsIndexedForRecall(ctx context.Context) error {
	scanRoots, writeRoots, err := e.listRoots(ctx, false)
	if err != nil {
		return nil
	}
	allRoots := append(scanRoots, writeRoots...)
	for _, root := range allRoots {
		if e.isRootFullScanned(ctx, root.RootID) {
			continue
		}
		if !e.rootHasIndexableFile(root) {
			continue
		}
		if e.handles.RW == nil {
			var cnt int
			_ = e.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets WHERE root_id = ?`, root.RootID).Scan(&cnt)
			return fmt.Errorf("%w: active root %q (%s) has not been scanned in full (%d indexed target(s)) while indexable files exist on disk; run 'sidera discover --sync-proposals' or 'sidera discover' first", memory.ErrConflict, root.RootID, root.AbsPath, cnt)
		}
		if _, perr := e.discoverPresaturate(ctx, memory.DiscoverRequest{
			Mode:      "presaturate",
			RootPaths: []string{root.AbsPath},
		}); perr != nil {
			return fmt.Errorf("bootstrap recall index for root %q: %w", root.RootID, perr)
		}
	}
	return nil
}

// reconcileTargetsAfterProposalSync runs after syncProposalsFromMarkdown to:
//  1. Bootstrap any active root that has never been scanned in full while indexable files exist (#211 pt 1, #224 pt 3).
//  2. Incrementally re-index or remove targets changed, added, deleted, or reverted
//     by Sidera on other machines (O(changed targets), #211 pt 2 & #216).
func (e *CoreEngine) reconcileTargetsAfterProposalSync(ctx context.Context) (bootstrapped, synced, removed int, warnings []string) {
	if e.handles == nil || e.handles.RW == nil {
		return 0, 0, 0, nil
	}

	// 1. Bootstrap any active root not yet scanned in full with indexable files on disk.
	scanRoots, writeRoots, err := e.listRoots(ctx, false)
	if err == nil {
		for _, root := range append(scanRoots, writeRoots...) {
			if e.isRootFullScanned(ctx, root.RootID) {
				continue
			}
			if !e.rootHasIndexableFile(root) {
				continue
			}
			if _, perr := e.discoverPresaturate(ctx, memory.DiscoverRequest{
				Mode:      "presaturate",
				RootPaths: []string{root.AbsPath},
			}); perr != nil {
				warnings = append(warnings, fmt.Sprintf("bootstrap index for root %q failed: %v", root.RootID, perr))
			} else {
				bootstrapped++
			}
		}
	}

	// 2. Reconcile targets touched by applied/reverted file proposals against disk.
	//    #222: Order operations by exact nanosecond resolved/applied/reverted
	//    timestamp + monotonic op_id so stacks of applies & reverts and same-second
	//    writes always converge to the true latest operation on every machine.
	rows, qerr := e.handles.RO.QueryContext(ctx, `
		SELECT p.proposal_id, p.status, p.change_kind, COALESCE(p.resolved_at, ''), p.payload_json,
		       fs.root_id, fs.rel_path, fs.existed, fs.pre_sha, fs.post_sha, fs.pre_content, fs.created_at
		FROM file_snapshots fs
		JOIN proposals p ON p.proposal_id = fs.proposal_id
		WHERE p.status IN ('applied', 'reverted')
		  AND p.kind IN ('file_patch', 'promote_to_target')
		  AND (p.snapshot_id = '' OR fs.snapshot_id = p.snapshot_id)`)
	if qerr != nil {
		return bootstrapped, synced, removed, warnings
	}
	type latestOp struct {
		propID     string
		status     string
		changeKind string
		rootID     string
		relPath    string
		existed    bool
		preSHA     string
		postSHA    string
		preContent []byte
		opSeq      int64
		orderNS    int64
		opID       string
	}
	latestByTarget := make(map[string]latestOp)
	var targetKeys []string
	for rows.Next() {
		var op latestOp
		var resolvedAt, payloadJSON, snapCreated string
		var existedInt int
		if rows.Scan(&op.propID, &op.status, &op.changeKind, &resolvedAt, &payloadJSON, &op.rootID, &op.relPath, &existedInt, &op.preSHA, &op.postSHA, &op.preContent, &snapCreated) != nil {
			continue
		}
		op.relPath = cleanRelPath(op.relPath)
		op.existed = existedInt == 1
		pm := unmarshalMap(payloadJSON)
		op.opSeq, op.orderNS, op.opID, _ = proposalOpOrderKey(op.status, resolvedAt, snapCreated, pm, op.propID)
		key := makeTargetKey(op.rootID, op.relPath)
		cur, exists := latestByTarget[key]
		if !exists {
			latestByTarget[key] = op
			targetKeys = append(targetKeys, key)
		} else if opOrderAfter(op.opSeq, op.orderNS, op.opID, op.propID, cur.opSeq, cur.orderNS, cur.opID, cur.propID) {
			latestByTarget[key] = op
		}
	}
	rows.Close()
	sort.Strings(targetKeys)
	ops := make([]latestOp, 0, len(targetKeys))
	for _, k := range targetKeys {
		ops = append(ops, latestByTarget[k])
	}

	rootCache := make(map[string]*memory.RootEntry)
	for _, op := range ops {
		root, ok := rootCache[op.rootID]
		if !ok {
			if r, rerr := e.getRootByID(ctx, op.rootID); rerr == nil && r.Status == "active" {
				rc := r
				root = &rc
			}
			rootCache[op.rootID] = root
		}
		if root == nil {
			continue
		}
		// Skip non-indexable extensions or excluded paths.
		if !indexableExts[strings.ToLower(filepath.Ext(op.relPath))] {
			continue
		}

		var curHash, curStatus string
		hasTarget := e.handles.RO.QueryRowContext(ctx,
			`SELECT content_hash, status FROM knowledge_targets WHERE root_id = ? AND rel_path = ?`,
			op.rootID, op.relPath,
		).Scan(&curHash, &curStatus) == nil

		shouldExist := (op.status == "applied" && op.changeKind != "delete") ||
			(op.status == "reverted" && op.existed)

		if shouldExist {
			expectedSHA := op.postSHA
			if op.status == "reverted" {
				expectedSHA = op.preSHA
			}
			if expectedSHA == "" {
				continue
			}
			if hasTarget && curStatus == "active" && strings.EqualFold(curHash, expectedSHA) {
				continue // Already up to date (zero disk I/O!)
			}
			confined, cerr := confinedPath(root.AbsPath, op.relPath, false)
			if cerr != nil {
				continue
			}
			diskBytes, rerr := os.ReadFile(confined)
			if rerr != nil {
				continue
			}
			if !strings.EqualFold(sha256Hex(diskBytes), expectedSHA) {
				// Disk has an out-of-band edit on top; NEVER overwrite baseline!
				continue
			}
			if rerr := e.reindexSingleTargetWithPre(ctx, *root, op.relPath, confined, op.preContent, op.existed, true); rerr != nil {
				warnings = append(warnings, fmt.Sprintf("reconcile target %s:%s from proposal %q failed: %v", op.rootID, op.relPath, op.propID, rerr))
				continue
			}
			synced++
		} else {
			// Applied delete or reverted add: file was removed by Sidera (#216).
			if !hasTarget {
				continue // Already removed
			}
			fullPath := filepath.Join(root.AbsPath, filepath.FromSlash(op.relPath))
			if _, serr := os.Stat(fullPath); errors.Is(serr, os.ErrNotExist) {
				e.deleteRemovedTarget(ctx, op.rootID, op.relPath)
				removed++
			}
		}
	}

	return bootstrapped, synced, removed, warnings
}

func (e *CoreEngine) upsertTargetRowWithOpts(
	ctx context.Context,
	root memory.RootEntry,
	in targetUpsertInput,
	preserveCurated bool,
) (memory.TargetSummary, error) {
	t, _, err := e.upsertTargetRowWithBaseline(ctx, root, in, preserveCurated, true)
	return t, err
}

func (e *CoreEngine) upsertTargetRowWithBaseline(
	ctx context.Context,
	root memory.RootEntry,
	in targetUpsertInput,
	preserveCurated bool,
	acceptBaseline bool,
) (memory.TargetSummary, bool, error) {
	nowStr := e.nowRFC3339()
	relSlash := cleanRelPath(in.RelPath)
	targetKey := makeTargetKey(root.RootID, relSlash)
	targetID := deterministicTargetID(targetKey)

	// Track content_changed_at accurately (Opus P1 #10): preserve prior timestamp
	// when content_hash is unchanged. ONLY carry forward prior SQLite curation
	// columns when preserveCurated is true (in-memory DB without curation.yaml,
	// or temporarily unparseable curation.yaml during apply/revert — #110, #112, #143).
	var prevHash, prevChangedAt, prevRole, prevScope, prevTitle, prevSummary, prevTags string
	var prevKnowledgeKind, prevVolatility, prevCanonicalStatus, prevSupersededBy string
	var prevEnrichedSummary, prevAliases, prevVerifiedAt, prevEnrichedHash string
	var prevAuthWeight float64
	hasExisting := e.handles.RO.QueryRowContext(ctx, `
		SELECT content_hash, content_changed_at, role, scope, title, summary, tags_json,
		       knowledge_kind, volatility, canonical_status, superseded_by, authority_weight,
		       enriched_summary, aliases_json, verified_at, enriched_hash
		FROM knowledge_targets WHERE target_key = ?`, targetKey).Scan(
		&prevHash, &prevChangedAt, &prevRole, &prevScope, &prevTitle, &prevSummary, &prevTags,
		&prevKnowledgeKind, &prevVolatility, &prevCanonicalStatus, &prevSupersededBy, &prevAuthWeight,
		&prevEnrichedSummary, &prevAliases, &prevVerifiedAt, &prevEnrichedHash,
	) == nil

	diskHash := in.ContentHash
	storedHash := diskHash
	unaccepted := false
	if !acceptBaseline {
		if hasExisting {
			if prevHash != diskHash {
				// Keep accepted baseline hash untouched (or "" if previously untracked)
				// while still refreshing recall index fields!
				storedHash = prevHash
				unaccepted = true
			}
		} else {
			// Brand-new file outside Sidera on an already-indexed root: make it
			// recallable immediately, but mark baseline unaccepted (content_hash = '').
			storedHash = ""
			unaccepted = true
		}
	}

	contentChangedAt := nowStr
	if hasExisting && prevHash == diskHash && prevChangedAt != "" {
		contentChangedAt = prevChangedAt
	} else if !hasExisting && in.FileModTime != "" {
		// #126: On first index / rebuild, initialize content_changed_at from the
		// file's filesystem mtime so stale_stateful_targets remains accurate!
		contentChangedAt = in.FileModTime
	}
	if preserveCurated && hasExisting {
		// #224 pt 2(b): An unaccepted row (prevHash == "") must NEVER pin its first
		// title, summary, or tags across subsequent file edits or acceptance.
		fileChanged := prevHash == "" || prevHash != diskHash
		if in.EnrichedSummary == "" && prevEnrichedSummary != "" {
			in.EnrichedSummary = prevEnrichedSummary
		}
		if len(in.Aliases) == 0 && prevAliases != "" && prevAliases != "[]" {
			in.Aliases = unmarshalStringSlice(prevAliases)
		}
		if in.VerifiedAt == "" && prevVerifiedAt != "" {
			in.VerifiedAt = prevVerifiedAt
		}
		if in.EnrichedHash == "" && prevEnrichedHash != "" {
			in.EnrichedHash = prevEnrichedHash
		}
		// #143a + #158b + #176: Preserve curated columns when curation.yaml is
		// temporarily unavailable, missing, or unparseable, while letting file-body
		// fields (title, summary, tags) refresh whenever content_hash changed.
		if prevRole != "" && validRoles[prevRole] {
			in.Role = prevRole
		}
		if prevScope != "" {
			in.Scope = prevScope
		}
		if !fileChanged {
			if prevTitle != "" {
				in.Title = prevTitle
			}
			if prevSummary != "" {
				in.Summary = prevSummary
			}
			if prevTags != "" && prevTags != "[]" {
				in.Tags = unmarshalStringSlice(prevTags)
			}
		}
		if prevKnowledgeKind != "" && validKnowledgeKinds[prevKnowledgeKind] {
			in.KnowledgeKind = prevKnowledgeKind
		}
		if prevVolatility != "" && validVolatilities[prevVolatility] {
			in.Volatility = prevVolatility
		}
		if prevCanonicalStatus != "" && validCanonicalStatuses[prevCanonicalStatus] {
			in.CanonicalStatus = prevCanonicalStatus
		}
		if prevSupersededBy != "" {
			in.SupersededBy = prevSupersededBy
		}
		if prevAuthWeight >= 0.5 && prevAuthWeight <= 2.0 {
			in.AuthorityWeight = prevAuthWeight
		}
	}

	_, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO knowledge_targets (
			target_id, target_key, root_id, rel_path, family_key, parent_skill_key,
			role, scope, title, summary, enriched_summary, headings_text, body_excerpt,
			tags_json, aliases_json, knowledge_kind, volatility, canonical_status, superseded_by,
			authority_weight, verified_at, enriched_hash, content_hash, content_changed_at,
			inlink_count, promotion_policy, status, last_indexed_at, updated_at
		) VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'active', ?, ?)
		ON CONFLICT(root_id, rel_path) DO UPDATE SET
			target_id = excluded.target_id,
			target_key = excluded.target_key,
			family_key = excluded.family_key,
			role = excluded.role,
			scope = excluded.scope,
			title = excluded.title,
			summary = excluded.summary,
			enriched_summary = excluded.enriched_summary,
			headings_text = excluded.headings_text,
			body_excerpt = excluded.body_excerpt,
			tags_json = excluded.tags_json,
			aliases_json = excluded.aliases_json,
			knowledge_kind = excluded.knowledge_kind,
			volatility = excluded.volatility,
			canonical_status = excluded.canonical_status,
			superseded_by = excluded.superseded_by,
			authority_weight = excluded.authority_weight,
			verified_at = excluded.verified_at,
			enriched_hash = excluded.enriched_hash,
			content_hash = excluded.content_hash,
			content_changed_at = excluded.content_changed_at,
			promotion_policy = excluded.promotion_policy,
			status = 'active',
			last_indexed_at = excluded.last_indexed_at,
			updated_at = excluded.updated_at`,
		targetID, targetKey, root.RootID, relSlash, in.FamilyKey,
		in.Role, in.Scope, in.Title, in.Summary, in.EnrichedSummary, in.HeadingsText, in.BodyExcerpt,
		marshalJSONString(in.Tags, "[]"), marshalJSONString(in.Aliases, "[]"),
		in.KnowledgeKind, in.Volatility, in.CanonicalStatus, in.SupersededBy,
		clampAuthorityWeight(in.AuthorityWeight), in.VerifiedAt, in.EnrichedHash,
		storedHash, contentChangedAt, in.PromotionPolicy, nowStr, nowStr,
	)
	if err != nil {
		return memory.TargetSummary{}, false, fmt.Errorf("upsert knowledge_target: %w", err)
	}

	// #120 + #224 pt 2(d): When target file content changes (including accepting
	// a previously unaccepted file whose prevHash == "") and is accepted into the
	// baseline, auto-clear prior misleading feedback tied to the previous version.
	if acceptBaseline && hasExisting && prevHash != diskHash {
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE target_stats SET negative_count = 0 WHERE target_key = ?`, targetKey)
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE target_feedback_events SET cleared_at = ? WHERE target_key = ? AND signal = 'misleading' AND cleared_at = ''`, nowStr, targetKey)
	}

	return memory.TargetSummary{
		TargetID:         targetID,
		TargetKey:        targetKey,
		RootID:           root.RootID,
		RelPath:          relSlash,
		AbsPath:          filepath.Join(root.AbsPath, relSlash),
		FamilyKey:        in.FamilyKey,
		Role:             in.Role,
		Scope:            in.Scope,
		Title:            in.Title,
		Summary:          in.Summary,
		EnrichedSummary:  in.EnrichedSummary,
		Tags:             in.Tags,
		Aliases:          in.Aliases,
		KnowledgeKind:    in.KnowledgeKind,
		Volatility:       in.Volatility,
		CanonicalStatus:  in.CanonicalStatus,
		SupersededBy:     in.SupersededBy,
		AuthorityWeight:  clampAuthorityWeight(in.AuthorityWeight),
		VerifiedAt:       in.VerifiedAt,
		EnrichedHash:     in.EnrichedHash,
		ContentHash:      storedHash,
		ContentChangedAt: contentChangedAt,
		PromotionPolicy:  in.PromotionPolicy,
		Status:           "active",
		LastIndexedAt:    nowStr,
		UpdatedAt:        nowStr,
	}, unaccepted, nil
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
	// #46 + #90: Unfiltered check requires empty root_id, empty scope, IncludeUntracked=true,
	// AND zero extra --exclude/--ignore globs so excluded checks set partial:true and never
	// overwrite the configured full proposal_store.manifest_path.
	isUnfiltered := strings.TrimSpace(req.RootID) == "" && strings.TrimSpace(req.Scope) == "" && req.IncludeUntracked && len(req.IgnoreGlobs) == 0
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
		// #228: If manifest.json lies inside proposal_store.dir, verify store
		// availability before writing so an outage never recreates the store dir.
		if serr := e.checkPathUnderStoreAvailable(ctx, exp); serr != nil {
			return memory.DiscoverResponse{}, serr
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
// to exclude during presaturate, check_drift, or write checks.
// Always excludes Sidera's generated state files (proposal_store, manifest_path,
// curation.yaml, memory.db*, .sidera-tmp-*). When forWrite is true, ALSO walls
// writes to memory.yaml and (when blockPolicyFile is true) root.PolicyFile;
// when forWrite is false (#141), memory.yaml and policy_file remain visible to
// crawl, recall (e.g. Markdown policy prose), and check_drift!
func (e *CoreEngine) effectiveExclusionsForRoot(root memory.RootEntry, extraGlobs []string, extraManifest string, forWrite bool, blockPolicyFile bool) (patterns []string, skipAbs []string) {
	patterns = append(patterns, cleanExcludeList(root.ExcludePaths)...)
	patterns = append(patterns, cleanExcludeList(extraGlobs)...)

	addSkip := func(raw string) {
		if p := resolveAbsForExclusion(raw); p != "" {
			skipAbs = append(skipAbs, p)
		}
	}

	if base, _, _, enabled, err := e.resolveProposalStoreDirs(""); err == nil && enabled && base != "" {
		addSkip(base)
	}
	if mp := strings.TrimSpace(e.cfg.ProposalStore.ManifestPath); mp != "" {
		addSkip(mp)
	}
	if mp := strings.TrimSpace(extraManifest); mp != "" {
		addSkip(mp)
	}
	if curPath, err := e.curationFilePath(); err == nil && curPath != "" {
		addSkip(curPath)
	}
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		addSkip(e.handles.Path)
		addSkip(e.handles.Path + "-wal")
		addSkip(e.handles.Path + "-shm")
		addSkip(e.handles.Path + ".lock")
		addSkip(e.handles.Path + ".migrate.lock")
	}
	if forWrite {
		if lf := strings.TrimSpace(e.cfg.LoadedFrom); lf != "" {
			addSkip(lf)
		}
		if blockPolicyFile && strings.TrimSpace(root.PolicyFile) != "" {
			pf := strings.TrimSpace(root.PolicyFile)
			if filepath.IsAbs(pf) || strings.HasPrefix(pf, "~/") {
				addSkip(pf)
			} else if root.AbsPath != "" {
				addSkip(filepath.Join(root.AbsPath, pf))
			}
		}
	}
	return patterns, skipAbs
}

// checkRootWriteExclusion enforces P0-a + symlink escape defense: refuses writes
// if EITHER lexicalRel or symlink-resolved resolvedRel is excluded by
// root.ExcludePaths or points to Sidera's own control plane (DB files,
// memory.yaml, curation.yaml, proposal_store, and optionally policy_file).
// When rejectSymlink is true (enforced on guardian roots), ANY symlink component
// along the path (dir symlink, file symlink, or dangling leaf symlink) is hard-refused.
func (e *CoreEngine) checkRootWriteExclusion(root memory.RootEntry, lexicalRel, resolvedRel, confinedAbs string, hasSymlink, blockPolicyFile, rejectSymlink bool) error {
	lexSlash := cleanRelPath(lexicalRel)
	resSlash := cleanRelPath(resolvedRel)
	if resSlash == "" || resSlash == "." {
		resSlash = lexSlash
	}
	if rejectSymlink && (hasSymlink || lexSlash != resSlash) {
		return fmt.Errorf("refusing write through symlink path %q (resolves to %q) under root %q", lexSlash, resSlash, root.RootID)
	}

	patterns, skipAbs := e.effectiveExclusionsForRoot(root, nil, "", true, blockPolicyFile)

	addSkip := func(p string) {
		if abs := resolveAbsForExclusion(p); abs != "" {
			skipAbs = append(skipAbs, abs)
		}
	}
	if e.handles != nil && e.handles.Path != "" {
		addSkip(e.handles.Path)
		addSkip(e.handles.Path + "-wal")
		addSkip(e.handles.Path + "-shm")
		addSkip(e.handles.Path + ".lock")
	}
	if e.cfg.LoadedFrom != "" {
		addSkip(e.cfg.LoadedFrom)
	}
	if curPath, err := e.curationFilePath(); err == nil && curPath != "" {
		addSkip(curPath)
	}
	if blockPolicyFile && strings.TrimSpace(root.PolicyFile) != "" {
		if filepath.IsAbs(root.PolicyFile) || strings.HasPrefix(root.PolicyFile, "~/") {
			if exp, err := config.ExpandPath(root.PolicyFile); err == nil {
				addSkip(exp)
			}
		} else {
			addSkip(filepath.Join(root.AbsPath, root.PolicyFile))
		}
	}

	if isPathExcluded(confinedAbs, lexSlash, false, patterns, skipAbs) ||
		isPathExcluded(confinedAbs, resSlash, false, patterns, skipAbs) {
		return fmt.Errorf("refusing write to excluded or Sidera-internal path %q (resolved %q) under root %q", lexSlash, resSlash, root.RootID)
	}
	return nil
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
	matchPatterns := func(rel string, dir bool) bool {
		bn := filepath.Base(rel)
		for _, pat := range patterns {
			if pat == "" {
				continue
			}
			if rel == pat || strings.HasPrefix(rel, pat+"/") {
				return true
			}
			if matchGlob(pat, rel) || matchGlob(pat, bn) {
				return true
			}
			if dir && strings.HasSuffix(pat, "/**") {
				dirPat := strings.TrimSuffix(pat, "/**")
				if dirPat != "" && (rel == dirPat || matchGlob(dirPat, rel)) {
					return true
				}
			}
		}
		return false
	}
	if matchPatterns(cleanRel, isDir) {
		return true
	}
	// #104d: Test every ancestor directory prefix so patterns like "projects/*"
	// wall writes to files nested below excluded subdirectories (e.g. projects/x/a.md).
	if strings.Contains(cleanRel, "/") {
		parts := strings.Split(cleanRel, "/")
		for i := 1; i < len(parts); i++ {
			anc := strings.Join(parts[:i], "/")
			if matchPatterns(anc, true) {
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
		// #211 point 4 + #224 point 2(c): Rows with empty content_hash were indexed
		// for recall by an unprivileged worker discover without being accepted into
		// the drift baseline. Leave them out of trackedSet so check_drift --untracked
		// still reports them while on disk; if the file is already gone from disk
		// and markMissing is true, delete the orphan row so it leaves recall & index!
		if r.hash == "" {
			if markMissing && e.handles.RW != nil {
				if confined, cerr := confinedPath(r.rootAbs, r.relPath, false); cerr != nil {
					if errors.Is(cerr, os.ErrNotExist) {
						e.deleteRemovedTarget(ctx, r.rootID, r.relPath)
					}
				} else if _, serr := os.Stat(confined); errors.Is(serr, os.ErrNotExist) {
					e.deleteRemovedTarget(ctx, r.rootID, r.relPath)
				}
			}
			continue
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
		}, ignoreGlobs, manifestOut, false, false)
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
			var appliedPreContent []byte
			var appliedPreExisted int
			snapErr := e.handles.RO.QueryRowContext(ctx, `
				SELECT fs.proposal_id, fs.post_sha, fs.pre_content, fs.existed
				FROM file_snapshots fs
				JOIN proposals p ON p.proposal_id = fs.proposal_id
				WHERE fs.root_id = ? AND fs.rel_path = ? AND p.status = 'applied'
				  AND (p.snapshot_id = '' OR fs.snapshot_id = p.snapshot_id)
				ORDER BY fs.created_at DESC LIMIT 1`,
				t.rootID, cleanRelPath(t.relPath),
			).Scan(&appliedPropID, &appliedPostSHA, &appliedPreContent, &appliedPreExisted)
			if snapErr == nil && appliedPostSHA != "" && appliedPostSHA == newHash {
				if markMissing {
					// P2b + #180: Refresh the FULL search index using the snapshot's
					// pre_content to separate curated columns from frontmatter changes;
					// content_hash advances atomically with link/family recompute (Arch P3a).
					var reindexErr error
					if root, rerr := e.getRootByID(ctx, t.rootID); rerr != nil {
						reindexErr = rerr
					} else {
						reindexErr = e.reindexSingleTargetWithPre(ctx, root, t.relPath, confined, appliedPreContent, appliedPreExisted == 1, true)
					}
					if reindexErr != nil {
						drift = append(drift, memory.DriftItem{
							TargetID:   t.targetID,
							RootID:     t.rootID,
							RelPath:    t.relPath,
							Kind:       "modified",
							OldHash:    t.hash,
							NewHash:    newHash,
							ProposalID: appliedPropID,
							Error:      fmt.Sprintf("applied_elsewhere reindex failed: %v", reindexErr),
						})
						manifest = append(manifest, manifestEntry{
							RootID: t.rootID, RelPath: t.relPath, SHA256: t.hash, Role: t.role, Scope: t.scope, Status: "modified",
						})
						continue
					}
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
			exclPatterns, skipAbs := e.effectiveExclusionsForRoot(root, ignoreGlobs, manifestOut, false, false)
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
		return memory.DiscoverResponse{}, fmt.Errorf("%w: source spec is required for register_source", memory.ErrInvalidInput)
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
		return fmt.Errorf("%w: source_id is required", memory.ErrInvalidInput)
	}
	if strings.TrimSpace(s.Scope) == "" {
		return fmt.Errorf("%w: scope is required", memory.ErrInvalidInput)
	}
	if s.Kind == "" {
		s.Kind = "custom"
	}
	if !validSourceKind[s.Kind] {
		return fmt.Errorf("%w: invalid source kind %q", memory.ErrInvalidInput, s.Kind)
	}
	if s.Provider == "" {
		s.Provider = "agent"
	}
	if strings.TrimSpace(s.Location) == "" {
		return fmt.Errorf("%w: location is required", memory.ErrInvalidInput)
	}
	if strings.TrimSpace(s.Description) == "" {
		return fmt.Errorf("%w: description is required", memory.ErrInvalidInput)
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
	targetReal, _, _, err := confinedPathWithRel(rootAbs, relPath, allowMissing)
	return targetReal, err
}

// confinedPathWithRel verifies that relPath stays inside rootAbs after resolving
// symlinks AND returns (targetReal, resolvedRel, hasSymlink). It inspects every
// path component with Lstat so dir symlinks, file symlinks, and dangling leaf
// symlinks are all detected even when they point inside the same root.
func confinedPathWithRel(rootAbs, relPath string, allowMissing bool) (string, string, bool, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", "", false, fmt.Errorf("empty rel_path")
	}
	if filepath.IsAbs(relPath) {
		return "", "", false, fmt.Errorf("rel_path %q must be relative", relPath)
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", "", false, fmt.Errorf("path traversal rejected: %q", relPath)
	}

	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			rootReal = filepath.Clean(rootAbs)
		} else {
			return "", "", false, fmt.Errorf("resolve root %q: %w", rootAbs, err)
		}
	}
	rootReal = filepath.Clean(rootReal)

	// Walk each component from rootReal downward with Lstat to detect ANY symlink
	// component (including dangling leaf symlinks).
	hasSymlink := false
	walkCur := rootReal
	for _, seg := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if seg == "" || seg == "." {
			continue
		}
		walkCur = filepath.Join(walkCur, seg)
		fi, lerr := os.Lstat(walkCur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				break
			}
			return "", "", false, fmt.Errorf("lstat %q: %w", walkCur, lerr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hasSymlink = true
			break
		}
	}

	joined := filepath.Join(rootReal, cleaned)

	targetReal, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if !allowMissing || !errors.Is(err, os.ErrNotExist) {
			return "", "", hasSymlink, err
		}
		// If the leaf itself is a dangling symlink, resolve its link target cleanly
		// so resolvedRel reflects the real destination (and catches cross-tier escapes).
		if fi, lerr := os.Lstat(joined); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			hasSymlink = true
			if linkDest, rerr := os.Readlink(joined); rerr == nil {
				if !filepath.IsAbs(linkDest) {
					linkDest = filepath.Join(filepath.Dir(joined), linkDest)
				}
				linkDest = filepath.Clean(linkDest)
				if realDest, eerr := resolveDeepestExisting(linkDest); eerr == nil {
					targetReal = realDest
				} else {
					targetReal = linkDest
				}
			}
		}
		if targetReal == "" {
			resolved, rerr := resolveDeepestExisting(joined)
			if rerr != nil {
				return "", "", hasSymlink, fmt.Errorf("cannot resolve ancestor for %q: %w", relPath, rerr)
			}
			targetReal = resolved
		}
	}

	relCheck, err := filepath.Rel(rootReal, targetReal)
	if err != nil {
		return "", "", hasSymlink, fmt.Errorf("path confinement check failed: %w", err)
	}
	if relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", "", hasSymlink, fmt.Errorf("path %q escapes root %q via symlink or traversal", relPath, rootAbs)
	}
	resolvedRel := cleanRelPath(relCheck)
	if resolvedRel != cleanRelPath(cleaned) {
		hasSymlink = true
	}
	return targetReal, resolvedRel, hasSymlink, nil
}

func resolveDeepestExisting(joined string) (string, error) {
	cur := filepath.Dir(joined)
	tail := []string{filepath.Base(joined)}
	for {
		if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
			parts := append([]string{resolved}, reverseStrings(tail)...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot resolve ancestor")
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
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
	Title           string
	Summary         string
	HeadingsText    string
	BodyExcerpt     string
	Tags            []string
	Aliases         []string
	Role            string
	Scope           string
	KnowledgeKind   string
	Volatility      string
	CanonicalStatus string
	SupersededBy    string
	AuthorityWeight float64
	VerifiedAt      string
	ModTime         string
	Snippet         string
	Unresolved      bool
}

func extractFileMetadata(absPath, relPath string, root memory.RootEntry) (parsedFileMeta, string, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return parsedFileMeta{}, "", err
	}
	modTime := ""
	if fi, serr := os.Stat(absPath); serr == nil {
		modTime = fi.ModTime().UTC().Format(time.RFC3339)
	}
	meta, hashHex := extractFileMetadataFromBytes(data, modTime, relPath, root)
	return meta, hashHex, nil
}

func extractFileMetadataFromBytes(data []byte, modTime, relPath string, root memory.RootEntry) (parsedFileMeta, string) {
	hashHex := sha256Hex(data)
	relSlash := cleanRelPath(relPath)

	// 1. Base role & defaults from per-root role_rules (first-match-wins), then generic fallback.
	role := inferGenericRole(relSlash, root.DefaultRole)
	ruleVolatility := ""
	ruleKind := ""
	if rr, ok := matchRoleRule(relSlash, root.RoleRules); ok {
		if validRoles[strings.ToLower(strings.TrimSpace(rr.Role))] {
			role = strings.ToLower(strings.TrimSpace(rr.Role))
		}
		if validVolatilities[strings.ToLower(strings.TrimSpace(rr.Volatility))] {
			ruleVolatility = strings.ToLower(strings.TrimSpace(rr.Volatility))
		}
		if validKnowledgeKinds[strings.ToLower(strings.TrimSpace(rr.KnowledgeKind))] {
			ruleKind = strings.ToLower(strings.TrimSpace(rr.KnowledgeKind))
		}
	}

	crawlKind, crawlVol := inferCrawlDefaults(relSlash, role)
	if ruleKind != "" {
		crawlKind = ruleKind
	}
	if ruleVolatility != "" {
		crawlVol = ruleVolatility
	}

	meta := parsedFileMeta{
		Role:            role,
		KnowledgeKind:   crawlKind,
		Volatility:      crawlVol,
		ModTime:         modTime,
		AuthorityWeight: 1.0,
	}

	body := string(data)
	hasFrontmatterSummary := false

	// 2. Frontmatter overrides role_rules and crawl defaults.
	if strings.HasPrefix(body, "---\n") || strings.HasPrefix(body, "---\r\n") {
		rest := strings.TrimPrefix(body, "---\r\n")
		rest = strings.TrimPrefix(rest, "---\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fmRaw := rest[:idx]
			body = rest[idx+4:]
			var fm struct {
				Title           string   `yaml:"title"`
				Name            string   `yaml:"name"`
				Description     string   `yaml:"description"`
				Summary         string   `yaml:"summary"`
				Role            string   `yaml:"role"`
				Scope           string   `yaml:"scope"`
				Tags            []string `yaml:"tags"`
				Aliases         []string `yaml:"aliases"`
				KnowledgeKind   string   `yaml:"knowledge_kind"`
				Volatility      string   `yaml:"volatility"`
				CanonicalStatus string   `yaml:"canonical_status"`
				Status          string   `yaml:"status"`
				SupersededBy    string   `yaml:"superseded_by"`
				AuthorityWeight *float64 `yaml:"authority_weight"`
				VerifiedAt      string   `yaml:"verified_at"`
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
				meta.Aliases = fm.Aliases
				if k := strings.ToLower(strings.TrimSpace(fm.KnowledgeKind)); k != "" && validKnowledgeKinds[k] {
					meta.KnowledgeKind = k
				}
				if v := strings.ToLower(strings.TrimSpace(fm.Volatility)); v != "" && validVolatilities[v] {
					meta.Volatility = v
				}
				cs := strings.ToLower(strings.TrimSpace(fm.CanonicalStatus))
				if cs == "" {
					st := strings.ToLower(strings.TrimSpace(fm.Status))
					if st == "canonical" || st == "draft" || st == "superseded" || st == "archived" {
						cs = st
					}
				}
				if cs != "" && validCanonicalStatuses[cs] {
					meta.CanonicalStatus = cs
				}
				if strings.TrimSpace(fm.SupersededBy) != "" {
					meta.SupersededBy = strings.TrimSpace(fm.SupersededBy)
				}
				if fm.AuthorityWeight != nil {
					meta.AuthorityWeight = clampAuthorityWeight(*fm.AuthorityWeight)
				}
				if strings.TrimSpace(fm.VerifiedAt) != "" {
					if normV, verr := normalizeRFC3339UTC(fm.VerifiedAt, ""); verr == nil {
						meta.VerifiedAt = normV
					}
				}
			}
		}
	}

	// 3. Scan full body for Title, all Markdown headings (H1-H4), preview snippet, and cleaned body excerpt.
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), maxIndexedFileBytes)
	var previewLines []string
	var headings []string
	var bodyBuf strings.Builder
	inCodeFence := false
	bodyRunes := 0

	for sc.Scan() {
		rawLine := sc.Text()
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "```") {
			inCodeFence = !inCodeFence
			continue
		}
		if !inCodeFence && strings.HasPrefix(line, "#") {
			hText := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if hText != "" {
				if meta.Title == "" {
					meta.Title = hText
				}
				headings = append(headings, hText)
			}
		} else if !inCodeFence && len(previewLines) < 2 {
			previewLines = append(previewLines, line)
		}
		if bodyRunes < maxBodyExcerptRunes {
			if bodyBuf.Len() > 0 {
				bodyBuf.WriteByte('\n')
				bodyRunes++
			}
			bodyBuf.WriteString(line)
			bodyRunes += len([]rune(line))
		}
	}

	if meta.Title == "" {
		meta.Title = strings.TrimSuffix(filepath.Base(relSlash), filepath.Ext(relSlash))
	}
	meta.HeadingsText = truncateRunes(strings.Join(headings, " | "), 4096)
	meta.BodyExcerpt = truncateRunes(bodyBuf.String(), maxBodyExcerptRunes)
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
	return meta, hashHex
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
