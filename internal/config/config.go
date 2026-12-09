package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

// Config represents Sidera's declarative memory.yaml configuration.
// Zero personal or organization-specific paths are hardcoded in defaults.
type Config struct {
	Version         int                  `yaml:"version"`
	Database        DatabaseConfig       `yaml:"database"`
	Server          ServerConfig         `yaml:"server"`
	Search          SearchConfig         `yaml:"search"`
	Lifecycle       LifecycleConfig      `yaml:"lifecycle"`
	Governance      GovernanceConfig     `yaml:"governance,omitempty"`
	Curation        CurationConfig       `yaml:"curation,omitempty"`
	ProposalStore   ProposalStoreConfig  `yaml:"proposal_store"`
	ScanRoots       []RootConfig         `yaml:"scan_roots"`
	WriteRoots      []RootConfig         `yaml:"write_roots"`
	ExternalSources []ExternalSourceConf `yaml:"external_sources"`
	LoadedFrom      string               `yaml:"-"`
}

// GovernanceConfig defines explicit human operator identities so guardian roots
// invert the actor privilege default (#97): only listed human_actors count as
// human; every other actor (including empty, cli, mcp, http) gets guardian rules.
type GovernanceConfig struct {
	HumanActors []string `yaml:"human_actors,omitempty"`
}

// IsHumanActor reports whether actor matches a configured governance.human_actors
// identity (case-insensitive).
func (c Config) IsHumanActor(actor string) bool {
	a := strings.TrimSpace(actor)
	if a == "" {
		return false
	}
	for _, h := range c.Governance.HumanActors {
		if t := strings.TrimSpace(h); t != "" && strings.EqualFold(t, a) {
			return true
		}
	}
	return false
}

// CurationConfig configures the durable YAML overlay file that serves as the
// Source of Truth for human/Guardian target curation metadata (keyed by
// natural target_key "root_id:rel_path") so SQLite remains safely rebuildable.
type CurationConfig struct {
	File string `yaml:"file,omitempty"`
}

type DatabaseConfig struct {
	Path           string `yaml:"path"`
	AllowNetworkFS bool   `yaml:"allow_network_fs,omitempty"`
}

type ServerConfig struct {
	HTTPListen    string `yaml:"http_listen"`
	AuthTokenEnv  string `yaml:"auth_token_env"`
	AdminTokenEnv string `yaml:"admin_token_env"`
}

type SearchConfig struct {
	EnableTrigram          bool    `yaml:"enable_trigram"`
	CatalogMaxTokens       int     `yaml:"catalog_max_tokens"`
	DefaultRecallLimit     int     `yaml:"default_recall_limit"`
	AdoptionBoostWeight    float64 `yaml:"adoption_boost_weight,omitempty"`     // default 0.0 (disabled until feedback coverage is proven)
	RecallLogRetentionDays int     `yaml:"recall_log_retention_days,omitempty"` // default 90
	StatefulStaleDays      int     `yaml:"stateful_stale_days,omitempty"`       // default 90
}

type LifecycleConfig struct {
	EpisodicTTLDays       int     `yaml:"episodic_ttl_days"`
	CandidateTTLDays      int     `yaml:"candidate_ttl_days"`
	DecayLambda           float64 `yaml:"decay_lambda"`
	CandidatePromoteHits  int     `yaml:"candidate_promote_hits,omitempty"`
	PromotionHitThreshold int     `yaml:"promotion_hit_threshold"`
	SourceDormantDays     int     `yaml:"source_dormant_days"`
	OverrideSuspectThresh int     `yaml:"override_suspect_threshold"`
	// GuardianLiveApply gates live Tier 1 file writes on promotion_policy: guardian roots.
	// Off by default in blank-slate configs; set true when enabling Guardian writes.
	GuardianLiveApply bool `yaml:"guardian_live_apply,omitempty"`
	decayLambdaSet    bool
}

