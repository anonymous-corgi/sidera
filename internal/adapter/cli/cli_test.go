package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/adapter/cli"
)

func TestCLIInitTildeGuardReinforceFlagsAndDoctor(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	cfgPath := filepath.Join(homeDir, "my-sidera.yaml")
	dbPath := filepath.Join(homeDir, "my-sidera.db")
	customContent := "version: 1\ndatabase:\n  path: " + dbPath + "\nlifecycle:\n  quorum_live_apply: false\n"
	if err := os.WriteFile(cfgPath, []byte(customContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. init --out ~/my-sidera.yaml without --force MUST NOT overwrite existing config!
	cmd := cli.NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"init", "--out", "~/my-sidera.yaml"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init with existing ~/ config failed: %v\noutput: %s", err, out.String())
	}
	afterInit, _ := os.ReadFile(cfgPath)
	if string(afterInit) != customContent {
		t.Fatalf("init --out ~/... overwrote existing config without --force!\ngot:\n%s", string(afterInit))
	}

	// 2. reflect propose ADD + REINFORCE using --ev-* flags works end-to-end.
	runCLI := func(args ...string) string {
		t.Helper()
		c := cli.NewRootCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SetArgs(append([]string{"--config", cfgPath}, args...))
		if err := c.Execute(); err != nil {
			t.Fatalf("sidera %v failed: %v\noutput: %s", args, err, buf.String())
		}
		return buf.String()
	}

	runCLI("reflect", "propose",
		"--id", "P-cli-reinf",
		"--kind", "custom",
		"--scope", "docs",
		"--target-ref", "docs:guide.md",
		"--summary", "cli reinforce test",
	)
	reinfOut := runCLI("reflect", "propose",
		"--decision", "REINFORCE",
		"--target-proposal-id", "P-cli-reinf",
		"--ev-kind", "verified",
		"--ev-root-conv-id", "conv-cli",
		"--ev-task-id", "task-cli",
		"--ev-task-type", "testing",
	)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(reinfOut), &parsed); err != nil {
		t.Fatalf("unmarshal reinforce output: %v\nraw: %s", err, reinfOut)
	}
	if parsed["status"] != "applied" || parsed["action"] != "REINFORCE" {
		t.Fatalf("unexpected reinforce response: %+v", parsed)
	}

	// 3. doctor succeeds cleanly on healthy local DB.
	docOut := runCLI("doctor")
	if !strings.Contains(docOut, `"integrity_ok": true`) {
		t.Fatalf("unexpected doctor output: %s", docOut)
	}
}

func TestCLIInitHonorsEnvAndRejectsInvalidFlagCombos(t *testing.T) {
	// #66: init honors SIDERA_CONFIG when --out and -c are omitted.
	tmp := t.TempDir()
	envCfg := filepath.Join(tmp, "env-memory.yaml")
	t.Setenv("SIDERA_CONFIG", envCfg)
	t.Setenv("HOME", tmp)

	c := cli.NewRootCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetArgs([]string{"init", "--db", filepath.Join(tmp, "env.db")})
	if err := c.Execute(); err != nil {
		t.Fatalf("#66: init with SIDERA_CONFIG failed: %v\nout: %s", err, buf.String())
	}
	if _, err := os.Stat(envCfg); err != nil {
		t.Fatalf("#66: expected init to write %q from SIDERA_CONFIG, err=%v", envCfg, err)
	}

	// #67: Reject mutually exclusive / no-op flag combos cleanly.
	cases := [][]string{
		{"discover", "--check-drift", "--sync-proposals"},
		{"discover", "--untracked"},
		{"discover", "--manifest", "/tmp/m.json"},
		{"resolve", "P-1", "--approve", "--force"},
		{"resolve", "P-1", "--reject", "--apply-write"},
		{"resolve", "P-1", "--reject", "--allow-protected"},
	}
	for _, args := range cases {
		cmd := cli.NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--config", envCfg}, args...))
		if err := cmd.Execute(); err == nil {
			t.Fatalf("#67: expected error for invalid CLI flag combo %v", args)
		}
	}
}
