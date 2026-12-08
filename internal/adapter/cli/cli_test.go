package cli_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	customContent := "version: 1\ndatabase:\n  path: " + dbPath + "\nlifecycle:\n  guardian_live_apply: false\n"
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
		"--rationale", "confirmed again in testing",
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
		// #154: Refusal must NEVER echo the human handle or tell an agent to pass --actor <handle>!
		if strings.Contains(err.Error(), "alice-op") {
			t.Fatalf("#154: SIDERA_ACTOR refusal leaked human handle in error message: %v", err)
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

func TestRound4_152_MaintenanceSessionSOPExecutesCleanlyInSandbox(t *testing.T) {
	t.Setenv("SIDERA_ACTOR", "")
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	propStore := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(propStore, 0o755)

	docBody := "# Guide\n\nline 1\nline 2\n"
	headBody := "# Spec V2\nCurrent canonical spec.\n"
	oldBody := "# Spec V1\nLegacy spec.\n"
	newBody := "# Renamed Doc\nNew home.\n"
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "guide.md"), []byte(docBody), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "spec-v2.md"), []byte(headBody), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "spec-v1.md"), []byte(oldBody), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "new.md"), []byte(newBody), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	polYAML := `max_diff_lines_default: 100
risk_classes:
  tier1_doc:
    max_diff_lines: 100
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`
	_ = os.WriteFile(polPath, []byte(polYAML), 0o644)

	cfgPath := filepath.Join(tmp, "memory.yaml")
	cfgYAML := fmt.Sprintf(`version: 1
database:
  path: %s
proposal_store:
  dir: %s
governance:
  human_actors:
    - alice-op
lifecycle:
  guardian_live_apply: true
write_roots:
  - id: ws
    path: %s
    access_mode: read_write
    promotion_policy: guardian
    policy_file: %s
`, filepath.Join(tmp, "memory.db"), propStore, wsDir, polPath)
	_ = os.WriteFile(cfgPath, []byte(cfgYAML), 0o644)

	runCLI := func(args ...string) string {
		t.Helper()
		c := cli.NewRootCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append([]string{"--config", cfgPath}, args...))
		if err := c.Execute(); err != nil {
			t.Fatalf("command %v failed: %v\noutput: %s", args, err, out.String())
		}
		return out.String()
	}

	// Seed sandbox: presaturate, memories (mem_id, mem_a, mem_b), curation entries for deleted/old/new,
	// two Tier-1 proposals (one to approve+apply, one to reject), and a patch file for propose.
	runCLI("discover", "--actor", "guardian-agent")
	sumHex := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}

	// Create 3 memories for archive, merge/supersede, and dismiss tests.
	recMem := func(title, summary string) string {
		out := runCLI("record", "--actor", "worker-1", "--decision", "ADD", "--scope", "docs", "--title", title, "--summary", summary)
		var resp memory.RecordResponse
		_ = json.Unmarshal([]byte(out), &resp)
		return resp.MemoryID
	}
	memArchive := recMem("Stale ephemeral note", "Old temporary fact")
	memA := recMem("Deploy tip A", "Use atomic rename for deploys")
	memB := recMem("Deploy tip B", "Use atomic rename during deploys")
	memDisA := recMem("Distinct A", "First distinct rule")
	memDisB := recMem("Distinct B", "Second distinct rule")

	// Seed curation entries for old_path (to rename->new_path --merge) and deleted_path (to --remove).
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "old-ren.md"), []byte("# Old Ren\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "deleted.md"), []byte("# Deleted\n"), 0o644)
	runCLI("discover", "--actor", "guardian-agent")
	runCLI("discover", "curate", "--actor", "guardian-agent", "--root-id", "ws", "--rel-path", "docs/old-ren.md", "--enriched-summary", "Old ren summary")
	runCLI("discover", "curate", "--actor", "guardian-agent", "--root-id", "ws", "--rel-path", "docs/new.md", "--enriched-summary", "New summary")
	runCLI("discover", "curate", "--actor", "guardian-agent", "--root-id", "ws", "--rel-path", "docs/deleted.md", "--enriched-summary", "Deleted summary")
	_ = os.Remove(filepath.Join(wsDir, "docs", "old-ren.md"))
	_ = os.Remove(filepath.Join(wsDir, "docs", "deleted.md"))

	// Seed patch files & two worker proposals (one for reject, one for dry-run + approve + evidence).
	patchApply := filepath.Join(tmp, "apply.diff")
	_ = os.WriteFile(patchApply, []byte("--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,4 +1,4 @@\n # Guide\n \n line 1\n-line 2\n+line 2 updated\n"), 0o644)
	patchReject := filepath.Join(tmp, "reject.diff")
	_ = os.WriteFile(patchReject, []byte("--- a/docs/spec-v1.md\n+++ b/docs/spec-v1.md\n@@ -1,2 +1,2 @@\n # Spec V1\n-Legacy spec.\n+Bad edit.\n"), 0o644)

	createProp := func(id, targetRef, baseSHA, patchFile string) (int, string) {
		out := runCLI("reflect", "propose", "--actor", "worker-1", "--id", id, "--decision", "ADD",
			"--kind", "file_patch", "--change-kind", "modify", "--risk-class", "tier1_doc",
			"--scope", "docs", "--target-ref", targetRef, "--base-sha", baseSHA,
			"--summary", "Proposal "+id, "--rationale", "Test rationale", "--patch-file", patchFile)
		var resp memory.ReflectResponse
		_ = json.Unmarshal([]byte(out), &resp)
		return resp.Proposal.PatchRev, resp.Proposal.PatchSHA
	}
	revApply, shaApply := createProp("P-SOP-APPLY", "ws:docs/guide.md", sumHex(docBody), patchApply)
	_, _ = createProp("P-SOP-REJECT", "ws:docs/spec-v1.md", sumHex(oldBody), patchReject)

	// Extract EVERY fenced bash `sidera ...` command from examples/prompts/maintenance-session.md
	// and EXECUTE it against this real seeded sandbox!
	docPath := filepath.Join("..", "..", "..", "examples", "prompts", "maintenance-session.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}
	fenceRe := regexp.MustCompile("(?s)```bash\\n(.*?)```")
	var commands []string
	for _, m := range fenceRe.FindAllStringSubmatch(string(raw), -1) {
		for _, line := range strings.Split(m[1], "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "sidera ") {
				commands = append(commands, line)
			}
		}
	}
	if len(commands) < 14 {
		t.Fatalf("#152: expected >=14 fenced SOP commands, found %d", len(commands))
	}

	patchForPropose := filepath.Join(tmp, "propose-new.diff")
	_ = os.WriteFile(patchForPropose, []byte("--- a/docs/new.md\n+++ b/docs/new.md\n@@ -1,2 +1,2 @@\n # Renamed Doc\n-New home.\n+New home promoted.\n"), 0o644)

	for _, cmdLine := range commands {
		toks := splitShellArgs(cmdLine)
		if len(toks) < 2 || toks[0] != "sidera" {
			continue
		}
		isReject := strings.Contains(cmdLine, "--reject")
		isDismiss := strings.Contains(cmdLine, "reflect dismiss") && strings.Contains(cmdLine, "duplicate_pair")
		isPropose := strings.Contains(cmdLine, "reflect propose")

		args := make([]string, 0, len(toks)-1)
		for _, tok := range toks[1:] {
			switch tok {
			case "<proposal_id>":
				if isReject {
					tok = "P-SOP-REJECT"
				} else {
					tok = "P-SOP-APPLY"
				}
			case "<patch_rev>":
				tok = fmt.Sprintf("%d", revApply)
			case "<patch_sha>":
				tok = shaApply
			case "<root_id>":
				tok = "ws"
			case "<rel_path>":
				tok = "docs/guide.md"
			case "<head_path>":
				tok = "docs/spec-v2.md"
			case "<old_path>":
				if strings.Contains(cmdLine, "--rename-to") {
					tok = "docs/old-ren.md"
				} else {
					tok = "docs/spec-v1.md"
				}
			case "<new_path>":
				tok = "docs/new.md"
			case "<deleted_path>":
				tok = "docs/deleted.md"
			case "<root_id:rel_path>":
				if isPropose {
					tok = "ws:docs/new.md"
				} else {
					tok = "ws:docs/guide.md"
				}
			case "<root_id:head_path>":
				tok = "ws:docs/spec-v2.md"
			case "<mem_id>":
				if isPropose {
					tok = memDisA
				} else {
					tok = memArchive
				}
			case "<mem_a>":
				tok = memA
			case "<mem_b>":
				tok = memB
			case "<mem_a>|<mem_b>":
				if isDismiss {
					tok = memDisA + "|" + memDisB
				} else {
					tok = memA + "|" + memB
				}
			case "<query>":
				tok = "Guide"
			case "<scope>":
				tok = "docs"
			case "<sha256>":
				tok = sumHex(newBody)
			case "<patch_file>":
				tok = patchForPropose
			case "<session_id>":
				tok = "guardian-session-1"
			case "<task_id>":
				tok = "review-tier2-1"
			}
			args = append(args, tok)
		}
		// Execute the real command end-to-end against the seeded guardian sandbox!
		runCLI(args...)
	}

	// #161 bullet 5: Also execute EVERY concrete inline backtick `sidera ...` command
	// from maintenance-session.md (e.g. both inline `sidera revert` lines and
	// `sidera discover --retire-root`) so removing `--actor` from an inline command FAILS!
	// Seed a runtime non-config root for `--retire-root` and a second applied proposal
	// so every inline `sidera revert` executes against a real applied proposal.
	rtDir := filepath.Join(tmp, "stale-runtime-root")
	_ = os.MkdirAll(rtDir, 0o755)
	_ = os.WriteFile(filepath.Join(rtDir, "tmp.md"), []byte("# Temp\n"), 0o644)
	runtimeRootID := "stale-rt"
	runCLI("discover", "--actor", "guardian-agent", "--register-root", rtDir, "--root-id", runtimeRootID)

	// Seed a second applied proposal for the second inline `sidera revert` command.
	patchApply2 := filepath.Join(tmp, "apply2.diff")
	_ = os.WriteFile(patchApply2, []byte("--- a/docs/spec-v2.md\n+++ b/docs/spec-v2.md\n@@ -1,2 +1,2 @@\n # Spec V2\n-Current canonical spec.\n+Current canonical spec rev2.\n"), 0o644)
	revApply2, shaApply2 := createProp("P-SOP-APPLY-2", "ws:docs/spec-v2.md", sumHex(headBody), patchApply2)
	runCLI("resolve", "P-SOP-APPLY-2", "--approve", "--apply-write", "--rev", fmt.Sprintf("%d", revApply2), "--patch-sha", shaApply2, "--actor", "guardian-agent")

	// Strip fenced code blocks before scanning inline backtick commands.
	noFences := fenceRe.ReplaceAllString(string(raw), "")
	inlineRe := regexp.MustCompile("`(sidera [^`]+)`")
	revertQueue := []string{"P-SOP-APPLY", "P-SOP-APPLY-2"}
	inlineExecuted := 0
	for _, m := range inlineRe.FindAllStringSubmatch(noFences, -1) {
		cmdLine := strings.TrimSpace(m[1])
		// Skip abbreviated syntax summaries containing "..." or "|" option lists.
		if strings.Contains(cmdLine, "...") || strings.Contains(cmdLine, "|") {
			continue
		}
		toks := splitShellArgs(cmdLine)
		if len(toks) < 2 || toks[0] != "sidera" {
			continue
		}
		args := make([]string, 0, len(toks)-1)
		for _, tok := range toks[1:] {
			switch tok {
			case "<root_id>":
				if strings.Contains(cmdLine, "--retire-root") {
					tok = runtimeRootID
				} else {
					tok = "ws"
				}
			case "<proposal_id>":
				if strings.Contains(cmdLine, "revert") && len(revertQueue) > 0 {
					tok = revertQueue[0]
					revertQueue = revertQueue[1:]
				} else {
					tok = "P-SOP-APPLY"
				}
			}
			args = append(args, tok)
		}
		runCLI(args...)
		inlineExecuted++
	}
	if inlineExecuted < 3 {
		t.Fatalf("#161: expected >=3 concrete inline SOP commands executed (retire-root + 2x revert), executed %d", inlineExecuted)
	}
}

