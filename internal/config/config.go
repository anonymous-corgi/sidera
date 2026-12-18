package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"gopkg.in/yaml.v3"
)

const (
	DefaultHome          = "/google/data/rw/teams/payments-platform/bender/korgi"
	DefaultConfigName    = "sidera.yaml"
	DefaultBackupDir     = ".sidera/backup"
	DefaultBackupKeep    = 10
	DefaultMaxFileBytes  = int64(1048576) // 1 MiB
	DefaultAutoScan      = 5 * time.Minute
	MinAutoScan          = 10 * time.Second
	DefaultScanWorkers   = 16
	SchemaVersion        = 604
	MigrationDocHintPath = "docs/migrating-from-0.5.md"
)

var (
	ErrInvalidConfig = errors.New("invalid config")
	validRootIDRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	dbSlugRe         = regexp.MustCompile(`[^a-z0-9._-]+`)
	legacyV05Keys    = map[string]bool{
		"write_roots": true, "scan_roots": true, "proposal_store": true, "governance": true, "lifecycle": true,
		"curation": true, "external_sources": true, "version": true, "server": true, "search": true,
	}
	validRoles = map[string]bool{
		"skill": true, "rule": true, "knowledge": true, "memory": true, "domain": true, "reference": true, "custom": true,
	}
	validVolatilities = map[string]bool{"evergreen": true, "stateful": true}
	validKinds        = map[string]bool{"": true, "fact_sheet": true, "ledger": true, "design": true, "note": true}
)

// IsValidRootID reports whether id matches [A-Za-z0-9._-]+ and is not "." or "..".
func IsValidRootID(id string) bool {
	return id != "" && id != "." && id != ".." && validRootIDRe.MatchString(id)
}

// Duration is a YAML-friendly time.Duration accepting Go durations and "0"/0.
type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }
func (d Duration) MarshalYAML() (any, error) {
	if d == 0 {
		return "0", nil
	}
	return time.Duration(d).String(), nil
}
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	raw := strings.TrimSpace(value.Value)
	if raw == "" || raw == "0" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q: %w", value.Line, raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// RoleRuleConfig maps a root-relative glob (first-match-wins) to role/kind/volatility defaults.
type RoleRuleConfig struct {
	Glob          string `yaml:"glob" json:"glob"`
	Role          string `yaml:"role" json:"role"`
	Volatility    string `yaml:"volatility,omitempty" json:"volatility,omitempty"`
	KnowledgeKind string `yaml:"knowledge_kind,omitempty" json:"knowledge_kind,omitempty"`
}

type Config struct {
	Home           string       `yaml:"home,omitempty"`
	Database       string       `yaml:"database,omitempty"`
	ScanWorkers    int          `yaml:"scan_workers,omitempty"`
	Roots          []RootConfig `yaml:"roots"`
	Backup         BackupConfig `yaml:"backup"`
	LoadedFrom     string       `yaml:"-"`
	HomeOverride   string       `yaml:"-"`
	scanWorkersSet bool
}

type RootConfig struct {
	ID          string           `yaml:"id"`
	Path        string           `yaml:"path"`
	DefaultRole string           `yaml:"default_role,omitempty"`
	Exclude     []string         `yaml:"exclude,omitempty"`
	RoleRules   []RoleRuleConfig `yaml:"role_rules,omitempty"`
}

type BackupConfig struct {
	Dir          string   `yaml:"dir,omitempty"`
	Keep         int      `yaml:"keep"`
	MaxFileBytes int64    `yaml:"max_file_bytes,omitempty"`
	AutoScan     Duration `yaml:"auto_scan"`
	Disabled     bool     `yaml:"disabled,omitempty"`
	keepSet      bool
	autoScanSet  bool
}

func (b *BackupConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: backup must be a YAML mapping", value.Line)
	}
	var out BackupConfig
	seen := make(map[string]bool, len(value.Content)/2)
	for i := 0; i+1 < len(value.Content); i += 2 {
		k, v := value.Content[i], value.Content[i+1]
		if seen[k.Value] {
			return fmt.Errorf("line %d: duplicate field %q in backup", k.Line, k.Value)
		}
		seen[k.Value] = true
		var dst any
		switch k.Value {
		case "dir":
			dst = &out.Dir
		case "keep":
			dst, out.keepSet = &out.Keep, true
		case "max_file_bytes":
			dst = &out.MaxFileBytes
		case "auto_scan":
			dst, out.autoScanSet = &out.AutoScan, true
		case "disabled":
			dst = &out.Disabled
		default:
			return fmt.Errorf("line %d: unknown field %q in backup", k.Line, k.Value)
		}
		if err := v.Decode(dst); err != nil {
			return err
		}
	}
	*b = out
	return nil
}

