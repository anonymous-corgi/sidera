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
  - id: docs
    path: docs
    default_role: skill
    exclude: ["drafts/**"]
    role_rules:
      - {glob: "runbooks/**", role: rule}
      - {glob: "facts/**", role: knowledge, knowledge_kind: fact_sheet, volatility: stateful}
  - {id: notes, path: notes}
backup: {dir: .sidera/backup, keep: 12, max_file_bytes: 2048, auto_scan: 10s}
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
	if len(cfg.Roots[0].RoleRules) != 2 || cfg.Roots[0].RoleRules[0].Role != "rule" || cfg.Roots[0].RoleRules[1].KnowledgeKind != "fact_sheet" {
		t.Fatalf("unexpected role_rules: %+v", cfg.Roots[0].RoleRules)
	}
	if cfg.Backup.Dir != filepath.Join(home, ".sidera/backup") || cfg.Backup.Keep != 12 || cfg.Backup.MaxFileBytes != 2048 || cfg.Backup.AutoScan.Duration() != 10*time.Second {
		t.Fatalf("unexpected backup config: %+v", cfg.Backup)
	}
}

func TestAutoScanMinimumZeroAndPerFieldBackupDefaults(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "sidera.yaml")
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	// Omitted backup block -> all defaults.
	if err := os.WriteFile(cfgPath, []byte("roots: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.ScanWorkers != config.DefaultScanWorkers {
		t.Fatalf("default scan_workers=%d want %d", cfg.ScanWorkers, config.DefaultScanWorkers)
	}
	if cfg.Backup.Keep != 10 || cfg.Backup.AutoScan.Duration() != 5*time.Minute || cfg.Backup.MaxFileBytes != config.DefaultMaxFileBytes {
		t.Fatalf("unexpected defaults: %+v", cfg.Backup)
	}

	// Setting only auto_scan: 0 preserves keep: 10 (per-field defaults, F23).
	if err := os.WriteFile(cfgPath, []byte("backup: {auto_scan: 0}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Load auto_scan 0: %v", err)
	}
	if cfg.Backup.AutoScan.Duration() != 0 || cfg.Backup.Keep != 10 {
		t.Fatalf("expected auto_scan=0 and keep=10, got %+v", cfg.Backup)
	}

	// Setting only keep: 2 is valid (minimum enabled keep); keep: 1 is rejected (Requirement B).
	if err := os.WriteFile(cfgPath, []byte("backup: {keep: 2}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil || cfg.Backup.Keep != 2 {
		t.Fatalf("expected keep=2 valid, got %+v err=%v", cfg.Backup, err)
	}
	if err := os.WriteFile(cfgPath, []byte("backup: {keep: 1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for keep=1, got %v", err)
	}

	// Duplicate keys inside backup mapping are rejected (gpt P2-09).
	for _, dupYAML := range []string{
		"backup:\n  keep: 10\n  keep: 0\n",
		"backup:\n  auto_scan: 5m\n  auto_scan: 0\n",
	} {
		if err := os.WriteFile(cfgPath, []byte(dupYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for duplicate backup key %q, got %v", dupYAML, err)
		}
	}

	// Setting only keep: 0 disables backup copies while keeping auto_scan default 5m.
	if err := os.WriteFile(cfgPath, []byte("backup: {keep: 0}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Load keep 0: %v", err)
	}
	if cfg.Backup.Keep != 0 || cfg.Backup.AutoScan.Duration() != 5*time.Minute {
		t.Fatalf("expected keep=0 and auto_scan=5m, got %+v", cfg.Backup)
	}

	// Setting backup.disabled: true disables backups even if keep is unset.
	if err := os.WriteFile(cfgPath, []byte("backup: {disabled: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil || cfg.Backup.Keep != 0 {
		t.Fatalf("disabled=true: keep=%d err=%v", cfg.Backup.Keep, err)
	}

	// Go struct literal with partial BackupConfig inherits Keep=10 on Normalize.
	direct := config.Config{Home: home, Backup: config.BackupConfig{AutoScan: config.Duration(time.Minute)}}
	if err := direct.Normalize(); err != nil {
		t.Fatal(err)
	}
	if direct.Backup.Keep != 10 || direct.Backup.MaxFileBytes != config.DefaultMaxFileBytes {
		t.Fatalf("Go struct per-field defaults failed: %+v", direct.Backup)
	}

	// auto_scan < 10s (and > 0) rejected (F28).
	for _, bad := range []string{"1s", "9s", "500ms", "-5s"} {
		if err := os.WriteFile(cfgPath, []byte("backup: {auto_scan: "+bad+"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for auto_scan=%s, got %v", bad, err)
		}
	}
}

func TestEnvAndHomePrecedence(t *testing.T) {
	fileHome := t.TempDir()
	envHome := t.TempDir()
	flagHome := t.TempDir()
	cfgDir := t.TempDir()

	// Config file explicitly sets home: fileHome.
	cfgWithHome := filepath.Join(cfgDir, "with-home.yaml")
	if err := os.WriteFile(cfgWithHome, []byte("home: "+fileHome+"\nroots:\n  - {id: kb, path: kb}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgNoHome := filepath.Join(cfgDir, "no-home.yaml")
	if err := os.WriteFile(cfgNoHome, []byte("roots:\n  - {id: kb, path: kb}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	// 1. Config without home -> defaults to config directory (not DefaultHome).
	cDir, err := config.Load(config.LoadOptions{ConfigPath: cfgNoHome})
	if err != nil {
		t.Fatalf("Load no-home: %v", err)
	}
	if cDir.Home != cfgDir || cDir.Roots[0].Path != filepath.Join(cfgDir, "kb") {
		t.Fatalf("no-home should default to cfgDir %q, got home=%q root=%q", cfgDir, cDir.Home, cDir.Roots[0].Path)
	}

	// 2. File home beats config directory when neither --home nor SIDERA_HOME is set.
	// Relative `home:` in YAML resolves against filepath.Dir(cfgPath), not CWD (N6).
	cfgRelHome := filepath.Join(cfgDir, "rel-home.yaml")
	if err := os.WriteFile(cfgRelHome, []byte("home: ./subhome\nroots:\n  - {id: kb, path: kb}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cRel, err := config.Load(config.LoadOptions{ConfigPath: cfgRelHome})
	if err != nil {
		t.Fatalf("Load rel-home: %v", err)
	}
	if wantSub := filepath.Join(cfgDir, "subhome"); cRel.Home != wantSub {
		t.Fatalf("relative YAML home resolved to %q, want %q", cRel.Home, wantSub)
	}

	cFile, err := config.Load(config.LoadOptions{ConfigPath: cfgWithHome})
	if err != nil {
		t.Fatalf("Load with-home: %v", err)
	}
	if cFile.Home != fileHome || cFile.Roots[0].Path != filepath.Join(fileHome, "kb") {
		t.Fatalf("file home=%q want %q", cFile.Home, fileHome)
	}

	// 3. SIDERA_HOME beats file home!
	t.Setenv("SIDERA_HOME", envHome)
	cEnv, err := config.Load(config.LoadOptions{ConfigPath: cfgWithHome})
	if err != nil {
		t.Fatalf("Load SIDERA_HOME vs file home: %v", err)
	}
	if cEnv.Home != envHome || cEnv.Roots[0].Path != filepath.Join(envHome, "kb") {
		t.Fatalf("SIDERA_HOME should beat file home: got %q want %q", cEnv.Home, envHome)
	}

	// 4. --home beats both SIDERA_HOME and file home!
	cFlag, err := config.Load(config.LoadOptions{ConfigPath: cfgWithHome, HomeDir: flagHome})
	if err != nil {
		t.Fatalf("Load --home vs SIDERA_HOME and file home: %v", err)
	}
	if cFlag.Home != flagHome || cFlag.Roots[0].Path != filepath.Join(flagHome, "kb") {
		t.Fatalf("--home should beat SIDERA_HOME and file home: got %q want %q", cFlag.Home, flagHome)
	}

	// 5. Fallback with no flags/env resolves to DefaultHome.
	t.Setenv("SIDERA_HOME", "")
	defHome, defCfg, err := config.ResolveHomeAndConfig(config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if defHome != config.DefaultHome || defCfg != filepath.Join(config.DefaultHome, "sidera.yaml") {
		t.Fatalf("default home=%q cfg=%q", defHome, defCfg)
	}
}

func TestDefaultDBPathDerivedPerHomeAndStarterOmitsHome(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	dbA := config.DefaultDBPathForHome(homeA)
	dbB := config.DefaultDBPathForHome(homeB)
	if dbA == dbB {
		t.Fatalf("distinct homes produced identical default DB path %q", dbA)
	}
	if !strings.HasPrefix(dbA, "~/.local/share/sidera/") || !strings.HasSuffix(dbA, "-s604.db") {
		t.Fatalf("unexpected default DB path format (want -s604.db suffix): %q", dbA)
	}

	// Starter without explicit home omits `home:` and `database:`.
	p1 := filepath.Join(homeA, "sidera.yaml")
	if err := config.WriteYAML(p1, config.Starter("")); err != nil {
		t.Fatal(err)
	}
	raw1, _ := os.ReadFile(p1)
	if strings.Contains(string(raw1), "home:") || strings.Contains(string(raw1), "database:") {
		t.Fatalf("Starter('') should omit home and database, got:\n%s", raw1)
	}
	// Starter with explicit home writes `home:`.
	p2 := filepath.Join(homeB, "sidera.yaml")
	if err := config.WriteYAML(p2, config.Starter(homeB)); err != nil {
		t.Fatal(err)
	}
	raw2, _ := os.ReadFile(p2)
	if !strings.Contains(string(raw2), "home:") {
		t.Fatalf("Starter(homeB) should include home, got:\n%s", raw2)
	}
}

func TestRejectLegacyV05KeysAndMappingDatabase(t *testing.T) {
	legacySnippets := []string{
		"write_roots: []",
		"scan_roots: []",
		"proposal_store: {dir: /tmp/x}",
		"governance: {human_actors: [alice]}",
		"lifecycle: {guardian_live_apply: true}",
		"curation: {file: curation.yaml}",
		"external_sources: []",
		"database:\n  path: /tmp/legacy.db\n  allow_network_fs: false",
	}
	for _, snippet := range legacySnippets {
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

func TestValidateErrorsRootIDOverlapAndRoleRules(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		yaml string
	}{
		{"unknown_key", "bogus_field: 123\n"},
		{"invalid_role", "roots:\n  - {id: a, path: a, default_role: wizard}\n"},
		{"dup_id", "roots:\n  - {id: a, path: p1}\n  - {id: A, path: p2}\n"},
		{"dup_path", "roots:\n  - {id: a, path: same}\n  - {id: b, path: same}\n"},
		{"overlap_path", "roots:\n  - {id: parent, path: docs}\n  - {id: child, path: docs/sub}\n"},
		{"bad_root_id_colon", "roots:\n  - {id: 'a:b', path: a}\n"},
		{"bad_root_id_slash", "roots:\n  - {id: 'a/b', path: a}\n"},
		{"bad_root_id_dotdot", "roots:\n  - {id: '..', path: a}\n"},
		{"bad_root_id_space", "roots:\n  - {id: 'a b', path: a}\n"},
		{"empty_path", "roots:\n  - {id: a, path: ''}\n"},
		{"negative_keep", "backup: {keep: -1}\n"},
		{"role_rule_empty_glob", "roots:\n  - {id: a, path: a, role_rules: [{glob: '', role: rule}]}\n"},
		{"role_rule_bad_role", "roots:\n  - {id: a, path: a, role_rules: [{glob: 'x/**', role: bogus}]}\n"},
		{"role_rule_bad_vol", "roots:\n  - {id: a, path: a, role_rules: [{glob: 'x/**', role: rule, volatility: ephemeral}]}\n"},
		{"role_rule_bad_kind", "roots:\n  - {id: a, path: a, role_rules: [{glob: 'x/**', role: knowledge, knowledge_kind: memo}]}\n"},
		{"memory_db_rejected", "database: ':memory:'\n"},
		{"scan_workers_zero", "scan_workers: 0\n"},
		{"scan_workers_neg", "scan_workers: -4\n"},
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