func TestRound4_89_153_ExcludeIgnoreCombineAndExitCodes(t *testing.T) {
	t.Setenv("SIDERA_ACTOR", "")
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "keep.md"), []byte("# Keep\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "skip-a.md"), []byte("# Skip A\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "skip-b.md"), []byte("# Skip B\n"), 0o644)

	cfgPath := filepath.Join(tmp, "memory.yaml")
	cfgYAML := fmt.Sprintf(`version: 1
database:
  path: %s
scan_roots:
  - id: ws
    path: %s
    access_mode: scan_only
`, filepath.Join(tmp, "memory.db"), wsDir)
	_ = os.WriteFile(cfgPath, []byte(cfgYAML), 0o644)

	// #89: --exclude skip-a.md --ignore skip-b.md MUST exclude BOTH files!
	c := cli.NewRootCmd()
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SetArgs([]string{"--config", cfgPath, "discover", "--exclude", "skip-a.md", "--ignore", "skip-b.md"})
	if err := c.Execute(); err != nil {
		t.Fatalf("#89 discover with --exclude and --ignore failed: %v", err)
	}
	var discResp memory.DiscoverResponse
	_ = json.Unmarshal(buf.Bytes(), &discResp)
	if discResp.IndexedCount != 1 || len(discResp.Targets) != 1 || discResp.Targets[0].RelPath != "keep.md" {
		t.Fatalf("#89: expected only keep.md indexed when both --exclude and --ignore passed, got %+v", discResp.Targets)
	}

	// #89: --exclude with --sync-proposals MUST be rejected with ExitUsage (2)!
	c2 := cli.NewRootCmd()
	buf.Reset()
	c2.SetOut(&buf)
	c2.SetErr(&buf)
	c2.SetArgs([]string{"--config", cfgPath, "discover", "--sync-proposals", "--exclude", "skip-a.md"})
	err := c2.Execute()
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage {
		t.Fatalf("#89: expected ExitUsage (2) for --sync-proposals --exclude, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// #153: record --op archive on unknown memory MUST return ExitNotFound (3)!
	c3 := cli.NewRootCmd()
	buf.Reset()
	c3.SetOut(&buf)
	c3.SetErr(&buf)
	c3.SetArgs([]string{"--config", cfgPath, "record", "--op", "archive", "--target-id", "mem_missing_xyz"})
	err = c3.Execute()
	if err == nil || cli.ExitCodeForError(err) != cli.ExitNotFound {
		t.Fatalf("#153: expected ExitNotFound (3) for archive unknown memory, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// #153: discover curate on missing file MUST return ExitNotFound (3)!
	c4 := cli.NewRootCmd()
	buf.Reset()
	c4.SetOut(&buf)
	c4.SetErr(&buf)
	c4.SetArgs([]string{"--config", cfgPath, "discover", "curate", "--actor", "guardian-agent", "--root-id", "ws", "--rel-path", "no-such-file.md", "--title", "X"})
	err = c4.Execute()
	if err == nil || cli.ExitCodeForError(err) != cli.ExitNotFound {
		t.Fatalf("#153: expected ExitNotFound (3) for curate missing file, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// #139 + #153: doctor with invalid policy_file MUST fail with ExitUsage (2)!
	badCfgPath := filepath.Join(tmp, "bad-policy.yaml")
	badCfg := fmt.Sprintf(`version: 1
database:
  path: %s
write_roots:
  - id: ws
    path: %s
    access_mode: read_write
    promotion_policy: guardian
    policy_file: ./does-not-exist-policy.yaml
`, filepath.Join(tmp, "bad.db"), wsDir)
	_ = os.WriteFile(badCfgPath, []byte(badCfg), 0o644)
	c5 := cli.NewRootCmd()
	buf.Reset()
	c5.SetOut(&buf)
	c5.SetErr(&buf)
	c5.SetArgs([]string{"--config", badCfgPath, "doctor"})
	err = c5.Execute()
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage {
		t.Fatalf("#139/#153: expected doctor with bad policy_file to fail with ExitUsage (2), got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
}

func TestReReview_P2a_CLIDryRunStrictlyReadOnlyFromStartup(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	propDir := filepath.Join(tmp, "proposals")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "note.md"), []byte("# Note\nline 1\n"), 0o644)

	polPath := filepath.Join(wsDir, "sidera-policy.yaml")
	_ = os.WriteFile(polPath, []byte(`max_diff_lines_default: 100
risk_classes:
  doc_edit:
    max_added_lines: 100
path_rules:
  - glob: "docs/**"
    risk_class: doc_edit
`), 0o644)

	// 1. Non-existent DB path: resolve --dry-run MUST fail without creating the DB or its parent dir.
	freshDBDir := filepath.Join(tmp, "fresh-sub")
	freshDB := filepath.Join(freshDBDir, "memory.db")
	freshCfgPath := filepath.Join(tmp, "fresh.yaml")
	_ = os.WriteFile(freshCfgPath, []byte(fmt.Sprintf(`version: 1
database:
  path: %s
proposal_store:
  dir: %s
governance:
  human_actors: ["alice"]
lifecycle:
  guardian_live_apply: true
write_roots:
  - id: ws
    path: %s
    access_mode: read_write
    default_role: reference
    promotion_policy: guardian
    policy_file: sidera-policy.yaml
`, freshDB, propDir, wsDir)), 0o644)

	runCLI := func(args ...string) (string, error) {
		cmd := cli.NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	_, err := runCLI("--config", freshCfgPath, "resolve", "prop_missing", "--approve", "--dry-run", "--actor", "guardian-agent", "--rev", "1")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitNotFound {
		t.Fatalf("P2a: expected ExitNotFound (3) for --dry-run on non-existent DB, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
	if _, statErr := os.Stat(freshDBDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("P2a: resolve --dry-run MUST NOT create DB directory %s (statErr=%v)", freshDBDir, statErr)
	}
	if _, statErr := os.Stat(freshDB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("P2a: resolve --dry-run MUST NOT create DB file %s (statErr=%v)", freshDB, statErr)
	}

	// 2. Initialize DB cleanly via doctor and create a real proposal.
	if out, err := runCLI("--config", freshCfgPath, "doctor"); err != nil {
		t.Fatalf("doctor init failed: %v\n%s", err, out)
	}
	baseBytes, _ := os.ReadFile(filepath.Join(wsDir, "docs", "note.md"))
	sum := sha256.Sum256(baseBytes)
	baseSHA := hex.EncodeToString(sum[:])
	patch := "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,2 +1,3 @@\n # Note\n line 1\n+line 2\n"
	patchFile := filepath.Join(tmp, "note.patch")
	_ = os.WriteFile(patchFile, []byte(patch), 0o644)
	propOut, err := runCLI(
		"--config", freshCfgPath, "reflect", "propose",
		"--kind", "file_patch",
		"--target-ref", "ws:docs/note.md",
		"--summary", "Add line 2",
		"--rationale", "Dry-run read-only verification",
		"--base-sha", baseSHA,
		"--patch-file", patchFile,
		"--actor", "worker-1",
	)
	if err != nil {
		t.Fatalf("propose failed: %v\n%s", err, propOut)
	}
	var propResp memory.ReflectResponse
	if err := json.Unmarshal([]byte(propOut), &propResp); err != nil || propResp.Proposal == nil {
		t.Fatalf("decode propose response: err=%v out=%s", err, propOut)
	}
	pid := propResp.Proposal.ProposalID
	patchSHA := propResp.Proposal.PatchSHA

	queryCounts := func() (role string, audits int) {
		sdb, err := sql.Open("sqlite", freshDB)
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer sdb.Close()
		if err := sdb.QueryRow(`SELECT default_role FROM knowledge_roots WHERE root_id = 'ws'`).Scan(&role); err != nil {
			t.Fatalf("query root role: %v", err)
		}
		if err := sdb.QueryRow(`SELECT COUNT(*) FROM audit_events`).Scan(&audits); err != nil {
			t.Fatalf("query audit count: %v", err)
		}
		return role, audits
	}
	roleBefore, auditsBefore := queryCounts()

	// 3. Edit memory.yaml (pending default_role change) WITHOUT running doctor.
	// Both resolve --dry-run and revert --dry-run MUST fail with ExitConflict (5)
	// and MUST NOT sync knowledge_roots or append audit_events!
	driftedCfg := strings.Replace(func() string {
		b, _ := os.ReadFile(freshCfgPath)
		return string(b)
	}(), "default_role: reference", "default_role: knowledge", 1)
	_ = os.WriteFile(freshCfgPath, []byte(driftedCfg), 0o644)

	_, err = runCLI("--config", freshCfgPath, "resolve", pid, "--approve", "--apply-write", "--dry-run", "--actor", "guardian-agent", "--rev", "1", "--patch-sha", patchSHA)
	if err == nil || cli.ExitCodeForError(err) != cli.ExitConflict || !strings.Contains(err.Error(), "sidera doctor") {
		t.Fatalf("P2a: expected ExitConflict prompting sidera doctor on unsynced config in resolve --dry-run, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
	_, err = runCLI("--config", freshCfgPath, "revert", pid, "--dry-run", "--actor", "guardian-agent")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitConflict || !strings.Contains(err.Error(), "sidera doctor") {
		t.Fatalf("P2a: expected ExitConflict prompting sidera doctor on unsynced config in revert --dry-run, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
	roleAfterDrift, auditsAfterDrift := queryCounts()
	if roleAfterDrift != roleBefore || auditsAfterDrift != auditsBefore {
		t.Fatalf("P2a: --dry-run mutated DB on unsynced config! role %q->%q audits %d->%d", roleBefore, roleAfterDrift, auditsBefore, auditsAfterDrift)
	}

	// 4. Sync config with doctor; now resolve --dry-run succeeds with ZERO mutations/lockfiles.
	if out, err := runCLI("--config", freshCfgPath, "doctor"); err != nil {
		t.Fatalf("doctor sync failed: %v\n%s", err, out)
	}
	_, auditsAfterDoctor := queryCounts()
	_ = os.Remove(freshDB + ".lock")
	_ = os.Remove(freshDB + ".migrate.lock")

	dryOut, err := runCLI("--config", freshCfgPath, "resolve", pid, "--approve", "--apply-write", "--dry-run", "--actor", "guardian-agent", "--rev", "1", "--patch-sha", patchSHA)
	if err != nil {
		t.Fatalf("P2a: synced resolve --dry-run failed: %v\n%s", err, dryOut)
	}
	var dryResp memory.ResolveResponse
	if err := json.Unmarshal([]byte(dryOut), &dryResp); err != nil || !dryResp.DryRun || dryResp.Status != "dry_run" {
		t.Fatalf("P2a: unexpected resolve --dry-run response: err=%v out=%s", err, dryOut)
	}
	if _, statErr := os.Stat(freshDB + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("P2a: resolve --dry-run created .lock file")
	}
	if _, statErr := os.Stat(freshDB + ".migrate.lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("P2a: resolve --dry-run created .migrate.lock file")
	}
	_, auditsAfterDryResolve := queryCounts()
	if auditsAfterDryResolve != auditsAfterDoctor {
		t.Fatalf("P2a: resolve --dry-run wrote audit_events (%d -> %d)", auditsAfterDoctor, auditsAfterDryResolve)
	}

	// 5. Live-apply, remove lockfiles, then verify revert --dry-run also leaves zero side effects.
	if out, err := runCLI("--config", freshCfgPath, "resolve", pid, "--approve", "--apply-write", "--actor", "guardian-agent", "--rev", "1", "--patch-sha", patchSHA); err != nil {
		t.Fatalf("live resolve failed: %v\n%s", err, out)
	}
	_, auditsAfterLive := queryCounts()
	_ = os.Remove(freshDB + ".lock")
	_ = os.Remove(freshDB + ".migrate.lock")

	revDryOut, err := runCLI("--config", freshCfgPath, "revert", pid, "--dry-run", "--actor", "guardian-agent")
	if err != nil {
		t.Fatalf("P2a: synced revert --dry-run failed: %v\n%s", err, revDryOut)
	}
	var revDryResp memory.ResolveResponse
	if err := json.Unmarshal([]byte(revDryOut), &revDryResp); err != nil || !revDryResp.DryRun || revDryResp.Status != "dry_run" {
		t.Fatalf("P2a: unexpected revert --dry-run response: err=%v out=%s", err, revDryOut)
	}
	if _, statErr := os.Stat(freshDB + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("P2a: revert --dry-run created .lock file")
	}
	_, auditsAfterDryRevert := queryCounts()
	if auditsAfterDryRevert != auditsAfterLive {
		t.Fatalf("P2a: revert --dry-run wrote audit_events (%d -> %d)", auditsAfterLive, auditsAfterDryRevert)
	}

	// 6. Legacy schema (user_version < 7): EVERY entry point (resolve --dry-run, doctor,
	//    catalog, discover --retire-root) MUST return the same refusal naming oldDB and
	//    directing rebuild via 'sidera discover' (never looping on 'sidera doctor'),
	//    without modifying the DB or creating .migrate.lock / backup files!
	oldDB := filepath.Join(tmp, "old-schema.db")
	sdb, err := sql.Open("sqlite", oldDB)
	if err != nil {
		t.Fatalf("create old-schema db: %v", err)
	}
	if _, err := sdb.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatalf("set user_version=5: %v", err)
	}
	_ = sdb.Close()
	oldBytesBefore, _ := os.ReadFile(oldDB)
	oldCfgPath := filepath.Join(tmp, "old-schema.yaml")
	_ = os.WriteFile(oldCfgPath, []byte(fmt.Sprintf("version: 1\ndatabase:\n  path: %s\n", oldDB)), 0o644)
	for _, cmdArgs := range [][]string{
		{"--config", oldCfgPath, "resolve", pid, "--approve", "--dry-run", "--actor", "guardian-agent", "--rev", "1"},
		{"--config", oldCfgPath, "doctor"},
		{"--config", oldCfgPath, "catalog"},
		{"--config", oldCfgPath, "discover", "--retire-root", "rt", "--actor", "guardian-agent"},
	} {
		_, err = runCLI(cmdArgs...)
		if err == nil || !strings.Contains(err.Error(), oldDB) ||
			!strings.Contains(err.Error(), "sidera discover") ||
			!strings.Contains(err.Error(), "SQLite-only") ||
			strings.Contains(err.Error(), "sidera doctor") {
			t.Fatalf("legacy schema (%v): expected unified legacy refusal naming %s, got err=%v", cmdArgs, oldDB, err)
		}
	}
	if _, statErr := os.Stat(oldDB + ".migrate.lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("legacy schema: created .migrate.lock on refused old schema DB")
	}
	oldBytesAfter, _ := os.ReadFile(oldDB)
	if !bytes.Equal(oldBytesBefore, oldBytesAfter) {
		t.Fatalf("legacy schema: DB file bytes changed after refused commands")
	}
}

func TestRound9_175_ConfigLoadAndValidationExitCode2(t *testing.T) {
	// #196: Isolate HOME so a failed config validation during regression/mutation
	// runs can never open or upgrade the developer's default ~/.local/share/sidera/memory.db.
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)

	runCLI := func(args ...string) (string, error) {
		cmd := cli.NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	// 1. Retired lifecycle.quorum_live_apply -> ExitUsage (2) with config path & line.
	cfgQuorumFlag := filepath.Join(tmp, "quorum-flag.yaml")
	_ = os.WriteFile(cfgQuorumFlag, []byte("version: 1\nlifecycle:\n  quorum_live_apply: true\n"), 0o644)
	_, err := runCLI("--config", cfgQuorumFlag, "doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), cfgQuorumFlag) || !strings.Contains(err.Error(), "quorum_live_apply") {
		t.Fatalf("#175: expected ExitUsage (2) with config path for quorum_live_apply, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// 2. Retired promotion_policy: quorum -> ExitUsage (2) with config path & root ID.
	cfgQuorumPol := filepath.Join(tmp, "quorum-pol.yaml")
	_ = os.WriteFile(cfgQuorumPol, []byte(fmt.Sprintf("version: 1\nwrite_roots:\n  - id: legacy-root\n    path: %s\n    promotion_policy: quorum\n", wsDir)), 0o644)
	_, err = runCLI("--config", cfgQuorumPol, "doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), cfgQuorumPol) || !strings.Contains(err.Error(), "legacy-root") {
		t.Fatalf("#175: expected ExitUsage (2) with config path & root id for promotion_policy: quorum, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// 3. Unknown YAML key -> ExitUsage (2).
	cfgBadKey := filepath.Join(tmp, "bad-key.yaml")
	_ = os.WriteFile(cfgBadKey, []byte("version: 1\nunknown_top_key: true\n"), 0o644)
	_, err = runCLI("--config", cfgBadKey, "doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage {
		t.Fatalf("#175: expected ExitUsage (2) for unknown config key, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// 4. SIDERA_REQUIRE_CONFIG=1 with no config -> ExitUsage (2).
	t.Setenv("SIDERA_REQUIRE_CONFIG", "1")
	t.Setenv("SIDERA_CONFIG", "")
	_, err = runCLI("doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage {
		t.Fatalf("#175: expected ExitUsage (2) for SIDERA_REQUIRE_CONFIG=1 without config, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
	t.Setenv("SIDERA_REQUIRE_CONFIG", "")

	// 5. #183: Duplicate root IDs and duplicate resolved paths -> ExitUsage (2) naming both entries!
	wsDir2 := filepath.Join(tmp, "ws2")
	_ = os.MkdirAll(wsDir2, 0o755)
	cfgDupID := filepath.Join(tmp, "dup-id.yaml")
	_ = os.WriteFile(cfgDupID, []byte(fmt.Sprintf("version: 1\nwrite_roots:\n  - id: kb\n    path: %s\n  - id: kb\n    path: %s\n", wsDir, wsDir2)), 0o644)
	_, err = runCLI("--config", cfgDupID, "doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), "duplicate root id") || !strings.Contains(err.Error(), "write_roots[0]") || !strings.Contains(err.Error(), "write_roots[1]") {
		t.Fatalf("#183: expected ExitUsage (2) naming both duplicate root IDs, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
	cfgDupPath := filepath.Join(tmp, "dup-path.yaml")
	_ = os.WriteFile(cfgDupPath, []byte(fmt.Sprintf("version: 1\nscan_roots:\n  - id: r1\n    path: %s\nwrite_roots:\n  - id: r2\n    path: %s\n", wsDir, wsDir)), 0o644)
	_, err = runCLI("--config", cfgDupPath, "doctor")
	if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), "duplicate root path") || !strings.Contains(err.Error(), "scan_roots[0]") || !strings.Contains(err.Error(), "write_roots[0]") {
		t.Fatalf("#183: expected ExitUsage (2) naming both duplicate root paths, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}

	// 6. #187: Invalid access_mode, default_role, external_sources[].kind, and overlapping writable roots -> ExitUsage (2) on doctor & normal commands!
	subDir := filepath.Join(wsDir, "inner")
	_ = os.MkdirAll(subDir, 0o755)
	for name, body := range map[string]string{
		"bad_access_mode":  fmt.Sprintf("version: 1\nwrite_roots:\n  - id: w\n    path: %s\n    access_mode: bogus\n", wsDir),
		"bad_default_role": fmt.Sprintf("version: 1\nwrite_roots:\n  - id: w\n    path: %s\n    default_role: wizard\n", wsDir),
		"bad_source_kind":  "version: 1\nexternal_sources:\n  - source_id: s1\n    scope: global\n    kind: nosql\n    location: /tmp/x\n    description: test\n",
		"overlap_writable": fmt.Sprintf("version: 1\nwrite_roots:\n  - id: outer\n    path: %s\n  - id: inner\n    path: %s\n", wsDir, subDir),
	} {
		p := filepath.Join(tmp, name+".yaml")
		_ = os.WriteFile(p, []byte(body), 0o644)
		_, err = runCLI("--config", p, "doctor")
		if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), p) {
			t.Fatalf("#187 (%s): expected ExitUsage (2) with config path on doctor, got err=%v code=%d", name, err, cli.ExitCodeForError(err))
		}
		_, err = runCLI("--config", p, "catalog")
		if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage {
			t.Fatalf("#187 (%s): expected ExitUsage (2) on catalog, got err=%v code=%d", name, err, cli.ExitCodeForError(err))
		}
	}

	// 7. #196 (residual #187): A config write_root overlapping an existing runtime-registered
	//    active writable root exits 2 (ExitUsage) on doctor, catalog, AND resolve --dry-run
	//    with an actionable retire hint instead of looping on 'run sidera doctor'!
	rtDB := filepath.Join(tmp, "rt-overlap.db")
	rtCfg1 := filepath.Join(tmp, "rt1.yaml")
	_ = os.WriteFile(rtCfg1, []byte(fmt.Sprintf("version: 1\ndatabase:\n  path: %s\n", rtDB)), 0o644)
	if _, err := runCLI("--config", rtCfg1, "discover", "--register-root", subDir, "--root-id", "rt-inner", "--access-mode", "read_write", "--actor", "guardian-agent"); err != nil {
		t.Fatalf("#196 setup runtime root: %v", err)
	}
	rtCfg2 := filepath.Join(tmp, "rt2.yaml")
	_ = os.WriteFile(rtCfg2, []byte(fmt.Sprintf("version: 1\ndatabase:\n  path: %s\nwrite_roots:\n  - id: cfg-outer\n    path: %s\n", rtDB, wsDir)), 0o644)
	for _, cmdArgs := range [][]string{
		{"--config", rtCfg2, "doctor"},
		{"--config", rtCfg2, "catalog"},
		{"--config", rtCfg2, "resolve", "P-1", "--approve", "--dry-run", "--actor", "guardian-agent"},
	} {
		_, err = runCLI(cmdArgs...)
		if err == nil || cli.ExitCodeForError(err) != cli.ExitUsage || !strings.Contains(err.Error(), "retire-root rt-inner") {
			t.Fatalf("#196 (%v): expected ExitUsage (2) with retire hint for runtime overlap, got err=%v code=%d", cmdArgs, err, cli.ExitCodeForError(err))
		}
	}
	// #200: The exact hinted '--retire-root rt-inner' command MUST work directly against
	// rtCfg2 without manually editing memory.yaml first, unblocking subsequent doctor/catalog!
	if _, err := runCLI("--config", rtCfg2, "discover", "--retire-root", "rt-inner", "--actor", "guardian-agent"); err != nil {
		t.Fatalf("#200: expected --retire-root rt-inner to succeed against overlapping rtCfg2, got %v", err)
	}
	if _, err := runCLI("--config", rtCfg2, "doctor"); err != nil {
		t.Fatalf("#200: expected doctor to succeed immediately after retiring overlapping runtime root, got %v", err)
	}
	// Retiring a config-declared root via --retire-root MUST still fail with ExitForbidden (4)!
	if _, err := runCLI("--config", rtCfg2, "discover", "--retire-root", "cfg-outer", "--actor", "guardian-agent"); err == nil || cli.ExitCodeForError(err) != cli.ExitForbidden {
		t.Fatalf("#200: expected ExitForbidden (4) when retiring config-declared root cfg-outer, got err=%v code=%d", err, cli.ExitCodeForError(err))
	}
}
