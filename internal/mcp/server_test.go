package mcpadapter_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/index"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: config.Duration(time.Second)}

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
			Version:  "0.6.0",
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
	if err != nil || recRes.IsError {
		t.Fatalf("sidera_recall failed: %+v err=%v", recRes, err)
	}
	catRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "sidera_catalog", Arguments: map[string]any{"view": "index"}})
	if err != nil || catRes.IsError {
		t.Fatalf("sidera_catalog failed: %+v err=%v", catRes, err)
	}

	// 3. Edit file WITHOUT calling discover; verify 1s auto-scan captures the edit!
	if err := os.WriteFile(docPath, []byte("# Guide\nversion two beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	captured := false
	for time.Now().Before(deadline) {
		hRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "sidera_history",
			Arguments: map[string]any{"target": "kb:guide.md"},
		})
		if err == nil && !hRes.IsError && len(hRes.Content) > 0 {
			if tc, ok := hRes.Content[0].(*mcp.TextContent); ok {
				var parsed index.HistoryResponse
				if json.Unmarshal([]byte(tc.Text), &parsed) == nil && len(parsed.Entries) >= 2 {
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
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sidera_restore",
		Arguments: map[string]any{"target": "kb:guide.md"},
	}); err != nil {
		t.Fatalf("sidera_restore: %v", err)
	}
	got, _ := os.ReadFile(docPath)
	if string(got) != "# Guide\nversion one alpha\n" {
		t.Fatalf("after sidera_restore: got %q", string(got))
	}

	cancel()
	_ = session.Close()
	<-srvDone
}