type LoadOptions struct {
	ConfigPath string
	HomeDir    string
}

func Default() Config {
	return Config{
		Home:        DefaultHome,
		ScanWorkers: DefaultScanWorkers,
		Roots:       []RootConfig{},
		Backup: BackupConfig{
			Dir: DefaultBackupDir, Keep: DefaultBackupKeep,
			MaxFileBytes: DefaultMaxFileBytes, AutoScan: Duration(DefaultAutoScan),
			keepSet: true, autoScanSet: true,
		},
	}
}

// Starter returns a minimal config suitable for `sidera init` (omits home unless
// explicitly requested, and omits database so the per-home default is used).
func Starter(explicitHome string) Config {
	cfg := Default()
	cfg.Home = strings.TrimSpace(explicitHome)
	cfg.ScanWorkers = 0
	return cfg
}

// DefaultDBPathForHome derives a unique local SQLite cache path from the canonical home path.
func DefaultDBPathForHome(home string) string {
	canon := filepath.Clean(home)
	if rp, _ := fsutil.ResolveRootPath(home); rp != "" {
		canon = rp
	}
	base := strings.ToLower(filepath.Base(canon))
	slug := strings.Trim(dbSlugRe.ReplaceAllString(base, "-"), "-.")
	if slug == "" {
		slug = "home"
	}
	sum := sha256.Sum256([]byte(canon))
	return fmt.Sprintf("~/.local/share/sidera/%s-%s-s%d.db", slug, hex.EncodeToString(sum[:4]), SchemaVersion)
}

func resolvePath(baseDir, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	exp, err := fsutil.ExpandPath(s)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(exp) {
		if baseDir != "" {
			exp = filepath.Join(baseDir, exp)
		} else if abs, aerr := filepath.Abs(exp); aerr == nil {
			exp = abs
		}
	}
	return filepath.Clean(exp), nil
}

// ResolveHomeAndConfig computes (homeDir, configPath) using:
//   - config path: --config > --home/sidera.yaml > SIDERA_CONFIG > SIDERA_HOME/sidera.yaml > DefaultHome/sidera.yaml
//   - home fallback (before reading file): --home > SIDERA_HOME > dir(configPath)
func ResolveHomeAndConfig(opts LoadOptions) (string, string, error) {
	flagCfg, flagHome := strings.TrimSpace(opts.ConfigPath), strings.TrimSpace(opts.HomeDir)
	envCfg, envHome := strings.TrimSpace(os.Getenv("SIDERA_CONFIG")), strings.TrimSpace(os.Getenv("SIDERA_HOME"))
	expand := func(label, raw string) (string, error) {
		p, err := resolvePath("", raw)
		if err != nil {
			return "", fmt.Errorf("%w: expand %s %q: %v", ErrInvalidConfig, label, raw, err)
		}
		return p, nil
	}

	var cfgPath string
	var err error
	switch {
	case flagCfg != "":
		cfgPath, err = expand("config", flagCfg)
	case flagHome != "":
		if cfgPath, err = expand("home", flagHome); err == nil {
			cfgPath = filepath.Join(cfgPath, DefaultConfigName)
		}
	case envCfg != "":
		cfgPath, err = expand("SIDERA_CONFIG", envCfg)
	case envHome != "":
		if cfgPath, err = expand("SIDERA_HOME", envHome); err == nil {
			cfgPath = filepath.Join(cfgPath, DefaultConfigName)
		}
	default:
		cfgPath = filepath.Join(DefaultHome, DefaultConfigName)
	}
	if err != nil {
		return "", "", err
	}

	homeFallback := filepath.Dir(cfgPath)
	if flagHome != "" {
		if homeFallback, err = expand("home", flagHome); err != nil {
			return "", "", err
		}
	} else if envHome != "" {
		if homeFallback, err = expand("SIDERA_HOME", envHome); err != nil {
			return "", "", err
		}
	}
	return homeFallback, cfgPath, nil
}

