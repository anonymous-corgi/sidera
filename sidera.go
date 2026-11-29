package sidera

import (
	"context"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Config re-exports Sidera's configuration schema for Go library callers.
type Config = config.Config

// DefaultConfig returns a blank-slate Config with zero hardcoded host paths.
func DefaultConfig() Config {
	return config.Default()
}

// LoadConfig loads memory.yaml (or SIDERA_CONFIG) and applies env overrides.
func LoadConfig(path string) (Config, error) {
	return config.Load(path)
}

// Open initializes a Sidera memory engine backed by SQLite WAL + JSONB + FTS5.
func Open(ctx context.Context, cfg Config) (memory.Engine, error) {
	return engine.Open(ctx, cfg)
}

// OpenWithConfigPath loads configuration from path (or default/env) and opens
// a ready-to-use memory.Engine.
func OpenWithConfigPath(ctx context.Context, configPath string) (memory.Engine, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return engine.Open(ctx, cfg)
}