// UnmarshalYAML preserves strict KnownFields validation with original YAML line
// numbers and type name ("config.LifecycleConfig", #91) while distinguishing an
// explicitly configured decay_lambda: 0 from an omitted field (#72).
func (l *LifecycleConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("yaml: line %d: cannot unmarshal %s into config.LifecycleConfig", value.Line, value.ShortTag())
	}
	var out LifecycleConfig
	var errs []string
	for i := 0; i+1 < len(value.Content); i += 2 {
		kNode := value.Content[i]
		vNode := value.Content[i+1]
		switch kNode.Value {
		case "episodic_ttl_days":
			if err := vNode.Decode(&out.EpisodicTTLDays); err != nil {
				return err
			}
		case "candidate_ttl_days":
			if err := vNode.Decode(&out.CandidateTTLDays); err != nil {
				return err
			}
		case "decay_lambda":
			if err := vNode.Decode(&out.DecayLambda); err != nil {
				return err
			}
			out.decayLambdaSet = true
		case "candidate_promote_hits":
			if err := vNode.Decode(&out.CandidatePromoteHits); err != nil {
				return err
			}
		case "promotion_hit_threshold":
			if err := vNode.Decode(&out.PromotionHitThreshold); err != nil {
				return err
			}
		case "source_dormant_days":
			if err := vNode.Decode(&out.SourceDormantDays); err != nil {
				return err
			}
		case "override_suspect_threshold":
			if err := vNode.Decode(&out.OverrideSuspectThresh); err != nil {
				return err
			}
		case "guardian_live_apply":
			if err := vNode.Decode(&out.GuardianLiveApply); err != nil {
				return err
			}
		default:
			errs = append(errs, fmt.Sprintf("  line %d: field %s not found in type config.LifecycleConfig", kNode.Line, kNode.Value))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("yaml: unmarshal errors:\n%s", strings.Join(errs, "\n"))
	}
	*l = out
	return nil
}

// ProposalStoreConfig optionally designates a Markdown directory (e.g. on a
// synced or shared volume) as the source of truth for proposals and pre-write
// snapshots, keeping local SQLite rebuildable.
type ProposalStoreConfig struct {
	Dir                      string `yaml:"dir,omitempty"`
	ProposalsSubdir          string `yaml:"proposals_subdir,omitempty"`            // default: "proposals"
	SnapshotsSubdir          string `yaml:"snapshots_subdir,omitempty"`            // default: "snapshots"
	SignalsSubdir            string `yaml:"signals_subdir,omitempty"`              // default: "signals"
	EventsSubdir             string `yaml:"events_subdir,omitempty"`               // default: "events"
	MaxSignalFilesPerMachine int    `yaml:"max_signal_files_per_machine,omitempty"` // default: 16
	ManifestPath             string `yaml:"manifest_path,omitempty"`               // optional default manifest.json output
}

type RoleRuleConfig struct {
	Glob          string `yaml:"glob"`
	Role          string `yaml:"role"`
	Volatility    string `yaml:"volatility,omitempty"`
	KnowledgeKind string `yaml:"knowledge_kind,omitempty"`
}

type RootConfig struct {
	ID              string           `yaml:"id"`
	Path            string           `yaml:"path"`
	AccessMode      string           `yaml:"access_mode,omitempty"`
	DefaultRole     string           `yaml:"default_role,omitempty"`
	PromotionPolicy string           `yaml:"promotion_policy,omitempty"` // human_review | pr_only | auto | read_only | guardian
	PolicyFile      string           `yaml:"policy_file,omitempty"`      // relative or absolute YAML/Markdown-frontmatter policy file (used by guardian roots)
	ExcludePaths    []string         `yaml:"exclude_paths,omitempty"`    // relative path prefixes or /** globs excluded from presaturate & check_drift
	RoleRules       []RoleRuleConfig `yaml:"role_rules,omitempty"`       // first-match-wins path glob -> role/volatility/knowledge_kind rules
}

