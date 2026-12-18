package index

import (
	"errors"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/config"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrInvalidInput = errors.New("invalid input")
	ErrAborted      = errors.New("aborted")
	ErrOlderSchema  = errors.New("older schema")
)

type Root struct {
	RootID      string                  `json:"root_id"`
	Path        string                  `json:"path"`
	DefaultRole string                  `json:"default_role"`
	Exclude     []string                `json:"exclude,omitempty"`
	RoleRules   []config.RoleRuleConfig `json:"role_rules,omitempty"`
	Status      string                  `json:"status"`
	TargetCount int                     `json:"target_count,omitempty"`
	CreatedAt   string                  `json:"created_at,omitempty"`
	UpdatedAt   string                  `json:"updated_at,omitempty"`

	configPath string
	configHash string
}

type ScoreBreakdown struct {
	BaseRel            float64 `json:"base_rel"`
	Coverage           float64 `json:"coverage"`
	Relevance          float64 `json:"relevance"`
	ScopeBoost         float64 `json:"scope_boost"`
	RolePrior          float64 `json:"role_prior,omitempty"`
	CanonicalPrior     float64 `json:"canonical_prior,omitempty"`
	AuthorityWeight    float64 `json:"authority_weight,omitempty"`
	InlinkBoost        float64 `json:"inlink_boost,omitempty"`
	FreshnessMult      float64 `json:"freshness_mult,omitempty"`
	PriorClamped       float64 `json:"prior_clamped"`
	PriorGated         bool    `json:"prior_gated,omitempty"`
	DemotionMult       float64 `json:"demotion_mult"`
	ExplicitVersion    bool    `json:"explicit_version,omitempty"`
	SubassetLift       float64 `json:"subasset_lift,omitempty"`
	LiftedFromSubasset bool    `json:"lifted_from_subasset,omitempty"`
	SupersededCapped   bool    `json:"superseded_capped,omitempty"`
	FinalScore         float64 `json:"final_score"`
}

type Target struct {
	TargetID         string          `json:"-"`
	Path             string          `json:"path"`
	RootID           string          `json:"root_id"`
	FamilyKey        string          `json:"family_key,omitempty"`
	ParentSkillPath  string          `json:"parent_skill_path,omitempty"`
	Role             string          `json:"role"`
	Scope            string          `json:"scope"`
	Title            string          `json:"title"`
	Summary          string          `json:"summary"`
	Tags             []string        `json:"tags,omitempty"`
	Aliases          []string        `json:"aliases,omitempty"`
	KnowledgeKind    string          `json:"knowledge_kind,omitempty"`
	Volatility       string          `json:"volatility,omitempty"`
	CanonicalStatus  string          `json:"canonical_status,omitempty"`
	SupersededBy     string          `json:"superseded_by,omitempty"`
	AuthorityWeight  float64         `json:"authority_weight,omitempty"`
	VerifiedAt       string          `json:"verified_at,omitempty"`
	ContentHash      string          `json:"content_hash,omitempty"`
	ContentChangedAt string          `json:"content_changed_at,omitempty"`
	InlinkCount      int             `json:"inlink_count,omitempty"`
	MatchedSubassets []string        `json:"matched_subassets,omitempty"`
	Status           string          `json:"status"`
	LastIndexedAt    string          `json:"last_indexed_at,omitempty"`
	UpdatedAt        string          `json:"updated_at,omitempty"`
	Score            float64         `json:"score,omitempty"`
	ScoreBreakdown   *ScoreBreakdown `json:"score_breakdown,omitempty"`

	targetKey       string
	relPath         string
	parentSkillKey  string
	supersededByKey string
}

type ScopeSummary struct {
	Scope       string `json:"scope"`
	TargetCount int    `json:"target_count"`
}

type IndexEntry struct {
	Path      string `json:"path"`
	RootID    string `json:"root_id"`
	Title     string `json:"title"`
	WhenToUse string `json:"when_to_use"`
}

type DiscoverOptions struct {
	Rebuild  bool `json:"rebuild,omitempty" jsonschema:"Drop and rebuild the local SQLite index from scratch"`
	MaxDepth int  `json:"max_depth,omitempty" jsonschema:"Maximum directory depth to crawl for indexing (default 5)"`
}