// Load reads sidera.yaml, enforces home precedence (--home > SIDERA_HOME > file home > config dir/default),
// rejects legacy v0.5 keys/shapes, normalizes paths, and validates.
func Load(opts LoadOptions) (Config, error) {
	homeFallback, cfgPath, err := ResolveHomeAndConfig(opts)
	if err != nil {
		return Config{}, err
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return Config{}, fmt.Errorf("%w: read config %q: %v", ErrInvalidConfig, cfgPath, err)
	}

	var cfg Config
	if err := decodeStrictV2(data, cfgPath, &cfg); err != nil {
		return Config{}, err
	}
	cfg.LoadedFrom = cfgPath

	// Uniform home precedence: --home > SIDERA_HOME > file home: > dir(cfgPath).
	if flagHome := strings.TrimSpace(opts.HomeDir); flagHome != "" {
		cfg.Home, cfg.HomeOverride = homeFallback, flagHome
	} else if envHome := strings.TrimSpace(os.Getenv("SIDERA_HOME")); envHome != "" {
		cfg.Home = homeFallback
	} else if strings.TrimSpace(cfg.Home) == "" {
		cfg.Home = filepath.Dir(cfgPath)
	} else if h, herr := resolvePath(filepath.Dir(cfgPath), cfg.Home); herr != nil {
		return Config{}, fmt.Errorf("%w: expand home %q: %v", ErrInvalidConfig, cfg.Home, herr)
	} else {
		cfg.Home = h
	}

	if envDB := strings.TrimSpace(os.Getenv("SIDERA_DB")); envDB != "" {
		cfg.Database = envDB
	}
	if err := cfg.Normalize(); err != nil {
		return Config{}, err
	}
	return cfg, cfg.Validate()
}

func decodeStrictV2(data []byte, cfgPath string, cfg *Config) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%w: parse config %q: %v", ErrInvalidConfig, cfgPath, err)
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		var legacy []string
		m := doc.Content[0]
		for i := 0; i+1 < len(m.Content); i += 2 {
			k, v := strings.TrimSpace(m.Content[i].Value), m.Content[i+1]
			if k == "scan_workers" {
				cfg.scanWorkersSet = true
			}
			if legacyV05Keys[k] {
				legacy = append(legacy, k)
			} else if k == "database" && v.Kind == yaml.MappingNode {
				legacy = append(legacy, "database (mapping; v0.6 uses a string path)")
			}
		}
		if len(legacy) > 0 {
			sort.Strings(legacy)
			return fmt.Errorf("%w: config %q uses legacy v0.5 key(s) [%s]; v0.6.0 uses home, database, roots, and backup — see %s",
				ErrInvalidConfig, cfgPath, strings.Join(legacy, ", "), MigrationDocHintPath)
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: parse config %q: %v", ErrInvalidConfig, cfgPath, err)
	}
	return nil
}

// Normalize applies per-field defaults and resolves relative paths against Home.
func (c *Config) Normalize() error {
	if strings.TrimSpace(c.Home) == "" {
		c.Home = DefaultHome
	}
	var err error
	if c.Home, err = resolvePath("", c.Home); err != nil {
		return fmt.Errorf("%w: expand home: %v", ErrInvalidConfig, err)
	}
	if strings.EqualFold(strings.TrimSpace(c.Database), ":memory:") {
		return fmt.Errorf("%w: in-memory database (:memory:) is not supported; configure a local file path", ErrInvalidConfig)
	}
	if strings.TrimSpace(c.Database) == "" {
		c.Database = DefaultDBPathForHome(c.Home)
	}
	if c.Database, err = resolvePath(c.Home, c.Database); err != nil {
		return fmt.Errorf("%w: resolve database: %v", ErrInvalidConfig, err)
	}

	if c.ScanWorkers == 0 && !c.scanWorkersSet {
		c.ScanWorkers = DefaultScanWorkers
	}
	if strings.TrimSpace(c.Backup.Dir) == "" {
		c.Backup.Dir = DefaultBackupDir
	}
	if c.Backup.Disabled {
		c.Backup.Keep = 0
	} else if c.Backup.Keep == 0 && !c.Backup.keepSet {
		c.Backup.Keep = DefaultBackupKeep
	}
	if c.Backup.MaxFileBytes == 0 {
		c.Backup.MaxFileBytes = DefaultMaxFileBytes
	}
	if c.Backup.AutoScan == 0 && !c.Backup.autoScanSet {
		c.Backup.AutoScan = Duration(DefaultAutoScan)
	}
	if c.Backup.Dir, err = resolvePath(c.Home, c.Backup.Dir); err != nil {
		return fmt.Errorf("%w: resolve backup.dir: %v", ErrInvalidConfig, err)
	}

	for i := range c.Roots {
		c.Roots[i].ID = strings.TrimSpace(c.Roots[i].ID)
		c.Roots[i].DefaultRole = strings.ToLower(strings.TrimSpace(c.Roots[i].DefaultRole))
		if c.Roots[i].DefaultRole == "" {
			c.Roots[i].DefaultRole = "reference"
		}
		if strings.TrimSpace(c.Roots[i].Path) != "" {
			if c.Roots[i].Path, err = resolvePath(c.Home, c.Roots[i].Path); err != nil {
				return fmt.Errorf("%w: resolve roots[%d].path: %v", ErrInvalidConfig, i, err)
			}
		}
		for j := range c.Roots[i].RoleRules {
			rr := &c.Roots[i].RoleRules[j]
			rr.Glob = strings.TrimSpace(rr.Glob)
			rr.Role = strings.ToLower(strings.TrimSpace(rr.Role))
			rr.Volatility = strings.ToLower(strings.TrimSpace(rr.Volatility))
			rr.KnowledgeKind = strings.ToLower(strings.TrimSpace(rr.KnowledgeKind))
		}
	}
	return nil
}

