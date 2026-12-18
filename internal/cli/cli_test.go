package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera"
	"github.com/anonymous-corgi/sidera/internal/cli"
	"github.com/anonymous-corgi/sidera/internal/index"
	_ "modernc.org/sqlite"
)

func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := cli.NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestCLIEndToEndWorkflow(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	t.Setenv("SIDERA_DB", dbPath)
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")

	// 1. version
	out, _, err := runCLI(t, "version")
	if err != nil || !strings.Contains(out, "0.6.2") {
		t.Fatalf("version: out=%q err=%v", out, err)
	}

	// 2. init with --config only omits `home:` (F13).
	cfgOnlyDir := t.TempDir()
	cfgOnlyPath := filepath.Join(cfgOnlyDir, "sidera.yaml")
	if _, _, err := runCLI(t, "--config", cfgOnlyPath, "init"); err != nil {
		t.Fatalf("init --config: %v", err)
	}
	rawInit, _ := os.ReadFile(cfgOnlyPath)
	if strings.Contains(string(rawInit), "home:") {
		t.Fatalf("init without --home should not write home:, got:\n%s", rawInit)
	}

	// init with relative --home stores the ABSOLUTE path in sidera.yaml (N6).
	relBase := t.TempDir()
	origWD, _ := os.Getwd()
	if err := os.Chdir(relBase); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	dbRel := filepath.Join(t.TempDir(), "rel.db")
	t.Setenv("SIDERA_DB", dbRel)
	if _, _, err := runCLI(t, "--home", "./relkb", "init"); err != nil {
		t.Fatalf("init --home ./relkb: %v", err)
	}
	rawRelInit, _ := os.ReadFile(filepath.Join(relBase, "relkb", "sidera.yaml"))
	wantAbsHome := filepath.Join(relBase, "relkb")
	if !strings.Contains(string(rawRelInit), "home: "+wantAbsHome) {
		t.Fatalf("relative --home should store absolute path %q, got:\n%s", wantAbsHome, rawRelInit)
	}
	_ = os.Chdir(origWD)

	// init with --home writes `home:` explicitly.
	dbPath2 := filepath.Join(t.TempDir(), "cli2.db")
	t.Setenv("SIDERA_DB", dbPath2)
	if _, _, err := runCLI(t, "--home", home, "init"); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfgPath := filepath.Join(home, "sidera.yaml")
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("sidera.yaml not created: %v", err)
	}

	// Add a root to sidera.yaml and write a file.
	docPath := filepath.Join(home, "docs", "runbook.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\ndescription: Step by step deploy\ntags: [ops]\n---\n# Deploy\nv1 content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "database: " + dbPath2 + "\nroots:\n  - {id: docs, path: docs, default_role: skill}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. discover & doctor (text output shows backup_writable)
	if out, _, err := runCLI(t, "--home", home, "discover", "--json"); err != nil || !strings.Contains(out, `"indexed_count": 1`) {
		t.Fatalf("discover: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, "--home", home, "doctor"); err != nil || !strings.Contains(out, "writable=true") {
		t.Fatalf("doctor text: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, "--home", home, "doctor", "--json"); err != nil || !strings.Contains(out, `"fts5_ready": true`) {
		t.Fatalf("doctor json: out=%q err=%v", out, err)
	}

	// 4. recall with --explain text (includes constituent factors & absolute path, no root:rel) & --json
	recTxt, _, err := runCLI(t, "--home", home, "recall", "--explain", "deploy")
	if err != nil || !strings.Contains(recTxt, docPath) || strings.Contains(recTxt, "docs:runbook.md") || !strings.Contains(recTxt, "role=") || !strings.Contains(recTxt, "inlink=") || !strings.Contains(recTxt, "fresh=") {
		t.Fatalf("recall --explain text unexpected: %q err=%v", recTxt, err)
	}
	recOut, _, err := runCLI(t, "--home", home, "recall", "--explain", "--json", "deploy")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if strings.Contains(recOut, `"target_key"`) || strings.Contains(recOut, `"rel_path"`) || strings.Contains(recOut, "docs:runbook.md") {
		t.Fatalf("recall json leaked legacy fields:\n%s", recOut)
	}
	var recResp index.RecallResponse
	if err := json.Unmarshal([]byte(recOut), &recResp); err != nil || len(recResp.Targets) != 1 || recResp.Targets[0].Path != docPath || recResp.Targets[0].ScoreBreakdown == nil {
		t.Fatalf("recall json unexpected: %q err=%v", recOut, err)
	}

	// 5. catalog views (all text & json use absolute paths; no root:rel) + --changed-since implies targets (F11)
	l0Txt, _, err := runCLI(t, "--home", home, "catalog", "--view", "l0")
	if err != nil || !strings.Contains(l0Txt, "targets (1/1):") || !strings.Contains(l0Txt, docPath) || !strings.Contains(l0Txt, filepath.Join(home, "docs")) || strings.Contains(l0Txt, "docs:runbook.md") {
		t.Fatalf("catalog l0 text should include absolute paths: out=%q err=%v", l0Txt, err)
	}
	for _, view := range []string{"l0", "index", "roots", "targets"} {
		txt, _, err := runCLI(t, "--home", home, "catalog", "--view", view)
		if err != nil || strings.Contains(txt, "docs:runbook.md") {
			t.Fatalf("catalog %s text unexpected: out=%q err=%v", view, txt, err)
		}
		js, _, err := runCLI(t, "--home", home, "catalog", "--view", view, "--json")
		if err != nil || strings.Contains(js, `"target_key"`) || strings.Contains(js, `"rel_path"`) || strings.Contains(js, "docs:runbook.md") {
			t.Fatalf("catalog %s json leaked legacy fields: out=%q err=%v", view, js, err)
		}
	}
	csOut, _, err := runCLI(t, "--home", home, "catalog", "--changed-since", "24h", "--json")
	if err != nil || !strings.Contains(csOut, `"view": "targets"`) {
		t.Fatalf("catalog --changed-since should imply targets: out=%q err=%v", csOut, err)
	}
	if _, _, badErr := runCLI(t, "--home", home, "catalog", "--view", "l0", "--changed-since", "24h"); badErr == nil || cli.ExitCodeForError(badErr) != cli.ExitUsage {
		t.Fatalf("expected ExitUsage for --view l0 --changed-since, got %v", badErr)
	}

	// 6. edit -> discover -> history -> history --show -> uncaptured edit -> restore (using absolute path; reject root:rel!)
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\n---\n# Deploy\nv2 content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)
	if _, _, err := runCLI(t, "--home", home, "discover"); err != nil {
		t.Fatal(err)
	}
	if _, _, legErr := runCLI(t, "--home", home, "history", "docs:runbook.md"); legErr == nil || cli.ExitCodeForError(legErr) != cli.ExitUsage || !strings.Contains(legErr.Error(), "absolute") {
		t.Fatalf("expected ExitUsage with absolute-path hint for legacy history arg, got %v", legErr)
	}
	if _, _, legErr := runCLI(t, "--home", home, "restore", "docs:runbook.md"); legErr == nil || cli.ExitCodeForError(legErr) != cli.ExitUsage || !strings.Contains(legErr.Error(), "absolute") {
		t.Fatalf("expected ExitUsage with absolute-path hint for legacy restore arg, got %v", legErr)
	}
	hOut, _, err := runCLI(t, "--home", home, "history", docPath, "--json")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var hResp index.HistoryResponse
	if err := json.Unmarshal([]byte(hOut), &hResp); err != nil || len(hResp.Entries) != 2 || hResp.Path != docPath {
		t.Fatalf("history unexpected: %q err=%v", hOut, err)
	}
	shown, _, err := runCLI(t, "--home", home, "history", docPath, "--show", hResp.Entries[1].SHA16[:8])
	if err != nil || !strings.Contains(shown, "v1 content") {
		t.Fatalf("history --show: got=%q err=%v", shown, err)
	}
	// Make an uncaptured v3 edit so restore text reports captured current!
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\n---\n# Deploy\nv3 uncaptured\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rOut, _, err := runCLI(t, "--home", home, "restore", docPath, hResp.Entries[1].SHA16)
	if err != nil || !strings.Contains(rOut, "captured current as") || !strings.Contains(rOut, docPath) {
		t.Fatalf("restore text should report captured current and abs path: out=%q err=%v", rOut, err)
	}
	restored, _ := os.ReadFile(docPath)
	if !strings.Contains(string(restored), "v1 content") {
		t.Fatalf("after restore got %q", restored)
	}

	// 7. Corrupted owned DB refused by plain discover, recovered by discover --rebuild (F3).
	raw, _ := sql.Open("sqlite", dbPath2)
	_, _ = raw.Exec(`DROP TABLE targets_fts;`)
	_ = raw.Close()
	if _, _, derr := runCLI(t, "--home", home, "discover"); derr == nil || !strings.Contains(derr.Error(), "discover --rebuild") {
		t.Fatalf("plain discover should refuse broken cache, got %v", derr)
	}
	if _, _, rerr := runCLI(t, "--home", home, "discover", "--rebuild"); rerr != nil {
		t.Fatalf("discover --rebuild should recover broken cache: %v", rerr)
	}

	// 8. Legacy config exits with ExitUsage (2).
	legacyCfg := filepath.Join(t.TempDir(), "memory.yaml")
	_ = os.WriteFile(legacyCfg, []byte("write_roots: []\n"), 0o644)
	_, _, lerr := runCLI(t, "--config", legacyCfg, "doctor")
	if lerr == nil || cli.ExitCodeForError(lerr) != cli.ExitUsage || !strings.Contains(lerr.Error(), "docs/migrating-from-0.5.md") {
		t.Fatalf("legacy config error unexpected: code=%d err=%v", cli.ExitCodeForError(lerr), lerr)
	}
}

func TestTwoConcurrentSubprocessDiscovers(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "proc.db")
	for i := 0; i < 15; i++ {
		p := filepath.Join(home, "kb", "f"+string(rune('a'+i))+".md")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("# Title\nbody content\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(home, "sidera.yaml")
	cfgYAML := "database: " + dbPath + "\nroots:\n  - {id: kb, path: kb, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "sidera")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/sidera")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sidera binary: %v\n%s", err, out)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := exec.Command(bin, "--home", home, "discover", "--json")
			if out, err := c.CombinedOutput(); err != nil {
				errs <- &exec.ExitError{}
				t.Errorf("concurrent discover subprocess failed: %v\n%s", err, out)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("subprocess failure: %v", err)
	}
}

func TestPublicLibraryAPI(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, "notes", "a.md")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("# Public API\nworks seamlessly\n"), 0o644)

	cfg := sidera.DefaultConfig()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "public.db")
	cfg.Roots = []sidera.RootConfig{{ID: "notes", Path: "notes", DefaultRole: "knowledge"}}
	cfg.Backup.AutoScan = 0

	idx, err := sidera.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(context.Background(), sidera.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	resp, err := idx.Recall(context.Background(), sidera.RecallRequest{Query: "seamlessly"})
	if err != nil || len(resp.Targets) != 1 {
		t.Fatalf("public API recall failed: %+v err=%v", resp, err)
	}
}