type ExternalSourceConf struct {
	SourceID    string         `yaml:"source_id"`
	Scope       string         `yaml:"scope"`
	Kind        string         `yaml:"kind"`
	Provider    string         `yaml:"provider,omitempty"`
	Location    string         `yaml:"location"`
	Description string         `yaml:"description"`
	WhenToUse   string         `yaml:"when_to_use"`
	FieldSpec   map[string]any `yaml:"field_spec,omitempty"`
	AccessHint  string         `yaml:"access_hint,omitempty"`
	Meta        map[string]any `yaml:"meta,omitempty"`
}

// Default returns a blank-slate configuration with zero host assumptions.
func Default() Config {
	return Config{
		Version: 1,
		Database: DatabaseConfig{
			Path:           "~/.local/share/sidera/memory.db",
			AllowNetworkFS: false,
		},
		Server: ServerConfig{
			HTTPListen:    "127.0.0.1:8765",
			AuthTokenEnv:  "SIDERA_HTTP_TOKEN",
			AdminTokenEnv: "SIDERA_ADMIN_TOKEN",
		},
		Search: SearchConfig{
			EnableTrigram:          true,
			CatalogMaxTokens:       500,
			DefaultRecallLimit:     8,
			AdoptionBoostWeight:    0.0,
			RecallLogRetentionDays: 90,
			StatefulStaleDays:      90,
		},
		Lifecycle: LifecycleConfig{
			EpisodicTTLDays:       60,
			CandidateTTLDays:      30,
			DecayLambda:           0.015,
			CandidatePromoteHits:  2,
			PromotionHitThreshold: 3,
			SourceDormantDays:     180,
			OverrideSuspectThresh: 2,
			GuardianLiveApply:     false,
		},
		ProposalStore: ProposalStoreConfig{
			ProposalsSubdir:          "proposals",
			SnapshotsSubdir:          "snapshots",
			SignalsSubdir:            "signals",
			EventsSubdir:             "events",
			MaxSignalFilesPerMachine: 16,
		},
		ScanRoots:       []RootConfig{},
		WriteRoots:      []RootConfig{},
		ExternalSources: []ExternalSourceConf{},
	}
}

