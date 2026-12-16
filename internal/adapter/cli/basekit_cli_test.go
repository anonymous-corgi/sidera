package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/basekit"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/adapter/mcp"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// splitShellTokens performs simple shell-style tokenization supporting double
// and single quotes so embedded CLI examples can be validated against Cobra.
func splitShellTokens(line string) []string {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return tokens
}

// TestBasekitAllCLICommandsAndFlagsValid (#214, #227, #229) strictly validates:
//   - Every fenced AND inline {{SIDERA_BIN}} / sidera command across all basekit files
//     (subcommand resolution, flag parsing, positional arg validation, mutually exclusive
//     flags, and required enum values for --view, --task, --signal, --reason).
//   - wiring/mcp-worker.json command args parsed against Cobra's `mcp` subcommand.
//   - Every MCP tool name and argument name cited in basekit docs against live MCP schemas.
func TestBasekitAllCLICommandsAndFlagsValid(t *testing.T) {
	dummy := strings.NewReplacer(
		"{{SIDERA_BIN}}", "sidera",
		"{{CONFIG_FILE}}", "/tmp/memory.yaml",
		"{{ROOT_DIR}}", "/tmp/kb",
		"{{ROOT_ID}}", "kb",
		"{{POLICY_FILE}}", "/tmp/out/policies/guardian-policy.yaml",
		"{{WORKER_ACTOR}}", "worker-1",
		"{{MAINTENANCE_ACTOR}}", "guardian-agent",
		"{{HUMAN_ACTOR}}", "alice-op",
		"{{HASHES_FILE}}", "/tmp/sidera.sha256",
		"<rel_path>", "notes/doc.md",
		"<file>", "/tmp/content.md",
		"<diff_file>", "/tmp/patch.diff",
		"<sha256>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<SHA256>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<SHA>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<preview_post_sha>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<N>", "1",
		"<id>", "P-123",
		"<change_id>", "cchg_01TEST",
		"<cursor>", "0",
		"<next_cursor>", "0",
		"<RFC3339>", "2026-12-08T00:00:00Z",
		"<query>", "sample query",
		"<one line>", "sample summary",
		"<one sentence>", "sample enriched summary",
		"<why>", "sample reason",
		"<note>", "sample note",
		"<evidence>", "sample evidence",
		"<alias>", "sample-alias",
		"<fix>", "fixed doc",
		"<checked>", "verified current",
		"<fixed>", "updated doc",
		"<what you verified>", "verified on disk",
	)

	validViews := map[string]bool{
		"l0": true, "index": true, "roots": true, "targets": true,
		"sources": true, "proposals": true, "curation_history": true, "audit": true,
	}
	validTasks := map[string]bool{
		"stale": true, "duplicates": true, "suspects": true, "promotions": true,
		"dormant_sources": true, "drift": true, "pending_proposals": true,
		"unenriched_targets": true, "version_conflicts": true, "stale_stateful": true,
		"search_telemetry": true, "curation_anomalies": true,
		"direct_applies": true, "shared_signals": true,
	}
	validSignals := map[string]bool{
		"adopted": true, "verified": true, "misleading": true, "clear_misleading": true,
	}
	validReasons := map[string]bool{
		"human_approved": true, "high_confidence": true,
	}

	validateCLICmd := func(source string, toks []string, fullInvocation bool) {
		t.Helper()
		if len(toks) < 2 || toks[0] != "sidera" {
			t.Fatalf("%s: unexpected command tokens %v", source, toks)
		}
		args := toks[1:]
		root := NewRootCmd()
		var movedFlags, rest []string
		for i := 0; i < len(args); i++ {
			if (args[i] == "--config" || args[i] == "-c") && i+1 < len(args) {
				movedFlags = append(movedFlags, args[i], args[i+1])
				i++
				continue
			}
			rest = append(rest, args[i])
		}
		sub, subArgs, ferr := root.Find(rest)
		if ferr != nil || sub == nil || sub == root {
			t.Fatalf("%s: subcommand not found in CLI: %v -> %v", source, toks, ferr)
		}
		// Reject unresolved subcommand tokens that accidentally became positional args
		// on a parent command that expects subcommands (e.g., removed reflect subcommand).
		if sub.Name() == "reflect" && len(subArgs) > 0 && !strings.HasPrefix(subArgs[0], "-") {
			t.Fatalf("%s: unknown reflect subcommand %q in %v", source, subArgs[0], toks)
		}
		allSubArgs := append(append([]string(nil), subArgs...), movedFlags...)
		if err := sub.ParseFlags(allSubArgs); err != nil {
			t.Fatalf("%s: CLI rejected flags in %v: %v", source, toks, err)
		}
		posArgs := sub.Flags().Args()
		if fullInvocation && sub.Args != nil {
			if err := sub.Args(sub, posArgs); err != nil {
				t.Fatalf("%s: invalid positional args in %v (pos=%v): %v", source, toks, posArgs, err)
			}
		}

		// Validate enum flags and command-specific required/mutually-exclusive flags (#229).
		if v, err := sub.Flags().GetString("view"); err == nil && sub.Flags().Changed("view") {
			if !validViews[strings.ToLower(strings.TrimSpace(v))] {
				t.Fatalf("%s: invalid --view %q in %v", source, v, toks)
			}
		}
		if tasks, err := sub.Flags().GetStringSlice("task"); err == nil && sub.Flags().Changed("task") {
			for _, tk := range tasks {
				if !validTasks[strings.ToLower(strings.TrimSpace(tk))] {
					t.Fatalf("%s: invalid --task %q in %v", source, tk, toks)
				}
			}
		}
		if sig, err := sub.Flags().GetString("signal"); err == nil && sub.Flags().Changed("signal") {
			if !validSignals[strings.ToLower(strings.TrimSpace(sig))] {
				t.Fatalf("%s: invalid --signal %q in %v", source, sig, toks)
			}
		}
		if fullInvocation {
			switch sub.CommandPath() {
			case "sidera write":
				tgt, _ := sub.Flags().GetString("target")
				sum, _ := sub.Flags().GetString("summary")
				del, _ := sub.Flags().GetBool("delete")
				cf, _ := sub.Flags().GetString("content-file")
				ct, _ := sub.Flags().GetString("content")
				rsn, _ := sub.Flags().GetString("reason")
				if strings.TrimSpace(tgt) == "" || strings.TrimSpace(sum) == "" {
					t.Fatalf("%s: write missing required --target or --summary in %v", source, toks)
				}
				if del && (cf != "" || ct != "") {
					t.Fatalf("%s: write combines mutually exclusive --delete and --content/--content-file in %v", source, toks)
				}
				if !del && cf == "" && ct == "" {
					t.Fatalf("%s: write requires --delete or --content/--content-file in %v", source, toks)
				}
				if rsn != "" && !validReasons[strings.ToLower(strings.TrimSpace(rsn))] {
					t.Fatalf("%s: write invalid --reason %q in %v", source, rsn, toks)
				}
			case "sidera resolve":
				app, _ := sub.Flags().GetBool("approve")
				rej, _ := sub.Flags().GetBool("reject")
				rev, _ := sub.Flags().GetBool("revert")
				cnt := 0
				if app {
					cnt++
				}
				if rej {
					cnt++
				}
				if rev {
					cnt++
				}
				if cnt != 1 {
					t.Fatalf("%s: resolve requires exactly one of --approve/--reject/--revert in %v", source, toks)
				}
			case "sidera discover":
				modeCount := 0
				for _, f := range []string{"sync-proposals", "check-drift", "recompute-ranks", "repair-store-marker"} {
					if b, _ := sub.Flags().GetBool(f); b {
						modeCount++
					}
				}
				for _, f := range []string{"register-root", "retire-root"} {
					if s, _ := sub.Flags().GetString(f); strings.TrimSpace(s) != "" {
						modeCount++
					}
				}
				if ps, _ := sub.Flags().GetStringSlice("presaturate"); len(ps) > 0 {
					modeCount++
				}
				if modeCount > 1 {
					t.Fatalf("%s: discover combines mutually exclusive mode flags in %v", source, toks)
				}
			case "sidera discover curate":
				restoreID, _ := sub.Flags().GetString("restore")
				rid, _ := sub.Flags().GetString("root-id")
				rp, _ := sub.Flags().GetString("rel-path")
				if restoreID == "" && (rid == "" || rp == "") {
					t.Fatalf("%s: discover curate requires --restore or (--root-id and --rel-path) in %v", source, toks)
				}
			case "sidera reflect feedback":
				tk, _ := sub.Flags().GetString("target-key")
				sig, _ := sub.Flags().GetString("signal")
				if tk == "" || sig == "" {
					t.Fatalf("%s: reflect feedback missing required --target-key or --signal in %v", source, toks)
				}
			}
		}
	}

	// Build live MCP schema map (9 tools with EnableResolve=true) so every MCP tool
	// and argument cited in basekit docs is verified against the actual server (#229).
	ctx := context.Background()
	tmpCfg := config.Default()
	tmpCfg.Database.Path = filepath.Join(t.TempDir(), "kit-schema.db")
	eng, err := engine.Open(ctx, tmpCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	mcpSrv := mcpadapter.NewServer(eng, mcpadapter.Options{EnableResolve: true})
	sT, cT := mcp.NewInMemoryTransports()
	ss, err := mcpSrv.Connect(ctx, sT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "kit-validator", Version: "0.4.0"}, nil).Connect(ctx, cT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	mcpToolProps := make(map[string]map[string]bool)
	var collectSchemaProps func(prefix string, obj map[string]any, dst map[string]bool)
	collectSchemaProps = func(prefix string, obj map[string]any, dst map[string]bool) {
		rawProps, _ := obj["properties"].(map[string]any)
		for k, v := range rawProps {
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			dst[full] = true
			if sub, ok := v.(map[string]any); ok {
				collectSchemaProps(full, sub, dst)
			}
		}
	}
	for _, tool := range listed.Tools {
		props := make(map[string]bool)
		if b, merr := json.Marshal(tool.InputSchema); merr == nil {
			var sch map[string]any
			if json.Unmarshal(b, &sch) == nil {
				collectSchemaProps("", sch, props)
			}
		}
		mcpToolProps[tool.Name] = props
	}

	// #264 & #265: Verify MCP schemas expose repair_store_marker, clear_misleading,
	// and curation_updated, and verify CLI `revert --declared-reason` and `doctor` commit.
	schemaTextByTool := make(map[string]string, len(listed.Tools))
	for _, tool := range listed.Tools {
		if b, merr := json.Marshal(tool.InputSchema); merr == nil {
			schemaTextByTool[tool.Name] = string(b)
		}
	}
	if !strings.Contains(schemaTextByTool["sidera_discover"], "repair_store_marker") {
		t.Fatalf("#264: sidera_discover MCP schema missing repair_store_marker")
	}
	if !strings.Contains(schemaTextByTool["sidera_reflect"], "clear_misleading") {
		t.Fatalf("#264: sidera_reflect MCP schema missing clear_misleading")
	}
	if !strings.Contains(schemaTextByTool["sidera_watch"], "curation_updated") {
		t.Fatalf("#265: sidera_watch MCP schema missing curation_updated")
	}
	if revCmd, _, rerr := NewRootCmd().Find([]string{"revert"}); rerr != nil || revCmd.Flags().Lookup("declared-reason") == nil {
		t.Fatalf("#265: sidera revert CLI missing --declared-reason flag")
	}
	if mcpHelpCmd, _, merr := NewRootCmd().Find([]string{"mcp"}); merr != nil {
		t.Fatal(merr)
	} else if f := mcpHelpCmd.Flags().Lookup("enable-resolve"); f == nil || strings.Contains(strings.ToLower(f.Usage), "privileged curation") {
		t.Fatalf("#264: mcp --enable-resolve help should not say privileged curation: %v", f)
	}

	inlineCmdRe := regexp.MustCompile("`((?:\\{\\{SIDERA_BIN\\}\\}|sidera) [^`]+)`")
	mcpToolNameRe := regexp.MustCompile(`\bsidera_[a-z_]+\b`)
	mcpCallArgsRe := regexp.MustCompile("`(sidera_[a-z_]+)`\\s*\\(([^)]+)\\)")
	mcpWithArgsRe := regexp.MustCompile("`(sidera_[a-z_]+)`\\s+with\\s+(.+)")
	backtickFragRe := regexp.MustCompile("`([^`]+)`")
	identRe := regexp.MustCompile(`\b([a-z][a-z0-9_]*(?:\.[a-z][a-z0-9_]*)?)\b`)
	validateMCPArgFrags := func(path string, lineNum int, toolName, argSpec string) {
		props := mcpToolProps[toolName]
		for _, bt := range backtickFragRe.FindAllStringSubmatch(argSpec, -1) {
			frag := strings.TrimSpace(bt[1])
			if idx := strings.IndexByte(frag, '='); idx > 0 {
				frag = strings.TrimSpace(frag[:idx])
			}
			if frag == "" || strings.Contains(frag, " ") || strings.Contains(frag, "-") {
				continue
			}
			if idm := identRe.FindString(frag); idm == frag {
				if !props[idm] {
					t.Fatalf("%s:%d: unknown MCP argument %q for tool %q", path, lineNum+1, idm, toolName)
				}
			}
		}
	}

	checked := 0
	mcpRefsChecked := 0
	err = fs.WalkDir(basekit.Files, "files", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		raw, err := basekit.Files.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)

		// Validate wiring/mcp-worker.json args against Cobra `mcp` command (#229).
		if strings.HasSuffix(path, "mcp-worker.json") {
			rendered := basekit.Render(strings.TrimPrefix(path, "files/"), raw, basekit.InstallParams{
				OutDir: "/tmp/out", RootDir: "/tmp/kb", ConfigFile: "/tmp/memory.yaml", SideraBin: "sidera", WorkerActor: "worker-1",
			})
			var cfgObj struct {
				MCPServers map[string]struct {
					Command string   `json:"command"`
					Args    []string `json:"args"`
				} `json:"mcpServers"`
			}
			if uerr := json.Unmarshal(rendered, &cfgObj); uerr != nil {
				t.Fatalf("%s: invalid JSON: %v", path, uerr)
			}
			s, ok := cfgObj.MCPServers["sidera"]
			if !ok || len(s.Args) == 0 {
				t.Fatalf("%s: missing mcpServers.sidera.args", path)
			}
			validateCLICmd(path, append([]string{"sidera"}, s.Args...), true)
			checked++
			return nil
		}

		// Validate fenced lines, inline backtick commands, and MCP tool/arg mentions.
		inFence := false
		for lineNum, rawLine := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "```") {
				inFence = !inFence
				continue
			}
			if strings.HasPrefix(trimmed, "{{SIDERA_BIN}}") || strings.HasPrefix(trimmed, "\"{{SIDERA_BIN}}\"") {
				rendered := dummy.Replace(trimmed)
				toks := splitShellTokens(rendered)
				validateCLICmd(path+":"+string(rune('0'+lineNum%10)), toks, true)
				checked++
			} else if !inFence {
				for _, m := range inlineCmdRe.FindAllStringSubmatch(rawLine, -1) {
					cmdStr := strings.TrimSpace(dummy.Replace(m[1]))
					if strings.Contains(cmdStr, "...") || strings.Contains(cmdStr, "|") {
						continue
					}
					toks := splitShellTokens(cmdStr)
					if len(toks) <= 2 {
						root := NewRootCmd()
						if sub, _, ferr := root.Find(toks[1:]); ferr != nil || sub == nil || sub == root {
							t.Fatalf("%s:%d: unknown inline command %q", path, lineNum+1, m[1])
						}
						continue
					}
					validateCLICmd(path, toks, false)
					checked++
				}
			}

			// Validate every `sidera_*` tool name mentioned anywhere in Markdown files.
			if strings.HasSuffix(path, ".md") {
				for _, toolName := range mcpToolNameRe.FindAllString(rawLine, -1) {
					if toolName == "sidera_base" || toolName == "sidera_version" || toolName == "sidera_commit" {
						continue
					}
					if _, exists := mcpToolProps[toolName]; !exists {
						t.Fatalf("%s:%d: unknown MCP tool %q referenced in basekit doc", path, lineNum+1, toolName)
					}
					mcpRefsChecked++
				}
				// Validate argument names in BOTH `sidera_<tool>` (`arg1`, `arg2`, ...)
				// AND `sidera_<tool>` with `arg1` ... snippets (#229, #253).
				for _, m := range mcpCallArgsRe.FindAllStringSubmatch(rawLine, -1) {
					validateMCPArgFrags(path, lineNum, m[1], m[2])
				}
				for _, m := range mcpWithArgsRe.FindAllStringSubmatch(rawLine, -1) {
					validateMCPArgFrags(path, lineNum, m[1], m[2])
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 18 {
		t.Fatalf("expected >= 18 CLI commands validated across basekit files, only checked %d", checked)
	}
	if mcpRefsChecked < 10 {
		t.Fatalf("expected >= 10 MCP tool references validated across basekit files, only checked %d", mcpRefsChecked)
	}
}

// TestInstallBaseCommandEndToEnd verifies #214 & #227 packaging guarantees:
//   - Renders all 7 files, stamps version+commit, leaves zero {{...}} tokens.
//   - Installed guardian-policy.yaml loads cleanly with zero PolicyWarnings.
//   - Refuses --out inside --root-dir.
//   - Refuses overwriting modified files without --force; succeeds with --force.
//   - Properly JSON-escapes quotes/backslashes in mcp-worker.json.
func TestInstallBaseCommandEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "installed")
	rootDir := filepath.Join(tmp, "kb")
	_ = os.MkdirAll(rootDir, 0o755)
	cfgFile := filepath.Join(tmp, "memory.yaml")

	runInstall := func(extra ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		args := append([]string{
			"install-base",
			"--out", outDir,
			"--root-dir", rootDir,
			"--root-id", "team-kb",
			"--config-file", cfgFile,
			"--sidera-bin", "/usr/local/bin/sidera",
			"--worker-actor", "worker-alpha",
			"--maintenance-actor", "guardian-agent",
			"--human-actor", "alice-op",
		}, extra...)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	outStr, err := runInstall()
	if err != nil {
		t.Fatalf("install-base failed: %v\noutput:\n%s", err, outStr)
	}

	var res basekit.InstallResult
	if err := json.Unmarshal([]byte(outStr), &res); err != nil {
		t.Fatalf("parse install-base JSON: %v\nraw: %s", err, outStr)
	}
	if len(res.Files) != 7 {
		t.Fatalf("expected 7 installed base files, got %d: %v", len(res.Files), res.Files)
	}

	for _, f := range res.Files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read installed %q: %v", f, err)
		}
		text := string(raw)
		if strings.Contains(text, "{{") || strings.Contains(text, "}}") {
			t.Fatalf("installed file %q still contains unresolved placeholder:\n%s", f, text)
		}
		if !strings.HasSuffix(f, ".json") && !strings.Contains(text, Version) {
			t.Fatalf("installed file %q missing version stamp %q", f, Version)
		}
	}

	// Verify wiring/mcp-worker.json is strictly valid JSON.
	mcpRaw, err := os.ReadFile(filepath.Join(outDir, "wiring", "mcp-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mcpObj map[string]any
	if err := json.Unmarshal(mcpRaw, &mcpObj); err != nil {
		t.Fatalf("installed mcp-worker.json is not valid JSON: %v\n%s", err, string(mcpRaw))
	}

	// Verify policies/guardian-policy.yaml loads strictly with ZERO policy warnings (#227/#230).
	polPath := filepath.Join(outDir, "policies", "guardian-policy.yaml")
	pol, err := engine.LoadPolicy(rootDir, polPath)
	if err != nil {
		t.Fatalf("installed guardian-policy.yaml failed strict LoadPolicy: %v", err)
	}
	if warns := engine.PolicyWarnings(pol); len(warns) > 0 {
		t.Fatalf("installed guardian-policy.yaml emitted unexpected PolicyWarnings: %v", warns)
	}

	// #227: Modify an installed file -> second install without --force MUST refuse!
	ruleFile := filepath.Join(outDir, "rules", "sidera.md")
	_ = os.WriteFile(ruleFile, []byte("# Custom edited rule\n"), 0o644)
	if _, err := runInstall(); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("#227: expected install-base to refuse overwriting modified file without --force, got %v", err)
	}
	// With --force, overwrite succeeds!
	if _, err := runInstall("--force"); err != nil {
		t.Fatalf("#227: expected install-base --force to succeed, got %v", err)
	}

	// #227: --out inside --root-dir MUST be refused!
	insideOut := filepath.Join(rootDir, "kit-inside")
	if _, err := basekit.Install(basekit.InstallParams{
		OutDir: insideOut, RootDir: rootDir, ConfigFile: cfgFile,
	}); err == nil || !strings.Contains(err.Error(), "--root-dir") {
		t.Fatalf("#227: expected install-base to refuse --out inside --root-dir, got %v", err)
	}

	// #227: Quotes & backslashes in worker actor / paths produce strictly valid JSON in mcp-worker.json!
	quotedOut := filepath.Join(tmp, "quoted-out")
	if _, err := basekit.Install(basekit.InstallParams{
		OutDir: quotedOut, RootDir: rootDir, ConfigFile: filepath.Join(tmp, `mem"cfg.yaml`),
		SideraBin: `/bin/sidera"bin`, WorkerActor: `worker"quote\1`,
	}); err != nil {
		t.Fatalf("#227: install with quoted actor/path failed: %v", err)
	}
	qRaw, err := os.ReadFile(filepath.Join(quotedOut, "wiring", "mcp-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	var qObj map[string]any
	if err := json.Unmarshal(qRaw, &qObj); err != nil {
		t.Fatalf("#227: mcp-worker.json with quoted actor/path is invalid JSON: %v\n%s", err, string(qRaw))
	}
}
