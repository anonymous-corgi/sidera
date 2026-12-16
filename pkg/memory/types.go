package memory

// ---------------------------------------------------------------------------
// Domain Entities
// ---------------------------------------------------------------------------

// ScopeSummary aggregates active counts for a logical scope.
type ScopeSummary struct {
	Scope       string `json:"scope"`
	MemoryCount int    `json:"memory_count"`
	TargetCount int    `json:"target_count"`
	SourceCount int    `json:"source_count"`
}

// RoleRule maps a root-relative path glob (first-match-wins) to a Sidera role
// and optional default orthogonal attributes (volatility, knowledge_kind).
type RoleRule struct {
	Glob          string `json:"glob" yaml:"glob"`
	Role          string `json:"role" yaml:"role"`
	Volatility    string `json:"volatility,omitempty" yaml:"volatility,omitempty"`
	KnowledgeKind string `json:"knowledge_kind,omitempty" yaml:"knowledge_kind,omitempty"`
}

// RootEntry describes a registered filesystem root (scan_only, write_target, or read_write).
type RootEntry struct {
	RootID          string     `json:"root_id"`
	AbsPath         string     `json:"abs_path"`
	AccessMode      string     `json:"access_mode"`              // scan_only | write_target | read_write
	DefaultRole     string     `json:"default_role"`             // skill | rule | knowledge | memory | domain | reference | custom
	PromotionPolicy string     `json:"promotion_policy"`         // human_review | pr_only | auto | read_only | guardian
	PolicyFile      string     `json:"policy_file,omitempty"`    // optional declarative policy file (YAML or Markdown frontmatter)
	ExcludePaths    []string   `json:"exclude_paths,omitempty"`  // relative path prefixes or /** globs excluded from presaturate & drift
	RoleRules       []RoleRule `json:"role_rules,omitempty"`     // first-match-wins path glob -> role/volatility/knowledge_kind rules
	Origin          string     `json:"origin"`                   // config | presaturate | runtime
	Status          string     `json:"status"`                   // active | disabled
	CreatedAt       string     `json:"created_at"`
	UpdatedAt       string     `json:"updated_at"`
}

// ScoreBreakdown exposes deterministic ranking sub-scores when RecallRequest.Explain is true.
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
	AdoptionMult       float64 `json:"adoption_mult,omitempty"`
	Confidence         float64 `json:"confidence,omitempty"`
	HitFactor          float64 `json:"hit_factor,omitempty"`
	StatusMult         float64 `json:"status_mult,omitempty"`
	PinMult            float64 `json:"pin_mult,omitempty"`
	PriorClamped       float64 `json:"prior_clamped"`
	PriorGated         bool    `json:"prior_gated,omitempty"`
	DemotionMult       float64 `json:"demotion_mult"`
	ExplicitVersion    bool    `json:"explicit_version,omitempty"`
	SubassetLift       float64 `json:"subasset_lift,omitempty"`
	LiftedFromSubasset bool    `json:"lifted_from_subasset,omitempty"`
	SupersededCapped   bool    `json:"superseded_capped,omitempty"`
	FinalScore         float64 `json:"final_score"`
}

// TargetSummary is a compact discovery card for an indexed host file/asset
// (such as a skill, rule, domain doc, or knowledge note).
type TargetSummary struct {
	TargetID         string          `json:"target_id"`
	TargetKey        string          `json:"target_key,omitempty"` // natural key: root_id:rel_path
	RootID           string          `json:"root_id"`
	RelPath          string          `json:"rel_path"`
	AbsPath          string          `json:"abs_path,omitempty"`
	FamilyKey        string          `json:"family_key,omitempty"`
	ParentSkillKey   string          `json:"parent_skill_key,omitempty"`
	Role             string          `json:"role"`
	Scope            string          `json:"scope"`
	Title            string          `json:"title"`
	Summary          string          `json:"summary"`
	EnrichedSummary  string          `json:"enriched_summary,omitempty"`
	Tags             []string        `json:"tags,omitempty"`
	Aliases          []string        `json:"aliases,omitempty"`
	KnowledgeKind    string          `json:"knowledge_kind,omitempty"`   // fact_sheet | ledger | design | note
	Volatility       string          `json:"volatility,omitempty"`       // evergreen | stateful
	CanonicalStatus  string          `json:"canonical_status,omitempty"` // canonical | active | draft | superseded_heuristic | superseded | archived
	SupersededBy     string          `json:"superseded_by,omitempty"`
	AuthorityWeight  float64         `json:"authority_weight,omitempty"`
	VerifiedAt       string          `json:"verified_at,omitempty"`
	EnrichedHash     string          `json:"enriched_hash,omitempty"`
	ContentHash      string          `json:"content_hash,omitempty"`
	ContentChangedAt string          `json:"content_changed_at,omitempty"`
	InlinkCount      int             `json:"inlink_count,omitempty"`
	ImpressionCount  int             `json:"impression_count,omitempty"`
	AdoptionCount    int             `json:"adoption_count,omitempty"`
	NegativeCount    int             `json:"negative_count,omitempty"`
	MatchedSubassets []string        `json:"matched_subassets,omitempty"`
	PromotionPolicy  string          `json:"promotion_policy"`
	Status           string          `json:"status"` // active | missing | ignored
	LastIndexedAt    string          `json:"last_indexed_at"`
	UpdatedAt        string          `json:"updated_at"`
	Score            float64         `json:"score,omitempty"`
	ScoreBreakdown   *ScoreBreakdown `json:"score_breakdown,omitempty"`
}

// SourceEntry describes an externally-managed or agent-created table/dataset
// registered in Sidera's source registry (e.g. a task-specific SQLite/CSV file
// or an n8n Data Table). Sidera stores metadata ("户口"), not the external rows.
type SourceEntry struct {
	SourceID         string         `json:"source_id"`
	Scope            string         `json:"scope"`
	Kind             string         `json:"kind"`     // sqlite | n8n_table | csv | json | markdown_table | http_api | custom
	Provider         string         `json:"provider"` // e.g. agent | n8n | local | custom
	Location         string         `json:"location"` // path, table name, or URI
	Description      string         `json:"description"`
	WhenToUse        string         `json:"when_to_use"`
	FieldSpec        map[string]any `json:"field_spec,omitempty"`
	AccessHint       string         `json:"access_hint,omitempty"`
	Meta             map[string]any `json:"meta,omitempty"`
	Status           string         `json:"status"` // active | dormant | retired
	CreatedAt        string         `json:"created_at"`
	UpdatedAt        string         `json:"updated_at"`
	LastReferencedAt string         `json:"last_referenced_at,omitempty"`
	Score            float64        `json:"score,omitempty"`
}