// TestReadOnlyCommandsNeverMutateRoots verifies Item 4 read-only semantics:
//   - steady-state recall/catalog and history/restore/doctor never mutate knowledge_roots
//   - transient FS errors never cause recall/catalog/doctor/history to delete or rewrite roots
//   - config changes never cause history/restore/doctor to mutate roots, while recall/catalog
//     run a normal guarded discover and return updated results.
func TestReadOnlyCommandsNeverMutateRoots(t *testing.T) {
	realHome := t.TempDir()
	symParent := t.TempDir()
	symHome := filepath.Join(symParent, "home-link")
	if err := os.Symlink(realHome, symHome); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "ro.db")
	t.Setenv("SIDERA_DB", dbPath)
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")

	docPath := filepath.Join(realHome, "docs", "guide.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Guide\nro_mutation_probe\n"), 0o644)

	cfgPath := filepath.Join(realHome, "sidera.yaml")
	cfg1 := "database: " + dbPath + "\nroots:\n  - {id: docs, path: docs, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfg1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "--home", symHome, "discover"); err != nil {
		t.Fatalf("discover: %v", err)
	}

	readRoots := func() string {
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		rows, err := raw.Query(`SELECT root_id, abs_path, config_hash, updated_at FROM knowledge_roots ORDER BY root_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var sb strings.Builder
		for rows.Next() {
			var id, p, h, u string
			_ = rows.Scan(&id, &p, &h, &u)
			sb.WriteString(id + "|" + p + "|" + h + "|" + u + "\n")
		}
		return sb.String()
	}
	before := readRoots()

	// 1. Steady-state read commands must never mutate knowledge_roots.
	for _, args := range [][]string{
		{"--home", symHome, "recall", "ro_mutation_probe"},
		{"--home", symHome, "catalog", "--view", "roots"},
		{"--home", symHome, "history", docPath},
		{"--home", symHome, "doctor"},
	} {
		if _, _, err := runCLI(t, args...); err != nil {
			t.Fatalf("steady-state %v failed: %v", args, err)
		}
		if after := readRoots(); after != before {
			t.Fatalf("steady-state %v mutated knowledge_roots!\nbefore:\n%safter:\n%s", args, before, after)
		}
	}

	// 2. Transient FS error on symlinked root must never delete or rewrite roots/targets.
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(realHome, "docs"), 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(filepath.Join(realHome, "docs"), 0o755) }()
		out, _, err := runCLI(t, "--home", symHome, "recall", "ro_mutation_probe")
		if err != nil || !strings.Contains(out, docPath) {
			t.Fatalf("recall during transient FS outage failed: out=%q err=%v", out, err)
		}
		if _, _, err := runCLI(t, "--home", symHome, "catalog", "--view", "roots"); err != nil {
			t.Fatalf("catalog during outage: %v", err)
		}
		if _, _, err := runCLI(t, "--home", symHome, "doctor"); err != nil {
			t.Fatalf("doctor during outage: %v", err)
		}
		if after := readRoots(); after != before {
			t.Fatalf("transient outage mutated knowledge_roots!\nbefore:\n%safter:\n%s", before, after)
		}
		_ = os.Chmod(filepath.Join(realHome, "docs"), 0o755)
	}

	// 3. After genuine config edit: history, restore, and doctor must NEVER mutate knowledge_roots;
	//    recall and catalog run a guarded discover and reflect the new config!
	otherDoc := filepath.Join(realHome, "other", "guide.md")
	_ = os.MkdirAll(filepath.Dir(otherDoc), 0o755)
	_ = os.WriteFile(otherDoc, []byte("# Other\nother_config_probe\n"), 0o644)
	cfg2 := "database: " + dbPath + "\nroots:\n  - {id: docs, path: other, default_role: rule}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfg2), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"--home", symHome, "history", otherDoc},
		{"--home", symHome, "doctor"},
	} {
		if _, _, err := runCLI(t, args...); err != nil {
			t.Fatalf("non-mutating %v failed: %v", args, err)
		}
		if after := readRoots(); after != before {
			t.Fatalf("%v mutated knowledge_roots!\nbefore:\n%safter:\n%s", args, before, after)
		}
	}
	// Restore on old out-of-root path must be rejected (P0-1) and leave knowledge_roots & file untouched.
	_ = os.WriteFile(docPath, []byte("edited old file"), 0o644)
	if _, _, err := runCLI(t, "--home", symHome, "restore", docPath, "1"); err == nil {
		t.Fatal("expected restore on old out-of-root path to fail (P0-1)")
	}
	if b, _ := os.ReadFile(docPath); string(b) != "edited old file" {
		t.Fatalf("P0-1: obsolete file was overwritten: %q", string(b))
	}
	if after := readRoots(); after != before {
		t.Fatalf("restore mutated knowledge_roots!\nbefore:\n%safter:\n%s", before, after)
	}

	// recall and catalog detect config_hash/root change, run guarded discover, and return new role & file.
	out, _, err := runCLI(t, "--home", symHome, "--json", "recall", "other_config_probe")
	if err != nil {
		t.Fatalf("recall after config change: %v", err)
	}
	if !strings.Contains(out, otherDoc) || !strings.Contains(out, `"rule"`) {
		t.Fatalf("expected recall after config change to return new root/role, got:\n%s", out)
	}
}

// TestCLIDBFreeRecoveryAndAutoBootstrap verifies Item 4 (F-P1-1, F-P1-2, P2-1) and Item 9 (exit 75).
func TestCLIDBFreeRecoveryAndAutoBootstrap(t *testing.T) {
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	// 1. init -> add root -> recall & catalog auto-bootstrap cleanly (F-P1-2).
	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "boot.db")
	t.Setenv("SIDERA_DB", dbPath)
	if _, _, err := runCLI(t, "--home", home, "init"); err != nil {
		t.Fatalf("init: %v", err)
	}
	docPath := filepath.Join(home, "kb", "platypus.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Platypus\nplatypus_bootstrap_v1\n"), 0o644)
	cfgYAML := "database: " + dbPath + "\nroots:\n  - {id: kb, path: kb, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(filepath.Join(home, "sidera.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := runCLI(t, "--home", home, "recall", "platypus_bootstrap_v1")
	if err != nil || !strings.Contains(out, docPath) {
		t.Fatalf("recall after init+add-root failed: out=%q err=%v", out, err)
	}

	// Capture a second version so restore has a distinct previous copy.
	_ = os.WriteFile(docPath, []byte("# Platypus\nplatypus_bootstrap_v2\n"), 0o644)
	if _, _, err := runCLI(t, "--home", home, "discover"); err != nil {
		t.Fatalf("discover v2: %v", err)
	}

	// 2. Delete the SQLite DB completely: history, restore, and doctor must ALL work WITHOUT the DB!
	for _, suf := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + suf)
	}
	docOut, docErr, err := runCLI(t, "--home", home, "doctor")
	if err != nil || !strings.Contains(docErr, "not initialized") {
		t.Fatalf("doctor with missing DB: out=%q stderr=%q err=%v", docOut, docErr, err)
	}
	if _, serr := os.Stat(dbPath); !os.IsNotExist(serr) {
		t.Fatalf("doctor must not create missing DB, stat err=%v", serr)
	}
	histOut, _, err := runCLI(t, "--home", home, "history", docPath)
	if err != nil || len(strings.Split(strings.TrimSpace(histOut), "\n")) < 2 {
		t.Fatalf("history without DB failed: out=%q err=%v", histOut, err)
	}
	if _, _, err := runCLI(t, "--home", home, "restore", docPath); err != nil {
		t.Fatalf("restore without DB failed: %v", err)
	}
	if got, _ := os.ReadFile(docPath); !strings.Contains(string(got), "platypus_bootstrap_v1") {
		t.Fatalf("restore without DB content=%q", string(got))
	}
	if _, serr := os.Stat(dbPath); !os.IsNotExist(serr) {
		t.Fatalf("history/restore must not create DB, stat err=%v", serr)
	}

	// 3. Older schema 603 DB: doctor, history, restore succeed without mutating schema;
	//    recall transparently upgrades and answers!
	if _, _, err := runCLI(t, "--home", home, "discover"); err != nil {
		t.Fatalf("discover to recreate DB: %v", err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 603`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()

	if _, stderr, err := runCLI(t, "--home", home, "doctor"); err != nil || !strings.Contains(stderr, "older schema version 603") {
		t.Fatalf("doctor on 603 DB: stderr=%q err=%v", stderr, err)
	}
	if _, _, err := runCLI(t, "--home", home, "history", docPath); err != nil {
		t.Fatalf("history on 603 DB failed: %v", err)
	}
	if _, _, err := runCLI(t, "--home", home, "restore", docPath); err != nil {
		t.Fatalf("restore on 603 DB failed: %v", err)
	}
	out, _, err = runCLI(t, "--home", home, "recall", "platypus_bootstrap")
	if err != nil || !strings.Contains(out, docPath) {
		t.Fatalf("recall on 603 DB failed to upgrade+answer: out=%q err=%v", out, err)
	}

	// 4. Item 9: ErrAborted maps to ExitTempFail (75).
	if code := cli.ExitCodeForError(index.ErrAborted); code != 75 || cli.ExitTempFail != 75 {
		t.Fatalf("ExitCodeForError(ErrAborted)=%d want 75", code)
	}
}
