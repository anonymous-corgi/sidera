package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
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
}

var _ memory.Engine = (*CoreEngine)(nil)

// Open initializes Sidera's SQLite store (enforcing local-disk safety unless
// AllowNetworkFS is set), applies idempotent migrations, and syncs any roots
// or external sources declared in cfg.
func Open(ctx context.Context, cfg config.Config) (*CoreEngine, error) {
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
		if _, perr := LoadQuorumPolicy(r.AbsPath, r.PolicyFile); perr != nil {
			errs = append(errs, fmt.Sprintf("root %q policy_file %q: %v", r.RootID, r.PolicyFile, perr))
		}
	}
	return errs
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
	if e.handles != nil {
		if rows, err := e.handles.RO.QueryContext(ctx, `SELECT root_id FROM knowledge_roots WHERE status = 'active' AND promotion_policy = 'quorum' ORDER BY root_id ASC`); err == nil {
			var legacyQuorum []string
			for rows.Next() {
				var rid string
				if rows.Scan(&rid) == nil && rid != "" {
					legacyQuorum = append(legacyQuorum, rid)
				}
			}
			rows.Close()
			if len(legacyQuorum) > 0 {
				warnings = append(warnings, fmt.Sprintf("active root(s) [%s] still use retired promotion_policy \"quorum\"; approve/apply is blocked (configured human_actors can still reject or revert) until explicitly updated in memory.yaml to guardian, human_review, pr_only, or read_only", strings.Join(legacyQuorum, ", ")))
			}
		}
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
