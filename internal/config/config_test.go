package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
)

func TestLoadV2AndRelativeResolution(t *testing.T) {
	home := t.TempDir()
	cfgYAML := `home: ` + home + `
database: local/index.db
roots:
  - {id: docs, path: docs, default_role: skill, exclude: ["drafts/**"]}
  - {id: notes, path: notes}
backup: {dir: .sidera/backup, keep: 12, max_file_bytes: 2048, auto_scan: 1s}
`
	cfgPath := filepath.Join(home, "sidera.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	cfg, err := config.Load(config.LoadOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Home != home {
		t.Fatalf("home=%q want %q", cfg.Home, home)
	}
	if cfg.Database != filepath.Join(home, "local/index.db") {
		t.Fatalf("database=%q", cfg.Database)
	}
	if len(cfg.Roots) != 2 || cfg.Roots[0].Path != filepath.Join(home, "docs") || cfg.Roots[1].DefaultRole != "reference" {
		t.Fatalf("unexpected roots: %+v", cfg.Roots)
	}
	if cfg.Backup.Dir != filepath.Join(home, ".sidera/backup") || cfg.Backup.Keep != 12 || cfg.Backup.MaxFileBytes != 2048 || cfg.Backup.AutoScan.Duration() != time.Second {
		t.Fatalf("unexpected backup config: %+v", cfg.Backup)
	}
}

func TestAutoScanZeroDisablesAndDefaultIs5m(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "sidera.yaml")
	if err := os.WriteFile(cfgPath, []byte("roots: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Load default auto_scan: %v", err)
	}
	if cfg.Backup.AutoScan.Duration() != 5*time.Minute {
		t.Fatalf("default auto_scan=%v want 5m", cfg.Backup.AutoScan.Duration())
	}

	if err := os.WriteFile(cfgPath, []byte("backup: {auto_scan: 0}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Load auto_scan 0: %v", err)
	}
	if cfg.Backup.AutoScan.Duration() != 0 {
		t.Fatalf("auto_scan=%v want 0", cfg.Backup.AutoScan.Duration())
	}
}

func TestEnvAndHomePrecedence(t *testing.T) {
	envHome := t.TempDir()
	flagHome := t.TempDir()
	for _, d := range []string{envHome, flagHome} {
		if err := os.WriteFile(filepath.Join(d, "sidera.yaml"), []byte("roots: []\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SIDERA_HOME", envHome)
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	cfg, err := config.Load(config.LoadOptions{})
	if err != nil {
		t.Fatalf("Load via SIDERA_HOME: %v", err)
	}
	if cfg.Home != envHome {
		t.Fatalf("got home %q want %q", cfg.Home, envHome)
	}

	cfg2, err := config.Load(config.LoadOptions{HomeDir: flagHome})
	if err != nil {
		t.Fatalf("Load via --home: %v", err)
	}
	if cfg2.Home != flagHome {
		t.Fatalf("got home %q want %q", cfg2.Home, flagHome)
	}

	t.Setenv("SIDERA_HOME", "")
	defHome, defCfg, err := config.ResolveHomeAndConfig(config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if defHome != config.DefaultHome || defCfg != filepath.Join(config.DefaultHome, "sidera.yaml") {
		t.Fatalf("default home=%q cfg=%q", defHome, defCfg)
	}
}

func TestRejectLegacyV05Keys(t *testing.T) {
	legacyKeys := []string{
		"write_roots: []",
		"scan_roots: []",
		"proposal_store: {dir: /tmp/x}",
		"governance: {human_actors: [alice]}",
		"lifecycle: {guardian_live_apply: true}",
		"curation: {file: curation.yaml}",
		"external_sources: []",
	}
	for _, snippet := range legacyKeys {
		home := t.TempDir()
		p := filepath.Join(home, "sidera.yaml")
		if err := os.WriteFile(p, []byte(snippet+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(config.LoadOptions{ConfigPath: p})
		if err == nil {
			t.Fatalf("expected error for legacy snippet %q", snippet)
		}
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for %q, got %v", snippet, err)
		}
		if !strings.Contains(err.Error(), "docs/migrating-from-0.5.md") {
			t.Fatalf("error missing migration doc link for %q: %v", snippet, err)
		}
	}
}

func TestValidateErrors(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		yaml string
	}{
		{"unknown_key", "bogus_field: 123\n"},
		{"invalid_role", "roots:\n  - {id: a, path: a, default_role: wizard}\n"},
		{"dup_id", "roots:\n  - {id: a, path: p1}\n  - {id: A, path: p2}\n"},
		{"dup_path", "roots:\n  - {id: a, path: same}\n  - {id: b, path: same}\n"},
		{"empty_path", "roots:\n  - {id: a, path: ''}\n"},
		{"negative_keep", "backup: {keep: -1}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(config.LoadOptions{ConfigPath: p}); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("%s: expected ErrInvalidConfig, got %v", tc.name, err)
			}
		})
	}
}
