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
	if err != nil || !strings.Contains(out, "0.6.0") {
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

	// 4. recall with --explain text (includes constituent factors) & --json
	recTxt, _, err := runCLI(t, "--home", home, "recall", "--explain", "deploy")
	if err != nil || !strings.Contains(recTxt, "role=") || !strings.Contains(recTxt, "inlink=") || !strings.Contains(recTxt, "fresh=") {
		t.Fatalf("recall --explain text unexpected: %q err=%v", recTxt, err)
	}
	recOut, _, err := runCLI(t, "--home", home, "recall", "--explain", "--json", "deploy")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	var recResp index.RecallResponse
	if err := json.Unmarshal([]byte(recOut), &recResp); err != nil || len(recResp.Targets) != 1 || recResp.Targets[0].ScoreBreakdown == nil {
		t.Fatalf("recall json unexpected: %q err=%v", recOut, err)
	}

	// 5. catalog views (including L0 text printing budgeted target list, gpt P2-07) + --changed-since implies targets (F11)
	l0Txt, _, err := runCLI(t, "--home", home, "catalog", "--view", "l0")
	if err != nil || !strings.Contains(l0Txt, "targets (1/1):") || !strings.Contains(l0Txt, "docs:runbook.md") {
		t.Fatalf("catalog l0 text should include target list: out=%q err=%v", l0Txt, err)
	}
	for _, view := range []string{"l0", "index", "roots", "targets"} {
		if _, _, err := runCLI(t, "--home", home, "catalog", "--view", view, "--json"); err != nil {
			t.Fatalf("catalog %s: %v", view, err)
		}
	}
	csOut, _, err := runCLI(t, "--home", home, "catalog", "--changed-since", "24h", "--json")
	if err != nil || !strings.Contains(csOut, `"view": "targets"`) {
		t.Fatalf("catalog --changed-since should imply targets: out=%q err=%v", csOut, err)
	}
	if _, _, badErr := runCLI(t, "--home", home, "catalog", "--view", "l0", "--changed-since", "24h"); badErr == nil || cli.ExitCodeForError(badErr) != cli.ExitUsage {
		t.Fatalf("expected ExitUsage for --view l0 --changed-since, got %v", badErr)
	}

	// 6. edit -> discover -> history -> history --show -> uncaptured edit -> restore (reports captured current!)
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\n---\n# Deploy\nv2 content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)
	if _, _, err := runCLI(t, "--home", home, "discover"); err != nil {
		t.Fatal(err)
	}
	hOut, _, err := runCLI(t, "--home", home, "history", "docs:runbook.md", "--json")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var hResp index.HistoryResponse
	if err := json.Unmarshal([]byte(hOut), &hResp); err != nil || len(hResp.Entries) != 2 {
		t.Fatalf("history unexpected: %q err=%v", hOut, err)
	}
	shown, _, err := runCLI(t, "--home", home, "history", "docs:runbook.md", "--show", hResp.Entries[1].SHA16[:8])
	if err != nil || !strings.Contains(shown, "v1 content") {
		t.Fatalf("history --show: got=%q err=%v", shown, err)
	}
	// Make an uncaptured v3 edit so restore text reports captured current!
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\n---\n# Deploy\nv3 uncaptured\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rOut, _, err := runCLI(t, "--home", home, "restore", "docs:runbook.md", hResp.Entries[1].SHA16)
	if err != nil || !strings.Contains(rOut, "captured current as") {
		t.Fatalf("restore text should report captured current: out=%q err=%v", rOut, err)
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
