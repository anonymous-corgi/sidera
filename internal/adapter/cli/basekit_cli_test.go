package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/basekit"
	"github.com/anonymous-corgi/sidera/internal/engine"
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

// TestBasekitAllCLICommandsAndFlagsValid (#214 packaging point 2) parses EVERY
// {{SIDERA_BIN}} command written in the embedded base rules, skills, and wiring
// files and verifies that the current CLI accepts every subcommand and flag.
func TestBasekitAllCLICommandsAndFlagsValid(t *testing.T) {
	dummy := strings.NewReplacer(
		"{{SIDERA_BIN}}", "sidera",
		"{{CONFIG_FILE}}", "/tmp/memory.yaml",
		"{{ROOT_DIR}}", "/tmp/kb",
		"{{ROOT_ID}}", "kb",
		"{{POLICY_FILE}}", "/tmp/kb/policy.yaml",
		"{{WORKER_ACTOR}}", "worker-1",
		"{{MAINTENANCE_ACTOR}}", "guardian-agent",
		"{{HUMAN_ACTOR}}", "alice-op",
		"{{HASHES_FILE}}", "/tmp/sidera.sha256",
		"<rel_path>", "notes/doc.md",
		"<file>", "/tmp/content.md",
		"<diff_file>", "/tmp/patch.diff",
		"<sha256>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<SHA>", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"<N>", "1",
		"<id>", "P-123",
		"<cursor>", "0",
		"<RFC3339>", "2026-12-08T00:00:00Z",
		"<query>", "sample query",
		"<one line>", "sample summary",
		"<one sentence>", "sample enriched summary",
		"<why>", "sample reason",
		"<note>", "sample note",
		"<evidence>", "sample evidence",
		"<alias>", "sample-alias",
		"<fix>", "fixed doc",
		"<what you verified>", "verified on disk",
	)

	checked := 0
	err := fs.WalkDir(basekit.Files, "files", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		raw, err := basekit.Files.ReadFile(path)
		if err != nil {
			return err
		}
		for lineNum, rawLine := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(rawLine)
			// Match either bare `{{SIDERA_BIN}} ...` or quoted `"{{SIDERA_BIN}}" ...`
			if !strings.HasPrefix(trimmed, "{{SIDERA_BIN}}") && !strings.HasPrefix(trimmed, "\"{{SIDERA_BIN}}\"") {
				continue
			}
			rendered := dummy.Replace(trimmed)
			toks := splitShellTokens(rendered)
			if len(toks) < 2 || toks[0] != "sidera" {
				t.Fatalf("%s:%d: unexpected command tokens %v", path, lineNum+1, toks)
			}
			args := toks[1:]

			root := NewRootCmd()
			// Strip leading persistent flags before Find() so Cobra locates the leaf subcommand cleanly.
			// Cobra's TraverseChildren / Find handles flags interleaved if we parse root flags or pass directly.
			sub, subArgs, ferr := root.Find(args)
			if ferr != nil {
				// Retry with persistent flags (--config <val>) moved after subcommand for Find().
				var movedFlags, rest []string
				for i := 0; i < len(args); i++ {
					if (args[i] == "--config" || args[i] == "-c") && i+1 < len(args) {
						movedFlags = append(movedFlags, args[i], args[i+1])
						i++
						continue
					}
					rest = append(rest, args[i])
				}
				sub, subArgs, ferr = root.Find(rest)
				if ferr != nil {
					t.Fatalf("%s:%d: command not found in CLI: %q -> %v", path, lineNum+1, trimmed, ferr)
				}
				subArgs = append(subArgs, movedFlags...)
			}
			if err := sub.ParseFlags(subArgs); err != nil {
				t.Fatalf("%s:%d: CLI rejected flags in %q: %v", path, lineNum+1, trimmed, err)
			}
			checked++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 15 {
		t.Fatalf("expected >= 15 CLI commands validated across basekit files, only checked %d", checked)
	}
}

// TestInstallBaseCommandEndToEnd verifies #214 packaging points 1, 3, 4, 5:
// single command renders all files, fills placeholders, stamps version+commit,
// produces valid JSON & loadable policy YAML, and leaves zero {{...}} tokens.
func TestInstallBaseCommandEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "installed")
	rootDir := filepath.Join(tmp, "kb")
	_ = os.MkdirAll(rootDir, 0o755)
	cfgFile := filepath.Join(tmp, "memory.yaml")

	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"install-base",
		"--out", outDir,
		"--root-dir", rootDir,
		"--root-id", "team-kb",
		"--config-file", cfgFile,
		"--sidera-bin", "/usr/local/bin/sidera",
		"--worker-actor", "worker-alpha",
		"--maintenance-actor", "guardian-agent",
		"--human-actor", "alice-op",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("install-base failed: %v\noutput:\n%s", err, buf.String())
	}

	var res basekit.InstallResult
	if err := json.Unmarshal(buf.Bytes(), &res); err != nil {
		t.Fatalf("parse install-base JSON: %v\nraw: %s", err, buf.String())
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
		if !strings.HasSuffix(f, ".json") {
			if !strings.Contains(text, Version) {
				t.Fatalf("installed file %q missing version stamp %q", f, Version)
			}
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

	// Verify policies/guardian-policy.yaml loads strictly with engine.LoadPolicy!
	polPath := filepath.Join(outDir, "policies", "guardian-policy.yaml")
	if _, err := engine.LoadPolicy(rootDir, polPath); err != nil {
		t.Fatalf("installed guardian-policy.yaml failed strict LoadPolicy: %v", err)
	}
}
