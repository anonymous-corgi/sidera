package mcpadapter_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/internal/index"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMCPToolsListAndAutoScan(t *testing.T) {
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "guide.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("# Guide\nversion one alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "mcp.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:  "0.6.2",
			AutoScan: time.Second,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer session.Close()

	// 1. tools/list == exactly 5 tools.
	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range toolsRes.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	want := []string{"sidera_catalog", "sidera_discover", "sidera_history", "sidera_recall", "sidera_restore"}
	if len(names) != 5 {
		t.Fatalf("got %d tools %v, want 5 %v", len(names), names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("tools=%v want %v", names, want)
		}
	}

	// 2. Call sidera_discover, sidera_recall, sidera_catalog.
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_discover", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("sidera_discover: %v", err)
	}
	recRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_recall", Arguments: map[string]any{"query": "alpha"}})
	if err != nil || recRes.IsError || len(recRes.Content) == 0 {
		t.Fatalf("sidera_recall failed: %+v err=%v", recRes, err)
	}
	if tc, ok := recRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, docPath) || strings.Contains(tc.Text, `"target_key"`) || strings.Contains(tc.Text, `"rel_path"`) || strings.Contains(tc.Text, "kb:guide.md") {
		t.Fatalf("sidera_recall MCP output should use abs path without legacy keys: %+v", recRes.Content)
	}
	catRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_catalog", Arguments: map[string]any{"view": "index"}})
	if err != nil || catRes.IsError || len(catRes.Content) == 0 {
		t.Fatalf("sidera_catalog failed: %+v err=%v", catRes, err)
	}
	if tc, ok := catRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, docPath) || strings.Contains(tc.Text, `"rel_path"`) || strings.Contains(tc.Text, "kb:guide.md") {
		t.Fatalf("sidera_catalog MCP output should use abs path without legacy keys: %+v", catRes.Content)
	}

	// Legacy root:rel must be rejected by MCP sidera_history with an absolute-path hint.
	legRes, legErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sidera_history",
		Arguments: map[string]any{"path": "kb:guide.md"},
	})
	if legErr == nil && (legRes == nil || !legRes.IsError) {
		t.Fatalf("expected MCP sidera_history to reject legacy root:rel, got %+v", legRes)
	}

	// 3. Edit file WITHOUT calling discover; verify 1s auto-scan captures the edit!
	if err := os.WriteFile(docPath, []byte("# Guide\nversion two beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)

	deadline := time.Now().Add(4 * time.Second)
	captured := false
	for time.Now().Before(deadline) {
		hRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "sidera_history",
			Arguments: map[string]any{"path": docPath},
		})
		if err == nil && !hRes.IsError && len(hRes.Content) > 0 {
			if tc, ok := hRes.Content[0].(*mcp.TextContent); ok {
				var parsed index.HistoryResponse
				if json.Unmarshal([]byte(tc.Text), &parsed) == nil && len(parsed.Entries) >= 2 && parsed.Path == docPath {
					captured = true
					break
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !captured {
		t.Fatal("auto-scan did not capture edited file within 4s")
	}

	// 4. Call sidera_restore to revert to version one.
	if rRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sidera_restore",
		Arguments: map[string]any{"path": docPath},
	}); err != nil || rRes.IsError {
		t.Fatalf("sidera_restore: res=%+v err=%v", rRes, err)
	}
	got, _ := os.ReadFile(docPath)
	if string(got) != "# Guide\nversion one alpha\n" {
		t.Fatalf("after sidera_restore: got %q", string(got))
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

func TestMCPAutoScanLogsRateLimitedBackupWarnings(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0555")
	}
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "guide.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Guide\ncontent\n"), 0o644)

	roBackup := filepath.Join(t.TempDir(), "ro-backup")
	if err := os.MkdirAll(roBackup, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(roBackup, 0o755) }()

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "warn.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: roBackup, Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	var logBuf syncBuffer
	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:      "0.6.2",
			AutoScan:     120 * time.Millisecond,
			WarnInterval: 5 * time.Second,
			LogWriter:    &logBuf,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "warn-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Wait across ~4 ticks so warning fires once and duplicates are rate-limited (Item 7/F8).
	time.Sleep(550 * time.Millisecond)
	cancel()
	_ = session.Close()
	<-srvDone

	logs := logBuf.String()
	count := strings.Count(logs, "backup failure(s)")
	if count != 1 {
		t.Fatalf("expected exactly 1 rate-limited backup failure log across multiple ticks, got %d:\n%s", count, logs)
	}
}

