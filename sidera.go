package sidera

import (
	"context"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/index"
)

// Configuration types re-exported for Go library callers.
type (
	Config          = config.Config
	RootConfig      = config.RootConfig
	RoleRuleConfig  = config.RoleRuleConfig
	BackupConfig    = config.BackupConfig
	Duration        = config.Duration
	LoadOptions     = config.LoadOptions
	Index           = index.Index
	Root            = index.Root
	Target          = index.Target
	ScoreBreakdown  = index.ScoreBreakdown
	ScopeSummary    = index.ScopeSummary
	IndexEntry      = index.IndexEntry
	DiscoverOptions = index.DiscoverOptions
	DiscoverResult  = index.DiscoverResult
	RecallRequest   = index.RecallRequest
	RecallResponse  = index.RecallResponse
	CatalogRequest  = index.CatalogRequest
	CatalogResponse = index.CatalogResponse
	HistoryResponse = index.HistoryResponse
	DoctorResult    = index.DoctorResult
	BackupEntry     = backup.Entry
	RestoreResult   = backup.RestoreResult
)

var (
	ErrNotFound      = index.ErrNotFound
	ErrInvalidInput  = index.ErrInvalidInput
	ErrAborted       = index.ErrAborted
	ErrInvalidConfig = config.ErrInvalidConfig
)

// DefaultConfig returns a v0.6 configuration with standard defaults.
func DefaultConfig() Config {
	return config.Default()
}

// LoadConfig loads sidera.yaml using opts, environment overrides, and validation.
func LoadConfig(opts LoadOptions) (Config, error) {
	return config.Load(opts)
}

// Open initializes a local SQLite index and plain-copy backup facade from cfg.
func Open(ctx context.Context, cfg Config) (*Index, error) {
	return index.Open(ctx, cfg)
}

// OpenForRebuild opens an index allowing explicit drop-and-recreate of a corrupted Sidera cache.
func OpenForRebuild(ctx context.Context, cfg Config) (*Index, error) {
	return index.OpenForRebuild(ctx, cfg)
}

// OpenReadOnly opens an existing Sidera cache strictly read-only without mutating root records.
func OpenReadOnly(ctx context.Context, cfg Config) (*Index, error) {
	return index.OpenReadOnly(ctx, cfg)
}