// Validate checks roots, IDs, overlapping paths, roles, role_rules, and backup settings.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Home) == "" || strings.TrimSpace(c.Database) == "" {
		return fmt.Errorf("%w: home and database must not be empty", ErrInvalidConfig)
	}
	if c.ScanWorkers < 1 {
		return fmt.Errorf("%w: scan_workers must be >= 1 (got %d)", ErrInvalidConfig, c.ScanWorkers)
	}
	if c.Backup.Keep < 0 || c.Backup.Keep == 1 {
		return fmt.Errorf("%w: backup.keep must be 0 (disabled) or >= 2 (got %d)", ErrInvalidConfig, c.Backup.Keep)
	}
	if c.Backup.MaxFileBytes < 0 || c.Backup.AutoScan < 0 {
		return fmt.Errorf("%w: backup max_file_bytes and auto_scan must be >= 0", ErrInvalidConfig)
	}
	if c.Backup.AutoScan != 0 && c.Backup.AutoScan.Duration() < MinAutoScan {
		return fmt.Errorf("%w: backup.auto_scan must be 0 (disabled) or >= %s (got %s)", ErrInvalidConfig, MinAutoScan, c.Backup.AutoScan.Duration())
	}

	seenIDs := make(map[string]bool, len(c.Roots))
	type resolvedRoot struct{ id, path string }
	resolvedRoots := make([]resolvedRoot, 0, len(c.Roots))

	for i, r := range c.Roots {
		if !IsValidRootID(r.ID) {
			return fmt.Errorf("%w: roots[%d].id %q must match [A-Za-z0-9._-]+ (and not '.' or '..')", ErrInvalidConfig, i, r.ID)
		}
		if seenIDs[strings.ToLower(r.ID)] {
			return fmt.Errorf("%w: duplicate root id %q", ErrInvalidConfig, r.ID)
		}
		seenIDs[strings.ToLower(r.ID)] = true
		if strings.TrimSpace(r.Path) == "" {
			return fmt.Errorf("%w: root %q has empty path", ErrInvalidConfig, r.ID)
		}
		resolved := r.Path
		if rp, _ := fsutil.ResolveRootPath(r.Path); rp != "" {
			resolved = rp
		}
		for _, prev := range resolvedRoots {
			if resolved == prev.path || fsutil.IsUnderDir(prev.path, resolved) || fsutil.IsUnderDir(resolved, prev.path) {
				return fmt.Errorf("%w: overlapping root paths %q (%q) and %q (%q)", ErrInvalidConfig, prev.id, prev.path, r.ID, resolved)
			}
		}
		resolvedRoots = append(resolvedRoots, resolvedRoot{r.ID, resolved})
		if r.DefaultRole != "" && !validRoles[r.DefaultRole] {
			return fmt.Errorf("%w: root %q has invalid default_role %q", ErrInvalidConfig, r.ID, r.DefaultRole)
		}
		for j, rr := range r.RoleRules {
			if rr.Glob == "" || (rr.Role != "" && !validRoles[rr.Role]) || (rr.Volatility != "" && !validVolatilities[rr.Volatility]) || !validKinds[rr.KnowledgeKind] {
				return fmt.Errorf("%w: root %q role_rules[%d] invalid (glob=%q role=%q volatility=%q knowledge_kind=%q)", ErrInvalidConfig, r.ID, j, rr.Glob, rr.Role, rr.Volatility, rr.KnowledgeKind)
			}
		}
	}
	return nil
}

// WriteYAML writes cfg to path atomically.
func WriteYAML(path string, cfg Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return fsutil.AtomicWriteFile(path, data, 0o644)
}
