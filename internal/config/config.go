package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config represents Sidera's declarative memory.yaml configuration.
// Zero personal paths are hardcoded in defaults.
type Config struct {
	Version         int                  `yaml:"version"`
	Database        DatabaseConfig       `yaml:"database"`
	Server          ServerConfig         `yaml:"server"`
	Search          SearchConfig         `yaml:"search"`
	Lifecycle       LifecycleConfig      `yaml:"lifecycle"`
	ScanRoots       []RootConfig         `yaml:"scan_roots"`
	WriteRoots      []RootConfig         `yaml:"write_roots"`
	ExternalSources []ExternalSourceConf `yaml:"external_sources"`
}

type DatabaseConfig struct {
	Path string `yaml:"path"`
}

type ServerConfig struct {
	HTTPListen    string `yaml:"http_listen"`
	AuthTokenEnv  string `yaml:"auth_token_env"`
	AdminTokenEnv string `yaml:"admin_token_env"`
}

type SearchConfig struct {
	EnableTrigram      bool `yaml:"enable_trigram"`
	CatalogMaxTokens   int  `yaml:"catalog_max_tokens"`
	DefaultRecallLimit int  `yaml:"default_recall_limit"`
}

type LifecycleConfig struct {
	EpisodicTTLDays        int     `yaml:"episodic_ttl_days"`
	CandidateTTLDays       int     `yaml:"candidate_ttl_days"`
	DecayLambda            float64 `yaml:"decay_lambda"`
	PromotionHitThreshold  int     `yaml:"promotion_hit_threshold"`
	SourceDormantDays      int     `yaml:"source_dormant_days"`
	OverrideSuspectThresh  int     `yaml:"override_suspect_threshold"`
}

type RootConfig struct {
	ID              string `yaml:"id"`
	Path            string `yaml:"path"`
	AccessMode      string `yaml:"access_mode,omitempty"` // defaults to scan_only in scan_roots, write_target in write_roots
	DefaultRole     string `yaml:"default_role,omitempty"`
	PromotionPolicy string `yaml:"promotion_policy,omitempty"`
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
			Path: "~/.local/share/sidera/memory.db",
		},
		Server: ServerConfig{
			HTTPListen:    "127.0.0.1:8765",
			AuthTokenEnv:  "SIDERA_HTTP_TOKEN",
			AdminTokenEnv: "SIDERA_ADMIN_TOKEN",
		},
		Search: SearchConfig{
			EnableTrigram:      true,
			CatalogMaxTokens:   500,
			DefaultRecallLimit: 8,
		},
		Lifecycle: LifecycleConfig{
			EpisodicTTLDays:       60,
			CandidateTTLDays:      30,
			DecayLambda:           0.015,
			PromotionHitThreshold: 3,
			SourceDormantDays:     180,
			OverrideSuspectThresh: 2,
		},
		ScanRoots:       []RootConfig{},
		WriteRoots:      []RootConfig{},
		ExternalSources: []ExternalSourceConf{},
	}
}

// Load reads memory.yaml if present, falling back to Default(), and applies
// environment variable overrides (SIDERA_CONFIG, SIDERA_DB).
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

	if path != "" {
		expanded, err := ExpandPath(path)
		if err != nil {
			return cfg, fmt.Errorf("expand config path: %w", err)
		}
		data, err := os.ReadFile(expanded)
		if err != nil {
			return cfg, fmt.Errorf("read config %q: %w", expanded, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %q: %w", expanded, err)
		}
	}

	if envDB := os.Getenv("SIDERA_DB"); envDB != "" {
		cfg.Database.Path = envDB
	}

	normalize(&cfg)
	return cfg, nil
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
	if cfg.Lifecycle.EpisodicTTLDays <= 0 {
		cfg.Lifecycle.EpisodicTTLDays = def.Lifecycle.EpisodicTTLDays
	}
	if cfg.Lifecycle.CandidateTTLDays <= 0 {
		cfg.Lifecycle.CandidateTTLDays = def.Lifecycle.CandidateTTLDays
	}
	if cfg.Lifecycle.DecayLambda <= 0 {
		cfg.Lifecycle.DecayLambda = def.Lifecycle.DecayLambda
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

// WriteYAML writes cfg to path, creating parent directories if needed.
func WriteYAML(path string, cfg Config) error {
	expanded, err := ExpandPath(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(expanded), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal yaml: %w", err)
	}
	return os.WriteFile(expanded, data, 0o644)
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
