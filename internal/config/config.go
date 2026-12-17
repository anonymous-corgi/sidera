package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"gopkg.in/yaml.v3"
)

const (
	DefaultHome          = "/google/data/rw/teams/payments-platform/bender/korgi"
	DefaultConfigName    = "sidera.yaml"
	DefaultDatabase      = "~/.local/share/sidera/index.db"
	DefaultBackupDir     = ".sidera/backup"
	DefaultBackupKeep    = 10
	DefaultMaxFileBytes  = int64(1048576) // 1 MiB
	DefaultAutoScan      = 5 * time.Minute
	MigrationDocHintPath = "docs/migrating-from-0.5.md"
)

var (
	ErrInvalidConfig = errors.New("invalid config")
	legacyV05Keys    = map[string]bool{
		"write_roots": true, "scan_roots": true, "proposal_store": true, "governance": true, "lifecycle": true,
		"curation": true, "external_sources": true, "version": true, "server": true, "search": true,
	}
	validRoles = map[string]bool{"skill": true, "rule": true, "knowledge": true, "memory": true, "domain": true, "reference": true, "custom": true}
)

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

type Config struct {
	Home       string       `yaml:"home"`
	Database   string       `yaml:"database"`
	Roots      []RootConfig `yaml:"roots"`
	Backup     BackupConfig `yaml:"backup"`
	LoadedFrom string       `yaml:"-"`
}
type RootConfig struct {
	ID          string   `yaml:"id"`
	Path        string   `yaml:"path"`
	DefaultRole string   `yaml:"default_role,omitempty"`
	Exclude     []string `yaml:"exclude,omitempty"`
}
type BackupConfig struct {
	Dir          string   `yaml:"dir"`
	Keep         int      `yaml:"keep"`
	MaxFileBytes int64    `yaml:"max_file_bytes"`
	AutoScan     Duration `yaml:"auto_scan"`
}
type LoadOptions struct {
	ConfigPath string
	HomeDir    string
}

func Default() Config {
	return Config{
		Home: DefaultHome, Database: DefaultDatabase, Roots: []RootConfig{},
		Backup: BackupConfig{Dir: DefaultBackupDir, Keep: DefaultBackupKeep, MaxFileBytes: DefaultMaxFileBytes, AutoScan: Duration(DefaultAutoScan)},
	}
}

func resolvePath(baseDir, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == ":memory:" {
		return s, nil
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

func ResolveHomeAndConfig(opts LoadOptions) (string, string, error) {
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home = strings.TrimSpace(os.Getenv("SIDERA_HOME"))
	}
	if home == "" {
		home = DefaultHome
	}
	expHome, err := resolvePath("", home)
	if err != nil {
		return "", "", fmt.Errorf("%w: expand home %q: %v", ErrInvalidConfig, home, err)
	}
	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" && strings.TrimSpace(opts.HomeDir) == "" {
		cfgPath = strings.TrimSpace(os.Getenv("SIDERA_CONFIG"))
	}
	if cfgPath == "" {
		return expHome, filepath.Join(expHome, DefaultConfigName), nil
	}
	expCfg, err := resolvePath("", cfgPath)
	if err != nil {
		return "", "", fmt.Errorf("%w: expand config %q: %v", ErrInvalidConfig, cfgPath, err)
	}
	return expHome, expCfg, nil
}

func Load(opts LoadOptions) (Config, error) {
	resolvedHome, cfgPath, err := ResolveHomeAndConfig(opts)
	if err != nil {
		return Config{}, err
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return Config{}, fmt.Errorf("%w: read config %q: %v", ErrInvalidConfig, cfgPath, err)
	}
	cfg := Default()
	if strings.TrimSpace(opts.ConfigPath) != "" || (strings.TrimSpace(opts.HomeDir) == "" && strings.TrimSpace(os.Getenv("SIDERA_CONFIG")) != "") {
		cfg.Home = filepath.Dir(cfgPath)
	} else {
		cfg.Home = resolvedHome
	}
	if err := decodeStrictV2(data, cfgPath, &cfg); err != nil {
		return Config{}, err
	}
	cfg.LoadedFrom = cfgPath
	if strings.TrimSpace(opts.HomeDir) != "" {
		cfg.Home = resolvedHome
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
			if k := strings.TrimSpace(m.Content[i].Value); legacyV05Keys[k] {
				legacy = append(legacy, k)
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

func (c *Config) Normalize() error {
	if strings.TrimSpace(c.Home) == "" {
		c.Home = DefaultHome
	}
	var err error
	if c.Home, err = resolvePath("", c.Home); err != nil {
		return fmt.Errorf("%w: expand home: %v", ErrInvalidConfig, err)
	}
	if strings.TrimSpace(c.Database) == "" {
		c.Database = DefaultDatabase
	}
	if c.Database, err = resolvePath(c.Home, c.Database); err != nil {
		return fmt.Errorf("%w: resolve database: %v", ErrInvalidConfig, err)
	}
	if c.Backup == (BackupConfig{}) {
		c.Backup = Default().Backup
	} else {
		if strings.TrimSpace(c.Backup.Dir) == "" {
			c.Backup.Dir = DefaultBackupDir
		}
		if c.Backup.MaxFileBytes == 0 {
			c.Backup.MaxFileBytes = DefaultMaxFileBytes
		}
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
	}
	return nil
}

// Validate checks roots, roles, duplicates, and backup parameters.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Home) == "" || strings.TrimSpace(c.Database) == "" {
		return fmt.Errorf("%w: home and database must not be empty", ErrInvalidConfig)
	}
	if c.Backup.Keep < 0 || c.Backup.MaxFileBytes < 0 || c.Backup.AutoScan < 0 {
		return fmt.Errorf("%w: backup keep, max_file_bytes, and auto_scan must be >= 0", ErrInvalidConfig)
	}
	seenIDs, seenPaths := make(map[string]bool), make(map[string]string)
	for i, r := range c.Roots {
		if r.ID == "" || strings.TrimSpace(r.Path) == "" {
			return fmt.Errorf("%w: roots[%d] requires non-empty id and path", ErrInvalidConfig, i)
		}
		if seenIDs[strings.ToLower(r.ID)] {
			return fmt.Errorf("%w: duplicate root id %q", ErrInvalidConfig, r.ID)
		}
		seenIDs[strings.ToLower(r.ID)] = true
		resolved := r.Path
		if rp, err := fsutil.ResolveRootPath(r.Path); err == nil {
			resolved = rp
		}
		if prev, dup := seenPaths[resolved]; dup {
			return fmt.Errorf("%w: duplicate root path %q (%q and %q)", ErrInvalidConfig, resolved, prev, r.ID)
		}
		seenPaths[resolved] = r.ID
		if r.DefaultRole != "" && !validRoles[r.DefaultRole] {
			return fmt.Errorf("%w: root %q has invalid default_role %q", ErrInvalidConfig, r.ID, r.DefaultRole)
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