type DiscoverResult struct {
	Status          string   `json:"status"`
	Rebuilt         bool     `json:"rebuilt,omitempty"`
	IndexedCount    int      `json:"indexed_count"`
	RemovedCount    int      `json:"removed_count,omitempty"`
	LinksIndexed    int      `json:"links_indexed"`
	BackupsCaptured int      `json:"backups_captured,omitempty"`
	BackupFailures  int      `json:"backup_failures,omitempty"`
	SkippedFiles    int      `json:"skipped_files,omitempty"`
	SkippedRoots    []string `json:"skipped_roots,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

type RecallRequest struct {
	Query             string   `json:"query,omitempty" jsonschema:"Search query (English, CJK, mixed, filename, or path)"`
	Root              string   `json:"root,omitempty" jsonschema:"Filter results to a specific root_id"`
	Scope             string   `json:"scope,omitempty" jsonschema:"Scope exact match or prefix filter"`
	Role              string   `json:"role,omitempty" jsonschema:"Filter results by role (skill, rule, knowledge, memory, domain, reference, custom)"`
	Tags              []string `json:"tags,omitempty" jsonschema:"Filter results having any of these tags"`
	Limit             int      `json:"limit,omitempty" jsonschema:"Maximum results to return (default 8)"`
	Explain           bool     `json:"explain,omitempty" jsonschema:"Attach deterministic score_breakdown to each target"`
	IncludeArchived   bool     `json:"include_archived,omitempty" jsonschema:"Include targets with canonical_status=archived"`
	IncludeSuperseded bool     `json:"include_superseded,omitempty" jsonschema:"Include superseded targets even when their live successor is present"`
}

type RecallResponse struct {
	Targets []Target       `json:"targets"`
	Total   int            `json:"total"`
	Meta    map[string]any `json:"meta,omitempty"`
}

type CatalogRequest struct {
	View         string `json:"view,omitempty" jsonschema:"View mode: l0 (default), index, roots, or targets (implied when changed_since is set)"`
	Scope        string `json:"scope,omitempty" jsonschema:"Optional scope prefix filter"`
	MaxTokens    int    `json:"max_tokens,omitempty" jsonschema:"Approximate token budget for view=l0 or view=index"`
	ChangedSince string `json:"changed_since,omitempty" jsonschema:"For view=targets: filter targets changed within duration (e.g. 24h, 7d) or since RFC3339 timestamp"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum items to return"`
}

type CatalogResponse struct {
	View             string         `json:"view"`
	Roots            []Root         `json:"roots,omitempty"`
	Scopes           []ScopeSummary `json:"scopes,omitempty"`
	Targets          []Target       `json:"targets,omitempty"`
	IndexEntries     []IndexEntry   `json:"index_entries,omitempty"`
	TargetsTotal     int            `json:"targets_total,omitempty"`
	TargetsTruncated bool           `json:"targets_truncated,omitempty"`
	EstimatedTokens  int            `json:"estimated_tokens,omitempty"`
	Truncated        bool           `json:"truncated,omitempty"`
	Meta             map[string]any `json:"meta,omitempty"`
}

type HistoryResponse struct {
	Path     string         `json:"path"`
	RootID   string         `json:"root_id"`
	Entries  []backup.Entry `json:"entries,omitempty"`
	Showing  *backup.Entry  `json:"showing,omitempty"`
	Content  string         `json:"content,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
}

type DoctorResult struct {
	Home           string   `json:"home"`
	ConfigPath     string   `json:"config_path,omitempty"`
	DatabasePath   string   `json:"database_path"`
	BackupDir      string   `json:"backup_dir"`
	BackupWritable bool     `json:"backup_writable"`
	SQLiteVersion  string   `json:"sqlite_version"`
	SchemaVersion  int      `json:"schema_version"`
	JournalMode    string   `json:"journal_mode"`
	FTS5Ready      bool     `json:"fts5_ready"`
	TrigramReady   bool     `json:"trigram_ready"`
	LocalDiskOK    bool     `json:"local_disk_ok"`
	IntegrityOK    bool     `json:"integrity_ok"`
	TargetCount    int      `json:"target_count"`
	RootCount      int      `json:"root_count"`
	Warnings       []string `json:"warnings,omitempty"`
}
