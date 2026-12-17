package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anonymous-corgi/sidera"
	"github.com/anonymous-corgi/sidera/internal/cli"
	"github.com/anonymous-corgi/sidera/internal/index"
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

	// 2. init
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
	cfgYAML := "home: " + home + "\ndatabase: " + dbPath + "\nroots:\n  - {id: docs, path: docs, default_role: skill}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. discover & doctor
	if out, _, err := runCLI(t, "--home", home, "discover", "--json"); err != nil || !strings.Contains(out, `"indexed_count": 1`) {
		t.Fatalf("discover: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, "--home", home, "doctor", "--json"); err != nil || !strings.Contains(out, `"fts5_ready": true`) {
		t.Fatalf("doctor: out=%q err=%v", out, err)
	}

	// 4. recall with --explain --json
	recOut, _, err := runCLI(t, "--home", home, "recall", "--explain", "--json", "deploy")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	var recResp index.RecallResponse
	if err := json.Unmarshal([]byte(recOut), &recResp); err != nil || len(recResp.Targets) != 1 || recResp.Targets[0].ScoreBreakdown == nil {
		t.Fatalf("recall json unexpected: %q err=%v", recOut, err)
	}

	// 5. catalog views
	for _, view := range []string{"l0", "index", "roots", "targets"} {
		if _, _, err := runCLI(t, "--home", home, "catalog", "--view", view, "--json"); err != nil {
			t.Fatalf("catalog %s: %v", view, err)
		}
	}

	// 6. edit -> discover -> history -> history --show -> restore
	if err := os.WriteFile(docPath, []byte("---\ntitle: Deploy Runbook\n---\n# Deploy\nv2 content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	shown, _, err := runCLI(t, "--home", home, "history", "docs:runbook.md", "--show", hResp.Entries[1].SHA8)
	if err != nil || !strings.Contains(shown, "v1 content") {
		t.Fatalf("history --show: got=%q err=%v", shown, err)
	}
	if _, _, err := runCLI(t, "--home", home, "restore", "docs:runbook.md"); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restored, _ := os.ReadFile(docPath)
	if !strings.Contains(string(restored), "v1 content") {
		t.Fatalf("after restore got %q", restored)
	}

	// 7. Legacy config exits with ExitUsage (2).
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
	cfgYAML := "home: " + home + "\ndatabase: " + dbPath + "\nroots:\n  - {id: kb, path: kb, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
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
	cfg.Database = ":memory:"
	cfg.Roots = []sidera.RootConfig{{ID: "notes", Path: "notes", DefaultRole: "knowledge"}}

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