// Load reads memory.yaml if present, falling back to Default(), and applies
// environment variable overrides (SIDERA_CONFIG, SIDERA_DB, SIDERA_ALLOW_NETWORK_FS).
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = os.Getenv("SIDERA_CONFIG")
	}
	if path == "" {
		if _, err := os.Stat("memory.yaml"); err == nil {
			path = "memory.yaml"
		}
	}

	if path == "" && (strings.EqualFold(os.Getenv("SIDERA_REQUIRE_CONFIG"), "true") || os.Getenv("SIDERA_REQUIRE_CONFIG") == "1") {
		return cfg, fmt.Errorf("%w: SIDERA_REQUIRE_CONFIG is set but no memory.yaml config file was found (pass -c or set SIDERA_CONFIG)", memory.ErrInvalidInput)
	}

	if path != "" {
		expanded, err := ExpandPath(path)
		if err != nil {
			return cfg, fmt.Errorf("%w: expand config path: %v", memory.ErrInvalidInput, err)
		}
		data, err := os.ReadFile(expanded)
		if err != nil {
			return cfg, fmt.Errorf("%w: read config %q: %v", memory.ErrInvalidInput, expanded, err)
		}
		if len(bytes.TrimSpace(data)) > 0 {
			dec := yaml.NewDecoder(bytes.NewReader(data))
			dec.KnownFields(true)
			if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
				return cfg, fmt.Errorf("%w: parse config %q: %v", memory.ErrInvalidInput, expanded, err)
			}
		}
		if abs, aerr := filepath.Abs(expanded); aerr == nil {
			cfg.LoadedFrom = abs
		} else {
			cfg.LoadedFrom = expanded
		}
		// #139: Resolve relative paths declared in memory.yaml against the config
		// file's directory so running sidera from another CWD never reads or writes
		// a second database, curation overlay, proposal store, or policy file.
		resolveConfigRelativePaths(&cfg, filepath.Dir(cfg.LoadedFrom))
	}

	if envDB := os.Getenv("SIDERA_DB"); envDB != "" {
		cfg.Database.Path = envDB
	}
	if strings.EqualFold(os.Getenv("SIDERA_ALLOW_NETWORK_FS"), "true") || os.Getenv("SIDERA_ALLOW_NETWORK_FS") == "1" {
		cfg.Database.AllowNetworkFS = true
	}

	normalize(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks declarative root policies, duplicate root IDs/paths,
// overlapping writable roots, root enum values, and external source specs so
// typos or invalid config fail loudly on load with exit code 2 (#175, #183, #187).
func (c Config) Validate() error {
	validPolicies := map[string]bool{
		"guardian":     true,
		"human_review": true,
		"pr_only":      true,
		"read_only":    true,
		"auto":         true,
	}
	validAccessModes := map[string]bool{
		"scan_only":    true,
		"write_target": true,
		"read_write":   true,
	}
	validRoles := map[string]bool{
		"skill":     true,
		"rule":      true,
		"knowledge": true,
		"memory":    true,
		"domain":    true,
		"reference": true,
		"custom":    true,
	}
	validSourceKinds := map[string]bool{
		"sqlite":         true,
		"n8n_table":      true,
		"csv":            true,
		"json":           true,
		"markdown_table": true,
		"http_api":       true,
		"custom":         true,
	}
	srcPrefix := ""
	if strings.TrimSpace(c.LoadedFrom) != "" {
		srcPrefix = fmt.Sprintf("config %q: ", c.LoadedFrom)
	}

	type rootEntryRef struct {
		label      string
		id         string
		resolved   string
		accessMode string
	}
	var allRoots []rootEntryRef
	appendRoots := func(section string, list []RootConfig, defaultMode string) error {
		for i, r := range list {
			label := fmt.Sprintf("%s[%d]", section, i)
			if strings.TrimSpace(r.Path) == "" {
				return fmt.Errorf("%w: %s%s (id=%q) has empty path", memory.ErrInvalidInput, srcPrefix, label, r.ID)
			}
			am := strings.TrimSpace(r.AccessMode)
			if am != "" && !validAccessModes[am] {
				return fmt.Errorf("%w: %sinvalid access_mode %q on %s (id=%q; expected scan_only, write_target, or read_write)", memory.ErrInvalidInput, srcPrefix, r.AccessMode, label, r.ID)
			}
			effMode := am
			if effMode == "" {
				effMode = defaultMode
			}
			dr := strings.TrimSpace(r.DefaultRole)
			if dr != "" && !validRoles[dr] {
				return fmt.Errorf("%w: %sinvalid default_role %q on %s (id=%q; expected skill, rule, knowledge, memory, domain, reference, or custom)", memory.ErrInvalidInput, srcPrefix, r.DefaultRole, label, r.ID)
			}
			p := strings.ToLower(strings.TrimSpace(r.PromotionPolicy))
			if p != "" && !validPolicies[p] {
				return fmt.Errorf("%w: %sinvalid promotion_policy %q on root %q (expected guardian, human_review, pr_only, read_only, or auto)", memory.ErrInvalidInput, srcPrefix, r.PromotionPolicy, r.ID)
			}
			resolved, err := resolveValidationPath(r.Path)
			if err != nil {
				return fmt.Errorf("%w: %sresolve path %q on %s (id=%q): %v", memory.ErrInvalidInput, srcPrefix, r.Path, label, r.ID, err)
			}
			allRoots = append(allRoots, rootEntryRef{
				label:      label,
				id:         strings.TrimSpace(r.ID),
				resolved:   resolved,
				accessMode: effMode,
			})
		}
		return nil
	}
	if err := appendRoots("scan_roots", c.ScanRoots, "scan_only"); err != nil {
		return err
	}
	if err := appendRoots("write_roots", c.WriteRoots, "read_write"); err != nil {
		return err
	}

	// #183: Reject duplicate root IDs and duplicate resolved paths across
	// scan_roots and write_roots (naming both entries).
	seenIDs := make(map[string]rootEntryRef, len(allRoots))
	seenPaths := make(map[string]rootEntryRef, len(allRoots))
	var writableRoots []rootEntryRef
	for _, rr := range allRoots {
		if rr.id != "" {
			idKey := strings.ToLower(rr.id)
			if prev, exists := seenIDs[idKey]; exists {
				return fmt.Errorf("%w: %sduplicate root id %q declared in %s (%s) and %s (%s)",
					memory.ErrInvalidInput, srcPrefix, rr.id, prev.label, prev.resolved, rr.label, rr.resolved)
			}
			seenIDs[idKey] = rr
		}
		if prev, exists := seenPaths[rr.resolved]; exists {
			return fmt.Errorf("%w: %sduplicate root path %q declared in %s (id=%q) and %s (id=%q)",
				memory.ErrInvalidInput, srcPrefix, rr.resolved, prev.label, prev.id, rr.label, rr.id)
		}
		seenPaths[rr.resolved] = rr
		if rr.accessMode != "scan_only" {
			writableRoots = append(writableRoots, rr)
		}
	}

	// #187: Reject overlapping writable roots at config validation time (exit 2).
	for i := 0; i < len(writableRoots); i++ {
		for j := i + 1; j < len(writableRoots); j++ {
			a, b := writableRoots[i], writableRoots[j]
			if isSubpathOf(a.resolved, b.resolved) || isSubpathOf(b.resolved, a.resolved) {
				return fmt.Errorf("%w: %soverlapping writable roots rejected: %s (id=%q, %s) overlaps %s (id=%q, %s)",
					memory.ErrInvalidInput, srcPrefix, a.label, a.id, a.resolved, b.label, b.id, b.resolved)
			}
		}
	}

	// #187: Validate external_sources specs at config load time (exit 2).
	seenSources := make(map[string]int, len(c.ExternalSources))
	for i, s := range c.ExternalSources {
		label := fmt.Sprintf("external_sources[%d]", i)
		sid := strings.TrimSpace(s.SourceID)
		if sid == "" {
			return fmt.Errorf("%w: %s%s source_id is required", memory.ErrInvalidInput, srcPrefix, label)
		}
		if prevIdx, dup := seenSources[sid]; dup {
			return fmt.Errorf("%w: %sduplicate external source_id %q in external_sources[%d] and %s", memory.ErrInvalidInput, srcPrefix, sid, prevIdx, label)
		}
		seenSources[sid] = i
		if strings.TrimSpace(s.Scope) == "" {
			return fmt.Errorf("%w: %s%s (source_id=%q) scope is required", memory.ErrInvalidInput, srcPrefix, label, sid)
		}
		if k := strings.TrimSpace(s.Kind); k != "" && !validSourceKinds[k] {
			return fmt.Errorf("%w: %sinvalid source kind %q on %s (source_id=%q; expected sqlite, n8n_table, csv, json, markdown_table, http_api, or custom)", memory.ErrInvalidInput, srcPrefix, s.Kind, label, sid)
		}
		if strings.TrimSpace(s.Location) == "" {
			return fmt.Errorf("%w: %s%s (source_id=%q) location is required", memory.ErrInvalidInput, srcPrefix, label, sid)
		}
		if strings.TrimSpace(s.Description) == "" {
			return fmt.Errorf("%w: %s%s (source_id=%q) description is required", memory.ErrInvalidInput, srcPrefix, label, sid)
		}
	}
	return nil
}

func resolveValidationPath(raw string) (string, error) {
	abs, err := ExpandPath(raw)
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
	return filepath.Clean(abs), nil
}

func isSubpathOf(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveRelativePath(baseDir, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || p == ":memory:" || strings.HasPrefix(p, "file:") || filepath.IsAbs(p) || p == "~" || strings.HasPrefix(p, "~/") {
		return raw
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func resolveConfigRelativePaths(cfg *Config, cfgDir string) {
	if strings.TrimSpace(cfgDir) == "" {
		return
	}
	cfg.Database.Path = resolveRelativePath(cfgDir, cfg.Database.Path)
	cfg.Curation.File = resolveRelativePath(cfgDir, cfg.Curation.File)
	cfg.ProposalStore.Dir = resolveRelativePath(cfgDir, cfg.ProposalStore.Dir)
	cfg.ProposalStore.ManifestPath = resolveRelativePath(cfgDir, cfg.ProposalStore.ManifestPath)

	resolveRoot := func(r *RootConfig) {
		r.Path = resolveRelativePath(cfgDir, r.Path)
		pf := strings.TrimSpace(r.PolicyFile)
		if pf == "" || filepath.IsAbs(pf) || pf == "~" || strings.HasPrefix(pf, "~/") {
			return
		}
		// Explicit ./ or ../ relative paths in memory.yaml always anchor to cfgDir (#139b).
		if strings.HasPrefix(pf, "./") || strings.HasPrefix(pf, "../") || pf == ".." {
			r.PolicyFile = filepath.Clean(filepath.Join(cfgDir, pf))
			return
		}
		// Plain relative names (e.g. "policy.yaml"): prefer cfgDir if present there,
		// else keep root-relative if present inside the root directory, else anchor to cfgDir.
		cfgCand := filepath.Clean(filepath.Join(cfgDir, pf))
		if _, err := os.Stat(cfgCand); err == nil {
			r.PolicyFile = cfgCand
			return
		}
		if r.Path != "" {
			if rootExp, err := ExpandPath(r.Path); err == nil {
				if _, err := os.Stat(filepath.Join(rootExp, pf)); err == nil {
					return
				}
			}
		}
		r.PolicyFile = cfgCand
	}
	for i := range cfg.ScanRoots {
		resolveRoot(&cfg.ScanRoots[i])
	}
	for i := range cfg.WriteRoots {
		resolveRoot(&cfg.WriteRoots[i])
	}
}

func normalize(cfg *Config) {
	def := Default()
	if cfg.Version == 0 {
		cfg.Version = def.Version
	}
	if cfg.Database.Path == "" {
		cfg.Database.Path = def.Database.Path
	}
	if cfg.Server.HTTPListen == "" {
		cfg.Server.HTTPListen = def.Server.HTTPListen
	}
	if cfg.Server.AuthTokenEnv == "" {
		cfg.Server.AuthTokenEnv = def.Server.AuthTokenEnv
	}
	if cfg.Server.AdminTokenEnv == "" {
		cfg.Server.AdminTokenEnv = def.Server.AdminTokenEnv
	}
	if cfg.Search.CatalogMaxTokens <= 0 {
		cfg.Search.CatalogMaxTokens = def.Search.CatalogMaxTokens
	}
	if cfg.Search.DefaultRecallLimit <= 0 {
		cfg.Search.DefaultRecallLimit = def.Search.DefaultRecallLimit
	}
	if cfg.Search.AdoptionBoostWeight < 0 {
		cfg.Search.AdoptionBoostWeight = 0
	}
	if cfg.Search.RecallLogRetentionDays <= 0 {
		cfg.Search.RecallLogRetentionDays = def.Search.RecallLogRetentionDays
	}
	if cfg.Search.StatefulStaleDays <= 0 {
		cfg.Search.StatefulStaleDays = def.Search.StatefulStaleDays
	}
	if cfg.Lifecycle.EpisodicTTLDays <= 0 {
		cfg.Lifecycle.EpisodicTTLDays = def.Lifecycle.EpisodicTTLDays
	}
	if cfg.Lifecycle.CandidateTTLDays <= 0 {
		cfg.Lifecycle.CandidateTTLDays = def.Lifecycle.CandidateTTLDays
	}
	if cfg.Lifecycle.DecayLambda < 0 || (!cfg.Lifecycle.decayLambdaSet && cfg.Lifecycle.DecayLambda == 0) {
		cfg.Lifecycle.DecayLambda = def.Lifecycle.DecayLambda
	}
	if cfg.Lifecycle.CandidatePromoteHits <= 0 {
		cfg.Lifecycle.CandidatePromoteHits = def.Lifecycle.CandidatePromoteHits
	}
	if cfg.Lifecycle.PromotionHitThreshold <= 0 {
		cfg.Lifecycle.PromotionHitThreshold = def.Lifecycle.PromotionHitThreshold
	}
	if cfg.Lifecycle.SourceDormantDays <= 0 {
		cfg.Lifecycle.SourceDormantDays = def.Lifecycle.SourceDormantDays
	}
	if cfg.Lifecycle.OverrideSuspectThresh <= 0 {
		cfg.Lifecycle.OverrideSuspectThresh = def.Lifecycle.OverrideSuspectThresh
	}
	if cfg.ProposalStore.ProposalsSubdir == "" {
		cfg.ProposalStore.ProposalsSubdir = def.ProposalStore.ProposalsSubdir
	}
	if cfg.ProposalStore.SnapshotsSubdir == "" {
		cfg.ProposalStore.SnapshotsSubdir = def.ProposalStore.SnapshotsSubdir
	}
	if cfg.ProposalStore.SignalsSubdir == "" {
		cfg.ProposalStore.SignalsSubdir = def.ProposalStore.SignalsSubdir
	}
	if cfg.ProposalStore.EventsSubdir == "" {
		cfg.ProposalStore.EventsSubdir = def.ProposalStore.EventsSubdir
	}
	if cfg.ProposalStore.MaxSignalFilesPerMachine <= 0 {
		cfg.ProposalStore.MaxSignalFilesPerMachine = def.ProposalStore.MaxSignalFilesPerMachine
	}
	for i := range cfg.ScanRoots {
		if cfg.ScanRoots[i].AccessMode == "" {
			cfg.ScanRoots[i].AccessMode = "scan_only"
		}
		if cfg.ScanRoots[i].DefaultRole == "" {
			cfg.ScanRoots[i].DefaultRole = "reference"
		}
		if cfg.ScanRoots[i].PromotionPolicy == "" {
			cfg.ScanRoots[i].PromotionPolicy = "read_only"
		}
	}
	for i := range cfg.WriteRoots {
		if cfg.WriteRoots[i].AccessMode == "" {
			cfg.WriteRoots[i].AccessMode = "read_write"
		}
		if cfg.WriteRoots[i].DefaultRole == "" {
			cfg.WriteRoots[i].DefaultRole = "knowledge"
		}
		if cfg.WriteRoots[i].PromotionPolicy == "" {
			cfg.WriteRoots[i].PromotionPolicy = "human_review"
		}
	}
}

// WriteYAML writes cfg to path atomically, creating parent directories if needed.
func WriteYAML(path string, cfg Config) error {
	expanded, err := ExpandPath(path)
	if err != nil {
		return err
	}
	if err := fsutil.EnsureDir(filepath.Dir(expanded), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal yaml: %w", err)
	}
	return fsutil.AtomicWriteFile(expanded, data, 0o644)
}

// ExpandPath expands a leading "~/" to the current user's home directory and
// returns a clean absolute path.
func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("abs path %q: %w", p, err)
	}
	return filepath.Clean(abs), nil
}
