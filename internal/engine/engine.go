package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/db"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/oklog/ulid/v2"
)

// CoreEngine is the concrete SQLite-backed implementation of memory.Engine.
type CoreEngine struct {
	cfg     config.Config
	handles *db.Handles
	nowFn   func() time.Time

	ulidMu      sync.Mutex
	ulidEntropy *ulid.MonotonicEntropy

	// machIDMu / cachedMachID stabilize machineID() per CoreEngine instance so
	// concurrent sessions on a loaded DB never mint transient unpersisted IDs (#256 pt 4).
	machIDMu     sync.Mutex
	cachedMachID string

	// testHookAfterAdoptionFlushIO is an optional package-internal test hook
	// invoked after flushPendingRootAdoptions finishes disk I/O and before it
	// acknowledges completed transition IDs in SQLite (Arch P2 #2 concurrency test).
	testHookAfterAdoptionFlushIO func()

	// sigBufMu / sigFlushMu / curHistBufMu / curHistFlushMu / evBufMu / evFlushMu
	// serialize local buffer/flush operations for in-memory DBs where there is no
	// filesystem lock path (#223, #240, #242, #243).
	sigBufMu       sync.Mutex
	sigFlushMu     sync.Mutex
	curHistBufMu   sync.Mutex
	curHistFlushMu sync.Mutex
	evBufMu        sync.Mutex
	evFlushMu      sync.Mutex

	// testHookBeforeDirectApplyWrite is an optional package-internal test hook
	// invoked after directApplyWrite writes the snapshot mirror and before the
	// final pre-mutation destination/base-state revalidation (Arch P1 #1 test).
	testHookBeforeDirectApplyWrite func()

	// testHookBeforeProposalLock is an optional package-internal test hook
	// invoked after directApplyWrite reads an existing open proposal and before
	// it acquires proposalLock (#258 pt 1 cross-machine race test).
	testHookBeforeProposalLock func()
}

var _ memory.Engine = (*CoreEngine)(nil)

