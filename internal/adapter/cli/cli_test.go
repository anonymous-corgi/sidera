package cli_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/adapter/cli"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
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

func TestCLIExitCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"ok", nil, cli.ExitOK},
		{"internal", errors.New("disk I/O failure"), cli.ExitInternal},
		{"invalid_input", fmt.Errorf("%w: bad flag", memory.ErrInvalidInput), cli.ExitUsage},
		{"cobra_unknown_flag", errors.New("unknown flag: --bogus"), cli.ExitUsage},
		{"not_found", fmt.Errorf("%w: proposal missing", memory.ErrNotFound), cli.ExitNotFound},
		{"sql_no_rows", sql.ErrNoRows, cli.ExitNotFound},
		{"forbidden", fmt.Errorf("%w: Tier 2 blocked", memory.ErrForbidden), cli.ExitForbidden},
		{"conflict", fmt.Errorf("%w: patch_rev mismatch", memory.ErrConflict), cli.ExitConflict},
		{"needs_rebase", engine.ErrNeedsRebase, cli.ExitConflict},
	}
	for _, tc := range tests {
		if got := cli.ExitCodeForError(tc.err); got != tc.want {
			t.Fatalf("#132 ExitCodeForError(%s): got %d, want %d", tc.name, got, tc.want)
		}
	}
}

// splitShellArgs performs lightweight shell-style tokenization for doc command linting.
func splitShellArgs(line string) []string {
	var args []string
	var cur strings.Builder
	inQuote := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == ' ' || c == '\t' {
			if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	return args
}

// TestMaintenanceSessionPromptCLISyntax verifies #130 automatically: every
// `sidera ...` command documented in examples/prompts/maintenance-session.md
// must resolve to a valid cobra subcommand, parse all flags without unknown-flag
// errors, and satisfy positional arg validators!
func TestMaintenanceSessionPromptCLISyntax(t *testing.T) {
	docPath := filepath.Join("..", "..", "..", "examples", "prompts", "maintenance-session.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read maintenance-session.md: %v", err)
	}
	content := string(raw)

	var commands []string
	// Extract from fenced bash blocks.
	fenceRe := regexp.MustCompile("(?s)```bash\\n(.*?)```")
	for _, m := range fenceRe.FindAllStringSubmatch(content, -1) {
		for _, line := range strings.Split(m[1], "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "sidera ") {
				commands = append(commands, line)
			}
		}
	}
	// Also extract inline backtick commands starting with `sidera ` (skipping trailing `...` ellipses).
	inlineRe := regexp.MustCompile("`(sidera [^`]+)`")
	for _, m := range inlineRe.FindAllStringSubmatch(content, -1) {
		line := strings.TrimSpace(m[1])
		if strings.Contains(line, "...") {
			continue
		}
		commands = append(commands, line)
	}
	if len(commands) < 10 {
		t.Fatalf("#130: expected >=10 sidera commands in maintenance-session.md, found %d", len(commands))
	}

	for _, cmdLine := range commands {
		toks := splitShellArgs(cmdLine)
		if len(toks) < 2 || toks[0] != "sidera" {
			continue
		}
		// Replace numeric placeholders like <patch_rev> so IntVar flags parse cleanly.
		args := make([]string, 0, len(toks)-1)
		for _, tok := range toks[1:] {
			if tok == "<patch_rev>" {
				tok = "1"
			}
			args = append(args, tok)
		}
		root := cli.NewRootCmd()
		target, remArgs, err := root.Find(args)
		if err != nil {
			t.Fatalf("#130 invalid command %q: Find error: %v", cmdLine, err)
		}
		if target == nil || target == root {
			t.Fatalf("#130 command %q did not resolve to a subcommand", cmdLine)
		}
		if err := target.ParseFlags(remArgs); err != nil {
			t.Fatalf("#130 invalid flags in %q: %v", cmdLine, err)
		}
		posArgs := target.Flags().Args()
		if target.Args != nil {
			if err := target.Args(target, posArgs); err != nil {
				t.Fatalf("#130 invalid positional args in %q (args=%v): %v", cmdLine, posArgs, err)
			}
		}
	}
}


func TestRound4_134_EnvActorNeverConfersHumanIdentity(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "a.md"), []byte("# A\nline1\n"), 0o644)

	cfgPath := filepath.Join(tmp, "memory.yaml")
	dbPath := filepath.Join(tmp, "memory.db")
	cfgYAML := fmt.Sprintf(`version: 1
database:
  path: %s
governance:
  human_actors:
    - alice-op
write_roots:
  - id: ws
    path: %s
    access_mode: read_write
    promotion_policy: human_review
`, dbPath, wsDir)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// #134: SIDERA_ACTOR set to configured human identity MUST be refused on propose, resolve, and revert!
	t.Setenv("SIDERA_ACTOR", "alice-op")
	for _, args := range [][]string{
		{"reflect", "propose", "--kind", "custom", "--scope", "docs", "--target-ref", "ws:docs/a.md", "--summary", "test"},
		{"resolve", "P-1", "--approve", "--apply-write"},
		{"revert", "P-1"},
	} {
		c := cli.NewRootCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SetArgs(append([]string{"--config", cfgPath}, args...))
		err := c.Execute()
		if err == nil {
			t.Fatalf("#134: expected SIDERA_ACTOR=alice-op to be refused on %v", args)
		}
		if code := cli.ExitCodeForError(err); code != cli.ExitForbidden {
			t.Fatalf("#134: expected ExitForbidden (4) for SIDERA_ACTOR=alice-op on %v, got %d (%v)", args, code, err)
		}
	}

	// Explicit --actor alice-op bypasses SIDERA_ACTOR check and succeeds!
	c := cli.NewRootCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetArgs([]string{"--config", cfgPath, "reflect", "propose", "--actor", "alice-op", "--kind", "custom", "--scope", "docs", "--target-ref", "ws:docs/a.md", "--summary", "explicit ok"})
	if err := c.Execute(); err != nil {
		t.Fatalf("#134: explicit --actor alice-op failed: %v", err)
	}

	// Agent identity via SIDERA_ACTOR=guardian-agent works cleanly.
	t.Setenv("SIDERA_ACTOR", "guardian-agent")
	c2 := cli.NewRootCmd()
	buf.Reset()
	c2.SetOut(&buf)
	c2.SetErr(&buf)
	c2.SetArgs([]string{"--config", cfgPath, "reflect", "propose", "--kind", "custom", "--scope", "docs", "--target-ref", "ws:docs/a.md", "--summary", "agent env ok"})
	if err := c2.Execute(); err != nil {
		t.Fatalf("#134: SIDERA_ACTOR=guardian-agent failed: %v", err)
	}
}