// MemoryCard is the compact L1 or full L2 representation of a memory item.
type MemoryCard struct {
	ID            string         `json:"id"`
	Scope         string         `json:"scope"`
	SourceID      string         `json:"source_id,omitempty"`
	MemoryType    string         `json:"memory_type"` // episodic | semantic | procedural_candidate
	Title         string         `json:"title"`
	Summary       string         `json:"summary"`
	Tags          []string       `json:"tags,omitempty"`
	Entities      []string       `json:"entities,omitempty"`
	Payload       map[string]any `json:"payload,omitempty"`
	Status        string         `json:"status"` // candidate | active | promoted | superseded | archived
	Pinned        bool           `json:"pinned"`
	Confidence    float64        `json:"confidence"`
	HitCount      int            `json:"hit_count"`
	OverrideCount int            `json:"override_count"`
	ValidFrom     string         `json:"valid_from"`
	ValidUntil    string         `json:"valid_until,omitempty"`
	SupersededBy  string         `json:"superseded_by,omitempty"`
	SourceRef     string         `json:"source_ref,omitempty"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
	LastUsedAt     string          `json:"last_used_at"`
	ExpiresAt      string          `json:"expires_at,omitempty"`
	Score          float64         `json:"score,omitempty"`
	ScoreBreakdown *ScoreBreakdown `json:"score_breakdown,omitempty"`
}

// DiscussionNote records revision or curator comments attached to a proposal.
type DiscussionNote struct {
	Timestamp string `json:"timestamp"`
	Actor     string `json:"actor"`
	Kind      string `json:"kind,omitempty"`
	Body      string `json:"body"`
}

// Proposal represents a pending, contested, approved, applied, rejected, or reverted governance proposal.
type Proposal struct {
	ProposalID     string           `json:"proposal_id"`
	Kind           string           `json:"kind"`                  // promote_to_target | merge_memories | retire_source | flag_suspect | file_patch | custom
	ChangeKind     string           `json:"change_kind,omitempty"` // add | modify | delete
	RiskClass      string           `json:"risk_class,omitempty"`
	Scope          string           `json:"scope"`
	TargetRef      string           `json:"target_ref"`
	TargetPath     string           `json:"target_path,omitempty"`
	BaseSHA        string           `json:"base_sha,omitempty"`
	PatchRev       int              `json:"patch_rev"`
	PatchSHA       string           `json:"patch_sha,omitempty"`
	Signature      string           `json:"signature,omitempty"`
	Summary        string           `json:"summary"`
	Rationale      string           `json:"rationale"`
	Payload        map[string]any   `json:"payload,omitempty"`
	EvidenceIDs    []string         `json:"evidence_ids,omitempty"`
	Discussion     []DiscussionNote `json:"discussion,omitempty"`
	SnapshotID          string           `json:"snapshot_id,omitempty"`
	Status              string           `json:"status"` // pending | approved | rejected | applied | contested | reverted
	CreatedBy           string           `json:"created_by,omitempty"`
	RevisedBy           string           `json:"revised_by,omitempty"`
	Authors             []string         `json:"authors,omitempty"`
	ApprovedPatchRev    int              `json:"approved_patch_rev,omitempty"`
	ApprovedPatchSHA    string           `json:"approved_patch_sha,omitempty"`
	ApprovedBy          string           `json:"approved_by,omitempty"`
	AppliedBy           string           `json:"applied_by,omitempty"`
	AwaitingHuman       bool             `json:"awaiting_human,omitempty"`
	AwaitingHumanReason string           `json:"awaiting_human_reason,omitempty"`
	CreatedAt           string           `json:"created_at"`
	ResolvedAt          string           `json:"resolved_at,omitempty"`
	ResolvedBy          string           `json:"resolved_by,omitempty"`
	ResolutionNote      string           `json:"resolution_note,omitempty"`
}

// AuditEvent is an append-only mutation record for traceability and debugging.
type AuditEvent struct {
	EventID    string         `json:"event_id"`
	EventType  string         `json:"event_type"`
	EntityType string         `json:"entity_type"`
	EntityID   string         `json:"entity_id"`
	Actor      string         `json:"actor"`
	Before     map[string]any `json:"before,omitempty"`
	After      map[string]any `json:"after,omitempty"`
	CreatedAt  string         `json:"created_at"`
}

// ---------------------------------------------------------------------------
// 1. Catalog — L0 Atlas & Metadata Views (Read-Only)
// ---------------------------------------------------------------------------

// TargetCurationState captures a point-in-time snapshot of a document's curation
// overlay entry so curation history can be inspected and restored across machines (#236).
type TargetCurationState struct {
	Role            string   `json:"role,omitempty"`
	Scope           string   `json:"scope,omitempty"`
	Title           string   `json:"title,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	Tags            []string `json:"tags,omitempty"`
	Aliases         []string `json:"aliases,omitempty"`
	EnrichedSummary string   `json:"enriched_summary,omitempty"`
	KnowledgeKind   string   `json:"knowledge_kind,omitempty"`
	Volatility      string   `json:"volatility,omitempty"`
	CanonicalStatus string   `json:"canonical_status,omitempty"`
	SupersededBy    string   `json:"superseded_by,omitempty"`
	AuthorityWeight *float64 `json:"authority_weight,omitempty"`
	VerifiedAt      string   `json:"verified_at,omitempty"`
	EnrichedHash    string   `json:"enriched_hash,omitempty"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
	UpdatedBy       string   `json:"updated_by,omitempty"`
}

// CurationChangeRecord records one curation mutation with before/after values
// so maintenance sessions on any machine can review and restore earlier values (#236, #240).
type CurationChangeRecord struct {
	ChangeID       string                          `json:"change_id"`
	Op             string                          `json:"op"` // upsert | rename | remove | restore | verified
	TargetKey      string                          `json:"target_key"`
	NewTargetKey   string                          `json:"new_target_key,omitempty"`
	Actor          string                          `json:"actor"`
	MachineID      string                          `json:"machine_id,omitempty"`
	CreatedAt      string                          `json:"created_at"`
	Before         *TargetCurationState            `json:"before,omitempty"`
	After          *TargetCurationState            `json:"after,omitempty"`
	DestBefore     *TargetCurationState            `json:"dest_before,omitempty"`
	DestAfter      *TargetCurationState            `json:"dest_after,omitempty"`
	AffectedBefore map[string]*TargetCurationState `json:"affected_before,omitempty"`
	AffectedAfter  map[string]*TargetCurationState `json:"affected_after,omitempty"`
	Pending        bool                            `json:"pending,omitempty"`
}

// IndexEntry is a compact one-line-per-document catalog entry (#213).
type IndexEntry struct {
	RootID    string `json:"root_id"`
	RelPath   string `json:"rel_path"`
	Title     string `json:"title"`
	WhenToUse string `json:"when_to_use"`
}

type CatalogRequest struct {
	View           string         `json:"view,omitempty" jsonschema:"View mode: l0 (default), index, roots, targets, sources, proposals, audit, or curation_history"`
	ScopePrefix    string         `json:"scope_prefix,omitempty" jsonschema:"Optional scope prefix filter (e.g. domain:finance)"`
	Status         string         `json:"status,omitempty" jsonschema:"Optional status filter for proposals/sources/targets"`
	EntityID       string         `json:"entity_id,omitempty" jsonschema:"Optional entity_id (or target_key) filter for audit or curation_history view"`
	IncludeDormant bool           `json:"include_dormant,omitempty" jsonschema:"Include dormant sources or non-active roots"`
	MaxTokens      int            `json:"max_tokens,omitempty" jsonschema:"Soft token budget for view=l0 or view=index"`
	Limit          int            `json:"limit,omitempty" jsonschema:"Maximum items for list views"`
	Options        map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type CatalogResponse struct {
	View               string                 `json:"view"`
	Scopes             []ScopeSummary         `json:"scopes,omitempty"`
	ScanRoots          []RootEntry            `json:"scan_roots,omitempty"`
	WriteRoots         []RootEntry            `json:"write_roots,omitempty"`
	Targets            []TargetSummary        `json:"targets,omitempty"`
	IndexEntries       []IndexEntry           `json:"index_entries,omitempty"`
	Sources            []SourceEntry          `json:"sources,omitempty"`
	Proposals          []Proposal             `json:"proposals,omitempty"`
	AuditEvents        []AuditEvent           `json:"audit_events,omitempty"`
	CurationHistory    []CurationChangeRecord `json:"curation_history,omitempty"`
	PendingProposals   int                    `json:"pending_proposals"`
	ProposalsTotal     int                    `json:"proposals_total,omitempty"`
	ProposalsTruncated bool                   `json:"proposals_truncated,omitempty"`
	TargetsTotal       int                    `json:"targets_total,omitempty"`
	TargetsTruncated   bool                   `json:"targets_truncated,omitempty"`
	EstimatedTokens    int                    `json:"estimated_tokens,omitempty"`
	Truncated          bool                   `json:"truncated,omitempty"`
	Meta               map[string]any         `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 2. Recall — Unified L1/L2 Retrieval (Memories + Targets + Sources)
// ---------------------------------------------------------------------------

type RecallRequest struct {
	Scope             string         `json:"scope,omitempty" jsonschema:"Scope exact match or prefix filter"`
	SourceID          string         `json:"source_id,omitempty" jsonschema:"Filter memories linked to a specific registered source_id"`
	Query             string         `json:"query,omitempty" jsonschema:"Search query (supports English, CJK, and mixed terms)"`
	IDs               []string       `json:"ids,omitempty" jsonschema:"Direct L2 fetch of specific memory IDs"`
	Include           []string       `json:"include,omitempty" jsonschema:"Layers to search: memories, targets, sources (defaults to all three for queries)"`
	MemoryTypes       []string       `json:"memory_types,omitempty" jsonschema:"Filter memory_type: episodic, semantic, procedural_candidate"`
	Tags              []string       `json:"tags,omitempty" jsonschema:"Require at least one matching tag"`
	IncludePayload    bool           `json:"include_payload,omitempty" jsonschema:"Include full payload_jsonb in returned MemoryCards"`
	IncludeArchived   bool           `json:"include_archived,omitempty" jsonschema:"Include archived memories and targets"`
	IncludeSuperseded bool           `json:"include_superseded,omitempty" jsonschema:"Include explicitly superseded targets without hiding them"`
	Explain           bool           `json:"explain,omitempty" jsonschema:"Attach deterministic score_breakdown to returned results"`
	SkipTelemetry     bool           `json:"skip_telemetry,omitempty" jsonschema:"Do not record recall_logs or impression stats (used for eval/guardian)"`
	Actor             string         `json:"actor,omitempty" jsonschema:"Optional caller identity for recall telemetry"`
	AsOf              string         `json:"as_of,omitempty" jsonschema:"Historical version lookup (RFC3339): filters memories whose [valid_from, valid_until) interval covers as_of; scores using current pin, confidence, usage, and status"`
	Limit             int            `json:"limit,omitempty" jsonschema:"Maximum results per layer (defaults to config default_recall_limit)"`
	Options           map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type RecallResponse struct {
	Memories []MemoryCard    `json:"memories,omitempty"`
	Targets  []TargetSummary `json:"targets,omitempty"`
	Sources  []SourceEntry   `json:"sources,omitempty"`
	Total    int             `json:"total"`
	Meta     map[string]any  `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 3. Record — 4-Way Memory Admission & Lifecycle State Mutations
// ---------------------------------------------------------------------------

// RecordItem is a single memory write/mutation entry (used directly in
// RecordRequest and non-recursively inside RecordRequest.Batch).
type RecordItem struct {
	Mode             string         `json:"mode,omitempty" jsonschema:"auto_check (default) or force"`
	Op               string         `json:"op,omitempty" jsonschema:"Optional state op: override, pin, unpin, archive, restore"`
	Decision         string         `json:"decision,omitempty" jsonschema:"Explicit 4-way admission: ADD, REINFORCE, SUPERSEDE, NOOP"`
	TargetID         string         `json:"target_id,omitempty" jsonschema:"Existing memory ID for REINFORCE, SUPERSEDE, or state op"`
	SupersedeIDs     []string       `json:"supersede_ids,omitempty" jsonschema:"Additional memory IDs to supersede atomically in the same SUPERSEDE transaction (e.g. duplicate pair merge)"`
	OverrideTargetID string         `json:"override_target_id,omitempty" jsonschema:"Optional existing memory ID whose override_count should increment"`
	Scope            string         `json:"scope,omitempty" jsonschema:"Logical scope (e.g. domain:shopping, project:sidera)"`
	SourceID         string         `json:"source_id,omitempty" jsonschema:"Optional registered source_id associated with this memory"`
	MemoryType       string         `json:"memory_type,omitempty" jsonschema:"episodic (default), semantic, or procedural_candidate"`
	Title            string         `json:"title,omitempty" jsonschema:"Short searchable title"`
	Summary          string         `json:"summary,omitempty" jsonschema:"Concise summary of the lesson, fact, or preference"`
	Tags             []string       `json:"tags,omitempty" jsonschema:"Searchable tags"`
	Entities         []string       `json:"entities,omitempty" jsonschema:"Key entity names"`
	Payload          map[string]any `json:"payload,omitempty" jsonschema:"Flexible JSONB structured metadata"`
	Status           string         `json:"status,omitempty" jsonschema:"Initial status on ADD: active (default) or candidate"`
	Pinned           *bool          `json:"pinned,omitempty" jsonschema:"Pin memory to exempt it from decay and stale warnings"`
	Confidence       *float64       `json:"confidence,omitempty" jsonschema:"Confidence score in [0.0, 1.0] (default 0.7)"`
	SourceRef        string         `json:"source_ref,omitempty" jsonschema:"Provenance reference (e.g. session ID, n8n workflow, file path)"`
	ExpiresAt        string         `json:"expires_at,omitempty" jsonschema:"Optional RFC3339 explicit expiration time"`
	Reason           string         `json:"reason,omitempty" jsonschema:"Optional reason for override, archive, or NOOP"`
	Actor            string         `json:"actor,omitempty" jsonschema:"Caller identity for audit trail"`
}

type RecordRequest struct {
	RecordItem
	Batch   []RecordItem   `json:"batch,omitempty" jsonschema:"Optional batch of memory records processed sequentially"`
	Options map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

// RecordResult is the non-recursive per-item outcome inside RecordResponse.Results.
type RecordResult struct {
	Status     string         `json:"status"` // applied | needs_decision | noop
	Action     string         `json:"action,omitempty"`
	MemoryID   string         `json:"memory_id,omitempty"`
	Memory     *MemoryCard    `json:"memory,omitempty"`
	Candidates []MemoryCard   `json:"candidates,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

type RecordResponse struct {
	Status     string         `json:"status"` // applied | needs_decision | noop | batch_complete
	Action     string         `json:"action,omitempty"`
	MemoryID   string         `json:"memory_id,omitempty"`
	Memory     *MemoryCard    `json:"memory,omitempty"`
	Candidates []MemoryCard   `json:"candidates,omitempty"`
	Results    []RecordResult `json:"results,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 4. Discover — World Mapping, Presaturate, Drift, Proposal Sync, & Sources
// ---------------------------------------------------------------------------

// RootSpec defines a directory root to register for scanning or writing.
type RootSpec struct {
	RootID          string     `json:"root_id,omitempty" jsonschema:"Optional stable ID; derived from directory name if omitted"`
	Path            string     `json:"path" jsonschema:"Absolute or ~-prefixed path to the directory"`
	AccessMode      string     `json:"access_mode,omitempty" jsonschema:"scan_only (default), write_target, or read_write"`
	DefaultRole     string     `json:"default_role,omitempty" jsonschema:"skill, rule, knowledge, memory, domain, reference (default), or custom"`
	PromotionPolicy string     `json:"promotion_policy,omitempty" jsonschema:"human_review (default), pr_only, auto, read_only, or guardian"`
	PolicyFile      string     `json:"policy_file,omitempty" jsonschema:"Optional path to declarative policy file (YAML or Markdown frontmatter) for guardian roots"`
	ExcludePaths    []string   `json:"exclude_paths,omitempty" jsonschema:"Optional relative path prefixes or /** globs excluded from presaturate and check_drift"`
	RoleRules       []RoleRule `json:"role_rules,omitempty" jsonschema:"Optional first-match-wins glob -> role/volatility/knowledge_kind rules"`
}

// SourceSpec registers or updates an external/self-managed table or dataset.
type SourceSpec struct {
	SourceID    string         `json:"source_id" jsonschema:"Unique identifier (e.g. clothes_sizing or n8n_email_triage)"`
	Scope       string         `json:"scope,omitempty" jsonschema:"Logical scope (e.g. task:shopping, domain:email)"`
	Kind        string         `json:"kind,omitempty" jsonschema:"sqlite, n8n_table, csv, json, markdown_table, http_api, or custom"`
	Provider    string         `json:"provider,omitempty" jsonschema:"Owner/creator (e.g. agent, n8n, skill, local)"`
	Location    string         `json:"location,omitempty" jsonschema:"Path, external table name, or URI where the data lives"`
	Description string         `json:"description,omitempty" jsonschema:"What data is stored in this table/source"`
	WhenToUse   string         `json:"when_to_use,omitempty" jsonschema:"Clear trigger guidance telling future agents when to consult this source"`
	FieldSpec   map[string]any `json:"field_spec,omitempty" jsonschema:"Column or field schema description"`
	AccessHint  string         `json:"access_hint,omitempty" jsonschema:"How an agent should read/write this source (CLI, SQL, MCP tool, HTTP)"`
	Meta        map[string]any `json:"meta,omitempty" jsonschema:"Additional provider metadata"`
}

// FilePreview represents an indexed file that lacked frontmatter/summary and
// can be enriched by the host agent via Discover(upsert_target).
type FilePreview struct {
	RootID  string `json:"root_id"`
	RelPath string `json:"rel_path"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
}

// DriftItem captures a detected filesystem change against stored target hashes.
type DriftItem struct {
	TargetID   string `json:"target_id,omitempty"`
	RootID     string `json:"root_id"`
	RelPath    string `json:"rel_path"`
	Kind       string `json:"kind"` // modified | missing | untracked | applied_elsewhere | unreadable | escapes_root
	OldHash    string `json:"old_hash,omitempty"`
	NewHash    string `json:"new_hash,omitempty"`
	ProposalID string `json:"proposal_id,omitempty"`
	Error      string `json:"error,omitempty"`
}

type DiscoverRequest struct {
	Mode                 string         `json:"mode" jsonschema:"register_root, retire_root, presaturate, upsert_target, remove_curation, rename_curation, restore_curation, recompute_ranks, prune_telemetry, check_drift, mark_missing, sync_proposals, repair_store_marker, register_source, update_source, mark_source_dormant, or retire_source"`
	Root                 *RootSpec      `json:"root,omitempty" jsonschema:"Root definition for mode=register_root"`
	RootPaths            []string       `json:"root_paths,omitempty" jsonschema:"Directories to scan during mode=presaturate (optional if roots already registered)"`
	AccessMode           string         `json:"access_mode,omitempty" jsonschema:"Default access_mode for newly registered presaturate roots"`
	RootID               string         `json:"root_id,omitempty" jsonschema:"Target root_id for upsert_target, remove_curation, rename_curation, check_drift, or mark_missing"`
	RelPath              string         `json:"rel_path,omitempty" jsonschema:"Relative file path inside root_id"`
	Role                 string         `json:"role,omitempty" jsonschema:"skill, rule, knowledge, memory, domain, reference, or custom"`
	Scope                string         `json:"scope,omitempty" jsonschema:"Logical scope for indexed target"`
	Title                string         `json:"title,omitempty" jsonschema:"Human-readable title"`
	Summary              string         `json:"summary,omitempty" jsonschema:"Concise summary of the target file"`
	Tags                 []string       `json:"tags,omitempty" jsonschema:"Tags for target search"`
	PromotionPolicy      string         `json:"promotion_policy,omitempty" jsonschema:"Override promotion_policy for this target"`
	// Privileged curation overlay fields (Tier 0 — require guardian/admin/human actor and rejected on default MCP):
	KnowledgeKind        string         `json:"knowledge_kind,omitempty" jsonschema:"Curation: fact_sheet, ledger, design, or note"`
	Volatility           string         `json:"volatility,omitempty" jsonschema:"Curation: evergreen or stateful"`
	CanonicalStatus      string         `json:"canonical_status,omitempty" jsonschema:"Curation: canonical, active, draft, superseded, or archived"`
	SupersededBy         string         `json:"superseded_by,omitempty" jsonschema:"Curation: natural key root_id:rel_path of superseding target"`
	AuthorityWeight      *float64       `json:"authority_weight,omitempty" jsonschema:"Curation: authority multiplier clamped to [0.5, 2.0]"`
	EnrichedSummary      string         `json:"enriched_summary,omitempty" jsonschema:"Curation: LLM-curated high-signal summary"`
	Aliases              []string       `json:"aliases,omitempty" jsonschema:"Curation: replace curated aliases with this list (frontmatter aliases are merged at search time)"`
	AddAliases           []string       `json:"add_aliases,omitempty" jsonschema:"Curation: incrementally add search aliases without replacing existing curated or frontmatter aliases (#231)"`
	VerifiedAt           string         `json:"verified_at,omitempty" jsonschema:"Curation: RFC3339 timestamp of last accuracy verification"`
	MarkEnriched         bool           `json:"mark_enriched,omitempty" jsonschema:"Curation: stamp enriched_hash = current content_hash"`
	ClearAliases         bool           `json:"clear_aliases,omitempty" jsonschema:"Curation: explicitly clear curated aliases"`
	ClearTags            bool           `json:"clear_tags,omitempty" jsonschema:"Curation: explicitly clear curated tags"`
	ClearEnrichedSummary bool           `json:"clear_enriched_summary,omitempty" jsonschema:"Curation: explicitly clear enriched_summary"`
	ClearSupersededBy    bool           `json:"clear_superseded_by,omitempty" jsonschema:"Curation: explicitly clear superseded_by"`
	ClearVerifiedAt      bool           `json:"clear_verified_at,omitempty" jsonschema:"Curation: explicitly clear verified_at"`
	ClearCanonicalStatus bool           `json:"clear_canonical_status,omitempty" jsonschema:"Curation: explicitly clear canonical_status override"`
	ClearRole            bool           `json:"clear_role,omitempty" jsonschema:"Curation: explicitly clear role override"`
	ClearTitle           bool           `json:"clear_title,omitempty" jsonschema:"Curation: explicitly clear title override"`
	ClearSummary         bool           `json:"clear_summary,omitempty" jsonschema:"Curation: explicitly clear summary override"`
	ClearScope           bool           `json:"clear_scope,omitempty" jsonschema:"Curation: explicitly clear scope override"`
	RemoveCuration       bool           `json:"remove_curation,omitempty" jsonschema:"Curation: remove target's entry from curation.yaml (works even if file is deleted)"`
	RenameTo             string         `json:"rename_to,omitempty" jsonschema:"Curation: move target's curation.yaml entry to new rel_path or root_id:rel_path"`
	MergeCuration        bool           `json:"merge_curation,omitempty" jsonschema:"Curation: merge into an existing destination entry on rename_curation instead of failing with conflict"`
	RestoreChangeID      string         `json:"restore_change_id,omitempty" jsonschema:"Curation: change_id from catalog view=curation_history to restore earlier values (#236)"`
	Source           *SourceSpec    `json:"source,omitempty" jsonschema:"External/self-managed table definition for register_source/update_source"`
	SourceID         string         `json:"source_id,omitempty" jsonschema:"Source ID for mark_source_dormant or retire_source"`
	Force            bool           `json:"force,omitempty" jsonschema:"Bypass reuse-first duplicate guard on register_source"`
	IncludeUntracked bool           `json:"include_untracked,omitempty" jsonschema:"Report untracked indexable files during check_drift"`
	ManifestPath     string         `json:"manifest_path,omitempty" jsonschema:"Optional path to write deterministic manifest.json during check_drift"`
	ProposalStoreDir string         `json:"proposal_store_dir,omitempty" jsonschema:"Optional override directory for mode=sync_proposals"`
	MaxDepth         int            `json:"max_depth,omitempty" jsonschema:"Maximum recursion depth for presaturate/check_drift (default 5)"`
	IgnoreGlobs      []string       `json:"ignore_globs,omitempty" jsonschema:"Additional glob patterns to ignore"`
	Actor            string         `json:"actor,omitempty" jsonschema:"Caller identity for audit trail"`
	Options          map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type DiscoverResponse struct {
	Status          string          `json:"status"` // ok | duplicate_detected
	Root            *RootEntry      `json:"root,omitempty"`
	Source          *SourceEntry    `json:"source,omitempty"`
	ExistingSources []SourceEntry   `json:"existing_sources,omitempty"`
	IndexedCount    int             `json:"indexed_count"`
	DriftedCount    int             `json:"drifted_count"`
	SyncedProposals int             `json:"synced_proposals,omitempty"`
	ManifestPath    string          `json:"manifest_path,omitempty"`
	Targets         []TargetSummary `json:"targets,omitempty"`
	Unresolved      []FilePreview   `json:"unresolved,omitempty"`
	Drift           []DriftItem     `json:"drift,omitempty"`
	Meta            map[string]any  `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 5. Reflect — Diagnostic Worklist & Proposal 4-Way Admission
// ---------------------------------------------------------------------------

// DuplicatePair surfaces two active memories in the same scope with high overlap.
type DuplicatePair struct {
	Scope      string     `json:"scope"`
	Similarity float64    `json:"similarity"`
	First      MemoryCard `json:"first"`
	Second     MemoryCard `json:"second"`
}

// PromotionCluster groups high-hit, low-override memories ready for distillation
// into a write_root skill, rule, or knowledge document.
type PromotionCluster struct {
	Scope            string          `json:"scope"`
	Memories         []MemoryCard    `json:"memories"`
	SuggestedTargets []TargetSummary `json:"suggested_targets,omitempty"`
}

// ProposalDraft is submitted via Reflect(mode="propose") using proposal-level
// 4-way admission (ADD, REINFORCE, SUPERSEDE, NOOP).
type ProposalDraft struct {
	ProposalID       string         `json:"proposal_id,omitempty" jsonschema:"Optional caller-chosen ID (e.g. P-20261129-my-fix)"`
	Mode             string         `json:"mode,omitempty" jsonschema:"auto_check (default) or force"`
	Decision         string         `json:"decision,omitempty" jsonschema:"Optional explicit 4-way admission: ADD, REINFORCE, SUPERSEDE, NOOP"`
	TargetProposalID string         `json:"target_proposal_id,omitempty" jsonschema:"Existing proposal_id for REINFORCE or SUPERSEDE"`
	Kind             string         `json:"kind,omitempty" jsonschema:"promote_to_target, file_patch, merge_memories, retire_source, flag_suspect, or custom"`
	ChangeKind       string         `json:"change_kind,omitempty" jsonschema:"File patch kind: add, modify, or delete"`
	RiskClass        string         `json:"risk_class,omitempty" jsonschema:"Policy risk class (e.g. fact_fix, pitfall, skill, delete, role)"`
	Scope            string         `json:"scope,omitempty" jsonschema:"Logical scope (required for ADD unless derived from target_path)"`
	TargetRef        string         `json:"target_ref,omitempty" jsonschema:"Target identifier (e.g. root_id:rel_path, source_id, or memory_id)"`
	TargetPath       string         `json:"target_path,omitempty" jsonschema:"Relative target file path (derived from target_ref if omitted)"`
	BaseSHA          string         `json:"base_sha,omitempty" jsonschema:"SHA-256 of target file when patch was drafted"`
	Signature        string         `json:"signature,omitempty" jsonschema:"Short dedup signature describing the problem/pattern"`
	Summary          string         `json:"summary,omitempty" jsonschema:"One-line description of proposed change"`
	Rationale        string         `json:"rationale,omitempty" jsonschema:"Problem statement and why this change improves capability"`
	Patch            string         `json:"patch,omitempty" jsonschema:"Unified diff patch (git diff format: --- / +++ / @@)"`
	Payload          map[string]any `json:"payload,omitempty" jsonschema:"Structured change payload (e.g. content/append_text, keep_id/supersede_ids)"`
	EvidenceIDs      []string       `json:"evidence_ids,omitempty" jsonschema:"Supporting memory IDs"`
}

// TargetFeedbackInput records lightweight session/guardian usage feedback on a target.
type TargetFeedbackInput struct {
	TargetKey string `json:"target_key,omitempty" jsonschema:"Natural target key 'root_id:rel_path' (preferred)"`
	TargetID  string `json:"target_id,omitempty" jsonschema:"Target ID fallback if target_key is omitted"`
	Signal    string `json:"signal" jsonschema:"adopted (read & used), verified (confirmed accurate), misleading (outdated/wrong), or clear_misleading (clear misleading feedback)"`
	Note      string `json:"note,omitempty" jsonschema:"Optional context note for audit trail"`
}

// VersionConflictGroup groups sibling targets that belong to a version family
// or share a directory with unconfirmed versioned siblings for Guardian review.
type VersionConflictGroup struct {
	FamilyKey     string          `json:"family_key"`
	Reason        string          `json:"reason"` // unconfirmed_family | orphan_versioned_dir | sibling_versions
	SuggestedHead string          `json:"suggested_head,omitempty"`
	Members       []TargetSummary `json:"members"`
}

// QueryStat aggregates recall_logs counts for a normalized query string.
type QueryStat struct {
	Query       string  `json:"query"`
	Count       int     `json:"count"`
	AvgTopScore float64 `json:"avg_top_score"`
	ZeroHits    int     `json:"zero_hits"`
	LastSeenAt  string  `json:"last_seen_at"`
	LastZeroAt  string  `json:"last_zero_at,omitempty"`
}

// TargetAdoptionStat highlights high-impression targets with low adoption or negative feedback.
type TargetAdoptionStat struct {
	TargetKey       string `json:"target_key"`
	Title           string `json:"title"`
	ImpressionCount int    `json:"impression_count"`
	AdoptionCount   int    `json:"adoption_count"`
	NegativeCount   int    `json:"negative_count"`
}

// SearchTelemetrySummary aggregates recall_logs and target_stats for Guardian maintenance.
type SearchTelemetrySummary struct {
	WindowDays         int                  `json:"window_days"`
	TotalQueries       int                  `json:"total_queries"`
	ZeroHitCount       int                  `json:"zero_hit_count"`
	TopQueries         []QueryStat          `json:"top_queries,omitempty"`
	ZeroHitQueries     []QueryStat          `json:"zero_hit_queries,omitempty"`
	LowAdoptionTargets []TargetAdoptionStat `json:"low_adoption_targets,omitempty"`
}

// CurationAnomaly flags orphan curation overlay keys, invalid overlay values, or dangling superseded_by pointers.
type CurationAnomaly struct {
	Kind      string `json:"kind"` // orphan_overlay_key | dangling_superseded_by | invalid_overlay_value | invalid_overlay_yaml
	TargetKey string `json:"target_key"`
	Detail    string `json:"detail"`
}

// DismissalEntry describes a persisted diagnose dismissal with the value seen
// at dismissal time so the finding resurfaces automatically when it worsens (#149).
type DismissalEntry struct {
	Kind      string `json:"kind"`
	Key       string `json:"key"`
	SeenValue string `json:"seen_value,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Actor     string `json:"actor,omitempty"`
	CreatedAt string `json:"created_at"`
}

// DismissInput suppresses, removes (--undo), or lists reviewed diagnose findings (#125, #149, #150).
type DismissInput struct {
	Kind   string `json:"kind,omitempty" jsonschema:"Finding kind: duplicate_pair, override_suspect, missing_target, or zero_hit_query"`
	Key    string `json:"key,omitempty" jsonschema:"Finding identifier: 'memA|memB' for duplicate_pair, memory ID for override_suspect, 'root_id:rel_path' for missing_target, or query text for zero_hit_query"`
	Reason string `json:"reason,omitempty" jsonschema:"Optional rationale recorded in audit log"`
	Undo   bool   `json:"undo,omitempty" jsonschema:"Remove an existing dismissal instead of adding one"`
	List   bool   `json:"list,omitempty" jsonschema:"List active dismissals (optionally filtered by kind)"`
}

// DirectApplyEntry summarizes a direct-applied update recorded in the shared
// proposal_store for post-hoc maintenance audit and LIFO revert (#210).
type DirectApplyEntry struct {
	ProposalID     string   `json:"proposal_id"`
	Actor          string   `json:"actor"`
	Unattributed   bool     `json:"unattributed,omitempty"`
	Case           string   `json:"case"` // direct | actor_allowed | maintenance | human | human_approved | high_confidence
	TargetRef      string   `json:"target_ref"`
	RelPath        string   `json:"rel_path"`
	ChangeKind     string   `json:"change_kind"` // add | modify | delete
	Summary        string   `json:"summary"`
	AddedLines     int      `json:"added_lines"`
	RemovedLines   int      `json:"removed_lines"`
	DiffLines      int      `json:"diff_lines"`
	AppliedAt      string   `json:"applied_at"`
	Status         string   `json:"status"` // applied | reverted
	SnapshotID     string   `json:"snapshot_id,omitempty"`
	HasLaterUpdate bool     `json:"has_later_update"`
	AdvisoryNotes  []string `json:"advisory_notes,omitempty"`
}

// UsageSignal is a cross-machine zero-hit query or target feedback event
// propagated through <proposal_store>/signals/ (#212).
type UsageSignal struct {
	SignalID        string   `json:"signal_id"`
	Kind            string   `json:"kind"` // zero_hit_query | target_feedback
	MachineID       string   `json:"machine_id"`
	Actor           string   `json:"actor"`
	CreatedAt       string   `json:"created_at"`
	Query           string   `json:"query,omitempty"`
	Scope           string   `json:"scope,omitempty"`
	TargetKey       string   `json:"target_key,omitempty"`
	Signal          string   `json:"signal,omitempty"` // misleading | adopted | verified | clear_misleading
	Note            string   `json:"note,omitempty"`
	ContentHash     string   `json:"content_hash,omitempty"`
	CausalClear     bool     `json:"causal_clear,omitempty"`
	ClearsSignalIDs []string `json:"clears_signal_ids,omitempty"`
}

// FoldedQueryCount summarizes compacted zero-hit queries across machines (#212).
type FoldedQueryCount struct {
	Query      string `json:"query"`
	Count      int    `json:"count"`
	LastActor  string `json:"last_actor,omitempty"`
	LastSeenAt string `json:"last_seen_at"`
}

// FoldedTargetCount summarizes compacted target feedback signals across machines (#212).
type FoldedTargetCount struct {
	TargetKey  string `json:"target_key"`
	Signal     string `json:"signal"`
	Count      int    `json:"count"`
	LastActor  string `json:"last_actor,omitempty"`
	LastNote   string `json:"last_note,omitempty"`
	LastSeenAt string `json:"last_seen_at"`
}

// SharedSignalsReport aggregates cross-machine zero-hit queries and misleading
// feedback from <proposal_store>/signals/ (read-only list; #212).
type SharedSignalsReport struct {
	ZeroHitQueries     []UsageSignal       `json:"zero_hit_queries,omitempty"`
	MisleadingFeedback []UsageSignal       `json:"misleading_feedback,omitempty"`
	FoldedQueries      []FoldedQueryCount  `json:"folded_queries,omitempty"`
	FoldedTargets      []FoldedTargetCount `json:"folded_targets,omitempty"`
	SignalFileCount    int                 `json:"signal_file_count"`
}

type ReflectRequest struct {
	Mode     string               `json:"mode,omitempty" jsonschema:"diagnose (default, strictly read-only), propose (4-way proposal admission), feedback (record target adoption/verification/misleading/clear_misleading signal), dismiss (suppress a reviewed diagnose finding), or compact_signals (fold old cross-machine signal files into summary counts)"`
	Scope    string               `json:"scope,omitempty" jsonschema:"Optional scope prefix filter"`
	Tasks    []string             `json:"tasks,omitempty" jsonschema:"Diagnostic checks: stale, duplicates, suspects, promotions, dormant_sources, drift, pending_proposals, direct_applies, shared_signals, unenriched_targets, version_conflicts, stale_stateful, search_telemetry, curation_anomalies (defaults to all)"`
	Since    string               `json:"since,omitempty" jsonschema:"Optional RFC3339 lower bound filter for direct_applies / shared_signals tasks"`
	Proposal *ProposalDraft       `json:"proposal,omitempty" jsonschema:"Proposal draft when mode=propose"`
	Feedback *TargetFeedbackInput `json:"feedback,omitempty" jsonschema:"Target usage/accuracy feedback when mode=feedback"`
	Dismiss  *DismissInput        `json:"dismiss,omitempty" jsonschema:"Finding to dismiss when mode=dismiss"`
	Actor    string               `json:"actor,omitempty" jsonschema:"Caller identity for audit trail and proposal attribution (required non-default worker name like worker-1 on guardian roots so Guardian can review/apply Tier-1 proposals)"`
	Options  map[string]any       `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type ReflectResponse struct {
	Mode                 string                  `json:"mode"`
	Status               string                  `json:"status,omitempty"` // ok | applied | needs_decision | noop
	Action               string                  `json:"action,omitempty"`
	StaleMemories        []MemoryCard            `json:"stale_memories,omitempty"`
	DuplicatePairs       []DuplicatePair         `json:"duplicate_pairs,omitempty"`
	OverrideSuspects     []MemoryCard            `json:"override_suspects,omitempty"`
	PromotionCandidates  []PromotionCluster      `json:"promotion_candidates,omitempty"`
	DormantSources       []SourceEntry           `json:"dormant_sources,omitempty"`
	FileDrift            []DriftItem             `json:"file_drift,omitempty"`
	PendingProposals     []Proposal              `json:"pending_proposals,omitempty"`
	DirectApplies        []DirectApplyEntry      `json:"direct_applies,omitempty"`
	SharedSignals        *SharedSignalsReport    `json:"shared_signals,omitempty"`
	UnenrichedTargets    []TargetSummary         `json:"unenriched_targets,omitempty"`
	VersionConflicts     []VersionConflictGroup  `json:"version_conflicts,omitempty"`
	StaleStatefulTargets []TargetSummary         `json:"stale_stateful_targets,omitempty"`
	SearchTelemetry      *SearchTelemetrySummary `json:"search_telemetry,omitempty"`
	CurationAnomalies    []CurationAnomaly       `json:"curation_anomalies,omitempty"`
	Dismissals           []DismissalEntry        `json:"dismissals,omitempty"`
	FeedbackTarget       *TargetSummary          `json:"feedback_target,omitempty"`
	Proposal             *Proposal               `json:"proposal,omitempty"`
	ProposalCandidates   []Proposal              `json:"proposal_candidates,omitempty"`
	Meta                 map[string]any          `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 7. Write — Unified Single-Call Document Add / Update (#210)
// ---------------------------------------------------------------------------

type WriteRequest struct {
	Actor      string         `json:"actor,omitempty" jsonschema:"Caller identity (in MCP must match session --actor)"`
	RootID     string         `json:"root_id,omitempty" jsonschema:"Optional target root_id (omitted when target_path uses 'root_id:rel_path' or only one writable root exists)"`
	TargetPath string         `json:"target_path" jsonschema:"Target path relative to root (or 'root_id:rel_path')"`
	Content    string         `json:"content,omitempty" jsonschema:"Full new document content (required unless delete=true)"`
	Delete     bool           `json:"delete,omitempty" jsonschema:"Delete the target document (snapshot preserves full content for revert; requires base_sha)"`
	Summary    string         `json:"summary" jsonschema:"One-line summary of the change"`
	Rationale  string         `json:"rationale,omitempty" jsonschema:"Optional longer rationale"`
	BaseSHA    string         `json:"base_sha,omitempty" jsonschema:"SHA-256 of existing file bytes read before editing/deleting (required if file exists; must be omitted if file is new)"`
	Reason     string         `json:"reason,omitempty" jsonschema:"Optional declared bypass reason for review-gated paths: human_approved or high_confidence"`
	DryRun     bool           `json:"dry_run,omitempty" jsonschema:"Evaluate policy, advisory checks, and base check without writing disk, store, or SQLite"`
	Options    map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type WriteResponse struct {
	Outcome          string         `json:"outcome"` // refused | applied | waits_for_approval | waits_for_human
	Case             string         `json:"case,omitempty"` // direct | actor_allowed | maintenance | human | human_approved | high_confidence
	Unattributed     bool           `json:"unattributed,omitempty"`
	ProposalID       string         `json:"proposal_id,omitempty"`
	SnapshotID       string         `json:"snapshot_id,omitempty"`
	RootID           string         `json:"root_id,omitempty"`
	RelPath          string         `json:"rel_path,omitempty"`
	ChangeKind       string         `json:"change_kind,omitempty"` // add | modify | delete
	BaseSHA          string         `json:"base_sha,omitempty"`
	PostSHA          string         `json:"post_sha,omitempty"`
	DiffLines        int            `json:"diff_lines,omitempty"`
	AddedLines       int            `json:"added_lines,omitempty"`
	RemovedLines     int            `json:"removed_lines,omitempty"`
	AdvisoryNotes    []string       `json:"advisory_notes,omitempty"`
	Reason           string         `json:"reason,omitempty"`
	IgnoredReason    string         `json:"ignored_reason,omitempty"`
	WriteBackPending bool           `json:"writeback_pending,omitempty"`
	DryRun           bool           `json:"dry_run,omitempty"`
	Meta             map[string]any `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 8. Watch — Blocking Event-Driven Change Feed for Continuous Maintenance
// ---------------------------------------------------------------------------

// WatchEvent represents one store-level change that wakes a blocked maintenance session.
type WatchEvent struct {
	EventID       string   `json:"event_id"`
	Kind          string   `json:"kind"` // direct_apply | proposal_pending | proposal_updated | proposal_reverted | curation_updated | signal_misleading | signal_zero_hit
	ProposalID    string   `json:"proposal_id,omitempty"`
	TargetRef     string   `json:"target_ref,omitempty"`
	ChangeKind    string   `json:"change_kind,omitempty"` // add | modify | delete
	Actor         string   `json:"actor,omitempty"`
	Case          string   `json:"case,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	AdvisoryNotes []string `json:"advisory_notes,omitempty"`
	CreatedAt     string   `json:"created_at"`
}

type WatchRequest struct {
	Cursor         string   `json:"cursor,omitempty" jsonschema:"Opaque cursor returned by the previous watch call (omit to wait for new events after now; pass '0' to catch up from earliest recorded events)"`
	Kinds          []string `json:"kinds,omitempty" jsonschema:"Optional event kind filter: direct_apply, proposal_pending, proposal_updated, proposal_reverted, curation_updated, signal_misleading, signal_zero_hit"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"Max seconds to block waiting for events (0 = wait indefinitely until context cancelled)"`
	PollIntervalMs int      `json:"poll_interval_ms,omitempty" jsonschema:"Internal store check interval in milliseconds (default 1000, min 50)"`
	Limit          int      `json:"limit,omitempty" jsonschema:"Maximum events returned in one wake-up batch (default 50)"`
}

type WatchResponse struct {
	Status       string         `json:"status"` // events | timed_out | retention_gap
	Events       []WatchEvent   `json:"events,omitempty"`
	NextCursor   string         `json:"next_cursor"`
	TimedOut     bool           `json:"timed_out,omitempty"`
	RetentionGap bool           `json:"retention_gap,omitempty"`
	Meta         map[string]any `json:"meta,omitempty"`
}

// ---------------------------------------------------------------------------
// 6. Resolve — Governance Execution Gate (Human & Guardian Agent)
// ---------------------------------------------------------------------------

type ResolveRequest struct {
	Mode             string         `json:"mode,omitempty" jsonschema:"single (default)"`
	ProposalID       string         `json:"proposal_id,omitempty" jsonschema:"ID of the proposal to approve, reject, or revert"`
	Decision         string         `json:"decision,omitempty" jsonschema:"For mode=single: approve, reject, or revert"`
	ExpectedPatchRev int            `json:"expected_patch_rev,omitempty" jsonschema:"Pin approve/apply to the reviewed patch_rev (required on guardian roots)"`
	ExpectedPatchSHA string         `json:"expected_patch_sha,omitempty" jsonschema:"Pin approve/apply to the reviewed patch_sha (required on guardian roots when a patch exists)"`
	ExpectedPostSHA  string         `json:"expected_post_sha,omitempty" jsonschema:"Pin --allow-fuzzy live apply to the preview_post_sha from --allow-fuzzy --dry-run (required with --allow-fuzzy on live writes)"`
	AllowFuzzy       bool           `json:"allow_fuzzy,omitempty" jsonschema:"Explicitly allow 3-way fuzzy apply when base_sha differs from current target file on guardian roots"`
	DryRun           bool           `json:"dry_run,omitempty" jsonschema:"Evaluate all checks and report outcome without mutating files, DB, or Markdown"`
	SkipSync         bool           `json:"skip_sync,omitempty" jsonschema:"Skip automatic Markdown proposal_store sync before resolve or revert"`
	Force            bool           `json:"force,omitempty" jsonschema:"For decision=revert (human only on guardian roots): bypass status=applied and post_sha divergence checks"`
	AllowProtected   bool           `json:"allow_protected,omitempty" jsonschema:"For decision=approve by configured human actor: explicitly authorize modifying protected or human_only paths"`
	ApplyWrite       bool           `json:"apply_write,omitempty" jsonschema:"For single approve on promote_to_target/file_patch: write directly into confined write_root file"`
	DeclaredReason   string         `json:"declared_reason,omitempty" jsonschema:"For decision=revert on require_review paths: optional declared bypass reason (human_approved or high_confidence)"`
	Reason           string         `json:"reason,omitempty" jsonschema:"Optional resolution or revert note"`
	Actor            string         `json:"actor,omitempty" jsonschema:"Resolver identity (required on guardian roots; only governance.human_actors count as human)"`
	Options          map[string]any `json:"options,omitempty" jsonschema:"Forward-compatible extension options"`
}

type ResolveResponse struct {
	Status      string         `json:"status"` // applied | approved | rejected | reverted | dry_run
	DryRun      bool           `json:"dry_run,omitempty"`
	Proposal    *Proposal      `json:"proposal,omitempty"`
	WrittenPath string         `json:"written_path,omitempty"`
	SnapshotID  string         `json:"snapshot_id,omitempty"`
	AffectedIDs []string       `json:"affected_ids,omitempty"`
	Meta        map[string]any `json:"meta,omitempty"`
}