// Open initializes Sidera's SQLite store (enforcing local-disk safety unless
// AllowNetworkFS is set), applies idempotent migrations, and syncs any roots
// or external sources declared in cfg.
func Open(ctx context.Context, cfg config.Config) (*CoreEngine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	dbPath, err := config.ExpandPath(cfg.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	handles, err := db.OpenWithOptions(ctx, dbPath, db.OpenOptions{
		EnableTrigram:  cfg.Search.EnableTrigram,
		AllowNetworkFS: cfg.Database.AllowNetworkFS,
	})
	if err != nil {
		return nil, err
	}

	eng := &CoreEngine{
		cfg:         cfg,
		handles:     handles,
		nowFn:       func() time.Time { return time.Now().UTC() },
		ulidEntropy: ulid.Monotonic(rand.Reader, 0),
	}

	if err := eng.syncConfigSeeds(ctx); err != nil {
		_ = handles.Close()
		return nil, fmt.Errorf("sync config seeds: %w", err)
	}
	// Eagerly persist & cache this DB's stable machine_id before concurrent callers start (#256 pt 4).
	_ = eng.machineID(ctx)
	return eng, nil
}

// OpenForRetireRoot validates cfg and opens/migrates the database WITHOUT
// running syncConfigSeeds, so 'sidera discover --retire-root <id>' can disable
// a non-config runtime root that overlaps a newly added memory.yaml write_root
// (#200). Config-declared roots are still rejected by discoverRetireRoot.
func OpenForRetireRoot(ctx context.Context, cfg config.Config) (*CoreEngine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	dbPath, err := config.ExpandPath(cfg.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	handles, err := db.OpenWithOptions(ctx, dbPath, db.OpenOptions{
		EnableTrigram:  cfg.Search.EnableTrigram,
		AllowNetworkFS: cfg.Database.AllowNetworkFS,
	})
	if err != nil {
		return nil, err
	}
	return &CoreEngine{
		cfg:         cfg,
		handles:     handles,
		nowFn:       func() time.Time { return time.Now().UTC() },
		ulidEntropy: ulid.Monotonic(rand.Reader, 0),
	}, nil
}

// OpenReadOnly opens an existing, already-migrated Sidera SQLite store strictly
// read-only (no DB creation, no schema migration, no syncConfigSeeds writes) and
// fails closed if memory.yaml has unsynchronized root/source changes. Intended
// for strictly side-effect-free CLI dry-run invocations (re-review P2a).
func OpenReadOnly(ctx context.Context, cfg config.Config) (*CoreEngine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	dbPath, err := config.ExpandPath(cfg.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	handles, err := db.OpenReadOnly(ctx, dbPath, db.OpenOptions{
		EnableTrigram:  cfg.Search.EnableTrigram,
		AllowNetworkFS: cfg.Database.AllowNetworkFS,
	})
	if err != nil {
		return nil, err
	}

	eng := &CoreEngine{
		cfg:         cfg,
		handles:     handles,
		nowFn:       func() time.Time { return time.Now().UTC() },
		ulidEntropy: ulid.Monotonic(rand.Reader, 0),
	}

	if err := eng.verifyConfigSynced(ctx); err != nil {
		_ = handles.Close()
		return nil, err
	}
	return eng, nil
}

// SetClock overrides the clock used for timestamps (intended for tests).
func (e *CoreEngine) SetClock(fn func() time.Time) {
	if fn != nil {
		e.nowFn = fn
	}
}

// Config returns a copy of the loaded configuration.
func (e *CoreEngine) Config() config.Config {
	return e.cfg
}

// Doctor reports SQLite health and feature availability.
func (e *CoreEngine) Doctor(ctx context.Context) (db.DoctorResult, error) {
	return e.handles.Doctor(ctx)
}

// Close releases underlying SQLite connection pools.
func (e *CoreEngine) Close() error {
	if e.handles == nil {
		return nil
	}
	return e.handles.Close()
}

func (e *CoreEngine) now() time.Time {
	return e.nowFn().UTC()
}

func (e *CoreEngine) nowRFC3339() string {
	return e.now().Format(time.RFC3339)
}

func (e *CoreEngine) nowRFC3339Nano() string {
	return e.now().Format(time.RFC3339Nano)
}

func (e *CoreEngine) attachConfigMeta(meta map[string]any) map[string]any {
	if meta == nil {
		meta = make(map[string]any)
	}
	if _, exists := meta["config_path"]; !exists {
		meta["config_path"] = e.cfg.LoadedFrom
	}
	if _, exists := meta["proposal_store"]; !exists {
		meta["proposal_store"] = e.cfg.ProposalStore.Dir
	}
	return meta
}

// ProposalStorePath returns the resolved proposal_store directory (empty if disabled).
func (e *CoreEngine) ProposalStorePath() string {
	dir := strings.TrimSpace(e.cfg.ProposalStore.Dir)
	if dir == "" {
		return ""
	}
	if exp, err := config.ExpandPath(dir); err == nil {
		return exp
	}
	return dir
}

// ValidateRootPolicies loads and validates every active root's policy_file (#139, #153).
func (e *CoreEngine) ValidateRootPolicies(ctx context.Context) []string {
	var errs []string
	sr, wr, err := e.listRoots(ctx, false)
	if err != nil {
		return []string{fmt.Sprintf("list active roots: %v", err)}
	}
	for _, r := range append(sr, wr...) {
		if strings.TrimSpace(r.PolicyFile) == "" {
			continue
		}
		if _, perr := LoadPolicy(r.AbsPath, r.PolicyFile); perr != nil {
			errs = append(errs, fmt.Sprintf("root %q policy_file %q: %v", r.RootID, r.PolicyFile, perr))
		}
	}
	return errs
}

// ValidateRootPolicyWarnings returns non-fatal policy lint warnings across all
// active roots (such as allow_actors cancelled by overlapping require_review
// rules or set on a rule without require_review — #230).
func (e *CoreEngine) ValidateRootPolicyWarnings(ctx context.Context) []string {
	var warns []string
	sr, wr, err := e.listRoots(ctx, false)
	if err != nil {
		return nil
	}
	for _, r := range append(sr, wr...) {
		if strings.TrimSpace(r.PolicyFile) == "" {
			continue
		}
		pol, perr := LoadPolicy(r.AbsPath, r.PolicyFile)
		if perr != nil {
			continue
		}
		for _, w := range PolicyWarnings(pol) {
			warns = append(warns, fmt.Sprintf("root %q (%s): %s", r.RootID, r.PolicyFile, w))
		}
	}
	return warns
}

// ConfigWarnings returns actionable startup/diagnostic warnings about the
// active configuration (e.g. a guardian root configured without governance.human_actors, #136).
func (e *CoreEngine) ConfigWarnings(ctx context.Context) []string {
	var warnings []string
	hasHumanGated := false
	for _, r := range e.cfg.WriteRoots {
		switch strings.ToLower(strings.TrimSpace(r.PromotionPolicy)) {
		case "guardian", "human_review", "pr_only":
			hasHumanGated = true
		}
	}
	if !hasHumanGated && e.handles != nil {
		var cnt int
		if e.handles.RO.QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_roots WHERE status = 'active' AND promotion_policy IN ('guardian', 'human_review', 'pr_only')`).Scan(&cnt) == nil && cnt > 0 {
			hasHumanGated = true
		}
	}
	if hasHumanGated && len(e.cfg.Governance.HumanActors) == 0 {
		warnings = append(warnings, "guardian, human_review, or pr_only root configured without governance.human_actors; human_review/pr_only approvals, Tier-2/protected approvals, deletes, and human-only proposals cannot be approved until governance.human_actors is set in memory.yaml")
	}
	if dualWarn := e.dualCurationOverlayWarning(); dualWarn != "" {
		warnings = append(warnings, dualWarn)
	}
	if curPath := e.CurationFilePath(); curPath != "" {
		if _, _, err := e.loadCurationOverlayWithAnomalies(); err != nil {
			warnings = append(warnings, fmt.Sprintf("curation overlay %q failed to parse: %v", curPath, err))
		}
	}
	return warnings
}

func (e *CoreEngine) newID(prefix string) string {
	e.ulidMu.Lock()
	id := ulid.MustNew(ulid.Timestamp(e.now()), e.ulidEntropy).String()
	e.ulidMu.Unlock()
	if prefix == "" {
		return id
	}
	return prefix + "_" + id
}

func convertRoleRules(in []config.RoleRuleConfig) []memory.RoleRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]memory.RoleRule, 0, len(in))
	for _, r := range in {
		out = append(out, memory.RoleRule{
			Glob:          r.Glob,
			Role:          r.Role,
			Volatility:    r.Volatility,
			KnowledgeKind: r.KnowledgeKind,
		})
	}
	return out
}

func (e *CoreEngine) syncConfigSeeds(ctx context.Context) error {
	configuredIDs := make(map[string]bool)
	for _, r := range e.cfg.ScanRoots {
		mode := r.AccessMode
		if mode == "" {
			mode = "scan_only"
		}
		entry, err := e.registerRoot(ctx, memory.RootSpec{
			RootID:          r.ID,
			Path:            r.Path,
			AccessMode:      mode,
			DefaultRole:     r.DefaultRole,
			PromotionPolicy: r.PromotionPolicy,
			PolicyFile:      r.PolicyFile,
			ExcludePaths:    r.ExcludePaths,
			RoleRules:       convertRoleRules(r.RoleRules),
		}, "config", "config")
		if err != nil {
			return fmt.Errorf("register scan_root %q: %w", r.Path, err)
		}
		configuredIDs[entry.RootID] = true
	}

	for _, r := range e.cfg.WriteRoots {
		mode := r.AccessMode
		if mode == "" {
			mode = "read_write"
		}
		entry, err := e.registerRoot(ctx, memory.RootSpec{
			RootID:          r.ID,
			Path:            r.Path,
			AccessMode:      mode,
			DefaultRole:     r.DefaultRole,
			PromotionPolicy: r.PromotionPolicy,
			PolicyFile:      r.PolicyFile,
			ExcludePaths:    r.ExcludePaths,
			RoleRules:       convertRoleRules(r.RoleRules),
		}, "config", "config")
		if err != nil {
			return fmt.Errorf("register write_root %q: %w", r.Path, err)
		}
		configuredIDs[entry.RootID] = true
	}

	// #104b / #80: Disable config-origin roots removed from memory.yaml so stale
	// roots cannot remain writable. Check RO first so steady-state read-only opens
	// never acquire a write lock (#119).
	if e.cfg.LoadedFrom != "" || len(configuredIDs) > 0 {
		if rows, err := e.handles.RO.QueryContext(ctx, `SELECT root_id FROM knowledge_roots WHERE origin = 'config' AND status = 'active'`); err == nil {
			var toDisable []string
			for rows.Next() {
				var rid string
				if rows.Scan(&rid) == nil && !configuredIDs[rid] {
					toDisable = append(toDisable, rid)
				}
			}
			rows.Close()
			if len(toDisable) > 0 {
				nowStr := e.nowRFC3339()
				for _, rid := range toDisable {
					_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_roots SET status = 'disabled', updated_at = ? WHERE root_id = ?`, nowStr, rid)
				}
			}
		}
	}

	for _, s := range e.cfg.ExternalSources {
		spec := memory.SourceSpec{
			SourceID:    s.SourceID,
			Scope:       s.Scope,
			Kind:        s.Kind,
			Provider:    s.Provider,
			Location:    s.Location,
			Description: s.Description,
			WhenToUse:   s.WhenToUse,
			FieldSpec:   s.FieldSpec,
			AccessHint:  s.AccessHint,
			Meta:        s.Meta,
		}
		if err := e.upsertConfigSource(ctx, spec); err != nil {
			return fmt.Errorf("register external_source %q: %w", s.SourceID, err)
		}
	}
	// Arch P2a: Retry any pending shared-store root adoption publications once
	// the proposal_store returns (zero-lock no-op when no adoptions are pending).
	if len(e.listPendingRootAdoptions(ctx)) > 0 {
		_, _ = e.flushPendingRootAdoptions(ctx, "")
	}
	return nil
}