func TestMCPStdioSubprocess(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "stdio.db")
	docPath := filepath.Join(home, "kb", "hello.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Hello MCP\nstdio_smoke_probe_token\n"), 0o644)

	cfgYAML := "database: " + dbPath + "\nroots:\n  - {id: kb, path: kb, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(filepath.Join(home, "sidera.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "sidera")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/sidera")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sidera binary: %v\n%s", err, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "--home", home, "mcp")
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-smoke", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio subprocess: %v", err)
	}

	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(toolsRes.Tools) != 5 {
		t.Fatalf("stdio ListTools: len=%d err=%v", len(toolsRes.Tools), err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_discover", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("stdio sidera_discover: %v", err)
	}
	recRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_recall", Arguments: map[string]any{"query": "stdio_smoke_probe_token"}})
	if err != nil || recRes.IsError || len(recRes.Content) == 0 {
		t.Fatalf("stdio sidera_recall failed: %+v err=%v", recRes, err)
	}
	if tc, ok := recRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, docPath) || strings.Contains(tc.Text, "kb:hello.md") {
		t.Fatalf("stdio recall content unexpected: %+v", recRes.Content)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("stdio session close: %v", err)
	}
}

// TestMCPAutoScanCadenceCapturesWithinOneInterval verifies A1: a single MCP process
// captures consecutive edits at ~1x auto_scan cadence rather than skipping every second tick.
func TestMCPAutoScanCadenceCapturesWithinOneInterval(t *testing.T) {
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "note.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Note\nv1\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "cadence.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	const interval = 300 * time.Millisecond
	const maxCaptureWait = 480 * time.Millisecond // < 2*interval (600ms), allows generous race slack

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:  "0.6.2",
			AutoScan: interval,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "cadence-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	waitCopies := func(want int, limit time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		deadline := start.Add(limit)
		for time.Now().Before(deadline) {
			if hist, err := idx.History(ctx, docPath, ""); err == nil && len(hist.Entries) >= want {
				return time.Since(start)
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("expected >= %d backup copies within %v (auto_scan=%v)", want, limit, interval)
		return 0
	}

	// Tick 1 captures v1.
	waitCopies(1, 2*interval)

	// Edit immediately after tick 1 -> tick 2 (1 interval later) must capture v2, NOT skip to tick 3.
	if err := os.WriteFile(docPath, []byte("# Note\nv2 longer content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := waitCopies(2, maxCaptureWait); d > maxCaptureWait {
		t.Fatalf("v2 capture took %v > %v", d, maxCaptureWait)
	}

	// Edit immediately after tick 2 -> tick 3 (1 interval later) must capture v3 as well.
	if err := os.WriteFile(docPath, []byte("# Note\nv3 even longer content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := waitCopies(3, maxCaptureWait); d > maxCaptureWait {
		t.Fatalf("v3 capture took %v > %v", d, maxCaptureWait)
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

// TestMCPStartupScanRunsImmediatelyAndNonBlocking is the regression test for v0.6.2 Bug 4 (fable P1-3).
func TestMCPStartupScanRunsImmediatelyAndNonBlocking(t *testing.T) {
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "startup.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Startup\nstartup_scan_probe_token\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "startup.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		// Use a long 5m auto_scan cadence; startup discover must STILL run immediately!
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:  "0.6.2",
			AutoScan: 5 * time.Minute,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "startup-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Tool listing must not be blocked by startup scan.
	t0 := time.Now()
	if _, err := session.ListTools(ctx, &mcp.ListToolsParams{}); err != nil {
		t.Fatalf("ListTools blocked/failed: %v", err)
	}
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("ListTools took %v during startup scan", time.Since(t0))
	}

	// Within 2s (without calling sidera_discover), the startup scan must have captured a backup AND indexed startup.md!
	deadline := time.Now().Add(2 * time.Second)
	captured := false
	for time.Now().Before(deadline) {
		if entries, err := idx.Backup().History("kb", "startup.md"); err == nil && len(entries) == 1 {
			captured = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !captured {
		t.Fatal("sidera mcp did not run immediate startup discover within 2s (auto_scan=5m)")
	}
	recRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_recall", Arguments: map[string]any{"query": "startup_scan_probe_token"}})
	if err != nil || recRes.IsError || len(recRes.Content) == 0 {
		t.Fatalf("sidera_recall after startup scan failed: %+v err=%v", recRes, err)
	}
	if tc, ok := recRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, docPath) {
		t.Fatalf("sidera_recall after startup scan unexpected: %+v", recRes.Content)
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

// TestMCPStartupScanBypassesCadenceThrottleOnRecentIdleDB is the regression test for P1-2 (first half):
// even when last_scan_at is very recent (< auto_scan/2), MCP startup still runs one immediate
// discover to capture fresh edits (only skipping if another scan actually holds .scan.lock).
func TestMCPStartupScanBypassesCadenceThrottleOnRecentIdleDB(t *testing.T) {
	home := t.TempDir()
	v1Path := filepath.Join(home, "kb", "v1.md")
	freshPath := filepath.Join(home, "kb", "fresh_edit.md")
	_ = os.MkdirAll(filepath.Dir(v1Path), 0o755)
	_ = os.WriteFile(v1Path, []byte("# V1\nexisting doc\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "recent-startup.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Run a discover right now so last_scan_at is < 1 second old (far less than 5m / 2).
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Write a brand-new file immediately after discover.
	_ = os.WriteFile(freshPath, []byte("# Fresh\nstartup_bypass_cadence_probe\n"), 0o644)

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:  "0.6.2",
			AutoScan: 5 * time.Minute,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "recent-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	deadline := time.Now().Add(2 * time.Second)
	captured := false
	for time.Now().Before(deadline) {
		if entries, err := idx.Backup().History("kb", "fresh_edit.md"); err == nil && len(entries) == 1 {
			captured = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !captured {
		t.Fatal("MCP startup scan skipped fresh_edit.md due to cadence throttle despite idle scan lock")
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

// TestMCPReadToolsNonBlockingDuringActiveScanLock is the regression test for P1-2 (second half):
// while a scan holds <db>.scan.lock on a fresh/unindexed DB, MCP sidera_recall and sidera_catalog
// must NOT block on .scan.lock; they immediately serve the committed snapshot with an indexing note.
func TestMCPReadToolsNonBlockingDuringActiveScanLock(t *testing.T) {
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "doc.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Doc\nnonblocking_mcp_probe\n"), 0o644)

	dbPath := filepath.Join(t.TempDir(), "paused-first-scan.db")
	cfg := config.Default()
	cfg.Home = home
	cfg.Database = dbPath
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Hold <db>.scan.lock to simulate a paused first scan on an unindexed DB.
	unlock, acquired, err := fsutil.TryAcquireFileLock(dbPath + ".scan.lock")
	if err != nil || !acquired {
		t.Fatalf("acquire scan lock: acquired=%v err=%v", acquired, err)
	}
	defer func() { _ = unlock() }()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{
			Version:  "0.6.2",
			AutoScan: 5 * time.Minute,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "nb-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	callCtx, callCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer callCancel()

	recRes, err := session.CallTool(callCtx, &mcp.CallToolParams{Name: "sidera_recall", Arguments: map[string]any{"query": "nonblocking_mcp_probe"}})
	if err != nil || recRes.IsError || len(recRes.Content) == 0 {
		t.Fatalf("sidera_recall blocked or failed while scan lock held: res=%+v err=%v", recRes, err)
	}
	if tc, ok := recRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, "indexing_in_progress") || !strings.Contains(tc.Text, "indexing in progress") {
		t.Fatalf("sidera_recall missing indexing_in_progress note: %+v", recRes.Content)
	}

	for _, view := range []string{"l0", "targets", "roots", "index"} {
		catRes, err := session.CallTool(callCtx, &mcp.CallToolParams{Name: "sidera_catalog", Arguments: map[string]any{"view": view}})
		if err != nil || catRes.IsError || len(catRes.Content) == 0 {
			t.Fatalf("sidera_catalog(%s) blocked or failed while scan lock held: res=%+v err=%v", view, catRes, err)
		}
		if tc, ok := catRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, "indexing_in_progress") {
			t.Fatalf("sidera_catalog(%s) missing indexing_in_progress note: %+v", view, catRes.Content)
		}
	}

	// Release lock, run discover, and verify reads now return the doc without the indexing note.
	_ = unlock()
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_discover", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("sidera_discover after unlock: %v", err)
	}
	recAfter, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_recall", Arguments: map[string]any{"query": "nonblocking_mcp_probe"}})
	if err != nil || recAfter.IsError || len(recAfter.Content) == 0 {
		t.Fatalf("sidera_recall after discover: res=%+v err=%v", recAfter, err)
	}
	if tc, ok := recAfter.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, docPath) || strings.Contains(tc.Text, "indexing_in_progress") {
		t.Fatalf("sidera_recall after discover unexpected: %+v", recAfter.Content)
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

// TestMCPOutputsHaveNoNonAbsoluteIdentifiersOrTargetID is the MCP structural JSON check for P1-4 / fable P2-1.
func TestMCPOutputsHaveNoNonAbsoluteIdentifiersOrTargetID(t *testing.T) {
	home := t.TempDir()
	polV2 := filepath.Join(home, "kb", "policy-v2.md")
	polOld := filepath.Join(home, "kb", "policy-old.md")
	polBad := filepath.Join(home, "kb", "policy-bad.md")
	_ = os.MkdirAll(filepath.Dir(polV2), 0o755)
	_ = os.WriteFile(polV2, []byte("# Policy v2\nmcp_struct_probe live\n"), 0o644)
	_ = os.WriteFile(polOld, []byte("---\ncanonical_status: superseded\nsuperseded_by: policy-v2.md\n---\n# Policy Old\nmcp_struct_probe old\n"), 0o644)
	_ = os.WriteFile(polBad, []byte("---\ncanonical_status: superseded\nsuperseded_by: removed:gone.md\n---\n# Policy Bad\nmcp_struct_probe bad\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "mcp-struct.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{Version: "0.6.2", AutoScan: 0})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "struct-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_discover", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}

	checkJSON := func(label, raw string) {
		t.Helper()
		var decoded any
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatalf("%s invalid json: %v\n%s", label, err, raw)
		}
		var walk func(node any, where string)
		walk = func(node any, where string) {
			switch x := node.(type) {
			case map[string]any:
				for k, v := range x {
					if k == "target_id" || k == "target_key" || k == "rel_path" {
						t.Fatalf("%s.%s: forbidden key %q in MCP output: %s", label, where, k, raw)
					}
					if k == "path" || k == "parent_skill_path" || k == "superseded_by" {
						if s, ok := v.(string); !ok || !strings.HasPrefix(s, "/") {
							t.Fatalf("%s.%s.%s: non-absolute %#v in %s", label, where, k, v, raw)
						}
					}
					walk(v, where+"."+k)
				}
			case []any:
				for _, elem := range x {
					walk(elem, where)
				}
			}
		}
		walk(decoded, "root")
	}

	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"sidera_recall", map[string]any{"query": "mcp_struct_probe", "include_superseded": true}},
		{"sidera_catalog", map[string]any{"view": "l0"}},
		{"sidera_catalog", map[string]any{"view": "index"}},
		{"sidera_catalog", map[string]any{"view": "roots"}},
		{"sidera_catalog", map[string]any{"view": "targets"}},
		{"sidera_history", map[string]any{"path": polV2}},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.args})
		if err != nil || res.IsError || len(res.Content) == 0 {
			t.Fatalf("%s(%v) failed: %+v err=%v", call.name, call.args, res, err)
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s non-text content: %+v", call.name, res.Content)
		}
		checkJSON(call.name, tc.Text)
		if call.name == "sidera_recall" {
			if strings.Contains(tc.Text, "removed:gone.md") {
				t.Fatalf("unresolved superseded_by leaked into MCP recall: %s", tc.Text)
			}
			if !strings.Contains(tc.Text, `"superseded_by":"`+polV2+`"`) {
				t.Fatalf("expected resolved absolute superseded_by %q in MCP recall: %s", polV2, tc.Text)
			}
		}
	}

	cancel()
	_ = session.Close()
	<-srvDone
}

// TestMCPRestoreReloadsConfigFromDiskAndRefusesMovedRoot is the regression test for R-1:
// a long-lived MCP session must reload and validate sidera.yaml from disk on every restore
// call; if a root moved old -> new after session start, restoring an old/ path is refused
// and old/ bytes remain untouched.
func TestMCPRestoreReloadsConfigFromDiskAndRefusesMovedRoot(t *testing.T) {
	t.Setenv("SIDERA_HOME", "")
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_DB", "")

	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "mcp-r1.db")
	oldFile := filepath.Join(home, "old", "t.md")
	newFile := filepath.Join(home, "new", "t.md")
	_ = os.MkdirAll(filepath.Dir(oldFile), 0o755)
	_ = os.MkdirAll(filepath.Dir(newFile), 0o755)
	_ = os.WriteFile(oldFile, []byte("# Old\nold v1 backup\n"), 0o644)
	_ = os.WriteFile(newFile, []byte("# New\nnew v1 backup\n"), 0o644)

	cfgPath := filepath.Join(home, "sidera.yaml")
	cfgOldYAML := "database: " + dbPath + "\nroots:\n  - {id: kb, path: old, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgOldYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(config.LoadOptions{HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpadapter.Run(ctx, idx, srvTransport, mcpadapter.Options{Version: "0.6.2", AutoScan: 0})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "r1-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Initial discover in the running MCP session captures old/t.md under kb/t.md.
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_discover", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}

	// Move kb -> new in sidera.yaml on disk while MCP session stays alive; another process runs discover.
	cfgNewYAML := "database: " + dbPath + "\nroots:\n  - {id: kb, path: new, default_role: knowledge}\nbackup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 0}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgNewYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgNew, err := config.Load(config.LoadOptions{HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	idxOther, err := index.Open(ctx, cfgNew)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxOther.Discover(ctx, index.DiscoverOptions{}); err != nil {
		idxOther.Close()
		t.Fatal(err)
	}
	idxOther.Close()

	// Edit old/t.md and attempt sidera_restore on old/t.md from the STILL-RUNNING MCP session!
	const oldLive = "# Old\nold v2 live bytes must stay untouched\n"
	_ = os.WriteFile(oldFile, []byte(oldLive), 0o644)

	for _, sel := range []string{"", "1"} {
		args := map[string]any{"path": oldFile}
		if sel != "" {
			args["version"] = sel
		}
		res, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_restore", Arguments: args})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("R-1: running MCP session allowed restore of moved-out old/t.md (selector=%q): %+v", sel, res)
		}
	}
	if got, _ := os.ReadFile(oldFile); string(got) != oldLive {
		t.Fatalf("R-1: old/t.md bytes changed after refused MCP restore: got %q want %q", string(got), oldLive)
	}

	// Restoring new/t.md through the same running MCP session works using the reloaded config.
	_ = os.WriteFile(newFile, []byte("# New\nnew v2 edited\n"), 0o644)
	if res, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_restore", Arguments: map[string]any{"path": newFile}}); callErr != nil || res.IsError {
		t.Fatalf("expected MCP restore of new/t.md to succeed after config reload: res=%+v err=%v", res, callErr)
	}
	if got, _ := os.ReadFile(newFile); string(got) != "# New\nnew v1 backup\n" {
		t.Fatalf("restored new/t.md=%q want new v1 backup", string(got))
	}

	// If sidera.yaml becomes invalid on disk, MCP restore must fail closed without touching files.
	_ = os.WriteFile(cfgPath, []byte("roots: [invalid\n"), 0o644)
	_ = os.WriteFile(newFile, []byte("# New\nnew v3 untouchable\n"), 0o644)
	if res, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_restore", Arguments: map[string]any{"path": newFile}}); callErr == nil && (res == nil || !res.IsError) {
		t.Fatalf("expected MCP restore to fail closed on invalid sidera.yaml, got %+v", res)
	}
	if got, _ := os.ReadFile(newFile); string(got) != "# New\nnew v3 untouchable\n" {
		t.Fatalf("new/t.md modified despite invalid sidera.yaml: %q", string(got))
	}

	cancel()
	_ = session.Close()
	<-srvDone
}