// verifyConfigSynced verifies read-only that every root and external_source
// declared in e.cfg already matches SQLite without performing any writes.
func (e *CoreEngine) verifyConfigSynced(ctx context.Context) error {
	configuredIDs := make(map[string]bool)

	checkRoot := func(spec memory.RootSpec, kindLabel string) (string, error) {
		if strings.TrimSpace(spec.Path) == "" {
			return "", fmt.Errorf("%w: %s path is required", memory.ErrInvalidInput, kindLabel)
		}
		absPath, err := resolveRootPath(spec.Path)
		if err != nil {
			return "", err
		}
		accessMode := spec.AccessMode
		if accessMode == "" {
			accessMode = "scan_only"
		}
		if !validAccessMode[accessMode] {
			return "", fmt.Errorf("%w: invalid access_mode %q", memory.ErrInvalidInput, accessMode)
		}
		role := spec.DefaultRole
		if role == "" {
			role = "reference"
		}
		if !validRoles[role] {
			return "", fmt.Errorf("%w: invalid default_role %q", memory.ErrInvalidInput, role)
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
			return "", fmt.Errorf("%w: invalid promotion_policy %q", memory.ErrInvalidInput, policy)
		}

		policyFile := strings.TrimSpace(spec.PolicyFile)
		excludeJSON := marshalJSONString(cleanExcludeList(spec.ExcludePaths), "[]")
		roleRulesJSON := marshalJSONString(spec.RoleRules, "[]")
		reqID := strings.TrimSpace(spec.RootID)

		var byPath memory.RootEntry
		var byPathExcludeJSON, byPathRoleRulesJSON string
		qerr := e.handles.RO.QueryRowContext(ctx, `
			SELECT root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at
			FROM knowledge_roots WHERE abs_path = ?`, absPath).Scan(
			&byPath.RootID, &byPath.AbsPath, &byPath.AccessMode, &byPath.DefaultRole,
			&byPath.PromotionPolicy, &byPath.PolicyFile, &byPathExcludeJSON, &byPathRoleRulesJSON,
			&byPath.Origin, &byPath.Status, &byPath.CreatedAt, &byPath.UpdatedAt,
		)
		if qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				// #196 (residual #187): If this unsynced config write root overlaps
				// an existing active writable root in SQLite (e.g. a runtime root),
				// report ErrInvalidInput directly instead of sending dry-run into a
				// 'sidera doctor' loop that cannot clear it.
				if accessMode != "scan_only" {
					if oRows, oerr := e.handles.RO.QueryContext(ctx, `
						SELECT root_id, abs_path FROM knowledge_roots
						WHERE status = 'active' AND access_mode IN ('write_target', 'read_write')`); oerr == nil {
						var overlapErr error
						for oRows.Next() {
							var otherID, otherAbs string
							if oRows.Scan(&otherID, &otherAbs) == nil {
								if otherID == reqID || filepath.Clean(otherAbs) == filepath.Clean(absPath) {
									continue
								}
								if isUnderDir(otherAbs, absPath) || isUnderDir(absPath, otherAbs) {
									overlapErr = fmt.Errorf("%w: overlapping writable roots rejected: %s %q (%s) overlaps active writable root %q (%s) (retire %q with 'sidera discover --retire-root %s --actor guardian-agent' or adjust memory.yaml)",
										memory.ErrInvalidInput, kindLabel, reqID, absPath, otherID, otherAbs, otherID, otherID)
									break
								}
							}
						}
						oRows.Close()
						if overlapErr != nil {
							return "", overlapErr
						}
					}
				}
				return "", fmt.Errorf("%w: memory.yaml %s %q (%s) is not synced in database; run 'sidera doctor' before --dry-run", memory.ErrConflict, kindLabel, reqID, absPath)
			}
			return "", fmt.Errorf("check %s %q: %w", kindLabel, absPath, qerr)
		}
		if reqID != "" && byPath.RootID != reqID {
			return "", fmt.Errorf("%w: memory.yaml %s %q (%s) has unsynchronized root_id (database has %q); run 'sidera doctor' before --dry-run", memory.ErrConflict, kindLabel, reqID, absPath, byPath.RootID)
		}
		effPolicyFile := policyFile
		if effPolicyFile == "" {
			effPolicyFile = byPath.PolicyFile
		}
		if byPath.AccessMode != accessMode ||
			byPath.DefaultRole != role ||
			byPath.PromotionPolicy != policy ||
			byPath.PolicyFile != effPolicyFile ||
			byPathExcludeJSON != excludeJSON ||
			byPathRoleRulesJSON != roleRulesJSON ||
			byPath.Status != "active" {
			return "", fmt.Errorf("%w: memory.yaml %s %q (%s) has unsynchronized configuration changes; run 'sidera doctor' before --dry-run", memory.ErrConflict, kindLabel, byPath.RootID, absPath)
		}
		return byPath.RootID, nil
	}

	for _, r := range e.cfg.ScanRoots {
		mode := r.AccessMode
		if mode == "" {
			mode = "scan_only"
		}
		rid, err := checkRoot(memory.RootSpec{
			RootID:          r.ID,
			Path:            r.Path,
			AccessMode:      mode,
			DefaultRole:     r.DefaultRole,
			PromotionPolicy: r.PromotionPolicy,
			PolicyFile:      r.PolicyFile,
			ExcludePaths:    r.ExcludePaths,
			RoleRules:       convertRoleRules(r.RoleRules),
		}, "scan_root")
		if err != nil {
			return err
		}
		configuredIDs[rid] = true
	}

	for _, r := range e.cfg.WriteRoots {
		mode := r.AccessMode
		if mode == "" {
			mode = "read_write"
		}
		rid, err := checkRoot(memory.RootSpec{
			RootID:          r.ID,
			Path:            r.Path,
			AccessMode:      mode,
			DefaultRole:     r.DefaultRole,
			PromotionPolicy: r.PromotionPolicy,
			PolicyFile:      r.PolicyFile,
			ExcludePaths:    r.ExcludePaths,
			RoleRules:       convertRoleRules(r.RoleRules),
		}, "write_root")
		if err != nil {
			return err
		}
		configuredIDs[rid] = true
	}

	if e.cfg.LoadedFrom != "" || len(configuredIDs) > 0 {
		rows, err := e.handles.RO.QueryContext(ctx, `SELECT root_id FROM knowledge_roots WHERE origin = 'config' AND status = 'active' ORDER BY root_id ASC`)
		if err != nil {
			return fmt.Errorf("check active config roots: %w", err)
		}
		var removed []string
		for rows.Next() {
			var rid string
			if rows.Scan(&rid) == nil && !configuredIDs[rid] {
				removed = append(removed, rid)
			}
		}
		rows.Close()
		if len(removed) > 0 {
			return fmt.Errorf("%w: active config root(s) [%s] were removed from memory.yaml and are not yet disabled in database; run 'sidera doctor' before --dry-run", memory.ErrConflict, strings.Join(removed, ", "))
		}
	}

	for _, s := range e.cfg.ExternalSources {
		spec := memory.SourceSpec{
			SourceID:    s.SourceID,
			Scope:       s.Scope,
			Kind:        s.Kind,
			Provider:    s.Provider,
			Location:    s.Location,
			Description: s.Description,
			WhenToUse:   s.WhenToUse,
			FieldSpec:   s.FieldSpec,
			AccessHint:  s.AccessHint,
			Meta:        s.Meta,
		}
		if err := validateSourceSpec(&spec); err != nil {
			return fmt.Errorf("%w: external_source %q: %v", memory.ErrInvalidInput, s.SourceID, err)
		}
		fieldSpecJSON := marshalJSONString(spec.FieldSpec, "{}")
		metaJSON := marshalJSONString(spec.Meta, "{}")

		var curScope, curKind, curProv, curLoc, curDesc, curWhen, curField, curHint, curMeta string
		err := e.handles.RO.QueryRowContext(ctx, `
			SELECT scope, kind, provider, location, description, when_to_use, field_spec_json, access_hint, meta_json
			FROM source_registry WHERE source_id = ?`, spec.SourceID).Scan(
			&curScope, &curKind, &curProv, &curLoc, &curDesc, &curWhen, &curField, &curHint, &curMeta,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: memory.yaml external_source %q is not synced in database; run 'sidera doctor' before --dry-run", memory.ErrConflict, spec.SourceID)
			}
			return fmt.Errorf("check external_source %q: %w", spec.SourceID, err)
		}
		if curScope != spec.Scope || curKind != spec.Kind || curProv != spec.Provider ||
			curLoc != spec.Location || curDesc != spec.Description || curWhen != spec.WhenToUse ||
			curField != fieldSpecJSON || curHint != spec.AccessHint || curMeta != metaJSON {
			return fmt.Errorf("%w: memory.yaml external_source %q has unsynchronized configuration changes; run 'sidera doctor' before --dry-run", memory.ErrConflict, spec.SourceID)
		}
	}
	return nil
}

func marshalJSONString(v any, fallback string) string {
	if v == nil {
		return fallback
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return fallback
	}
	return string(b)
}

func unmarshalStringSlice(raw string) []string {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func unmarshalMap(raw string) map[string]any {
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func unmarshalDiscussion(raw string) []memory.DiscussionNote {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []memory.DiscussionNote
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func unmarshalRoleRules(raw string) []memory.RoleRule {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []memory.RoleRule
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func defaultActor(actor string) string {
	if actor == "" {
		return "agent"
	}
	return actor
}
