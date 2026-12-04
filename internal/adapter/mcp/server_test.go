package mcpadapter_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	mcpadapter "github.com/anonymous-corgi/sidera/internal/adapter/mcp"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPServerToolRegistrationAndEndToEndCall(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "mcp.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	srv := mcpadapter.NewServer(eng, mcpadapter.Options{Version: "0.1.0-test"})
	srvT, cliT := mcp.NewInMemoryTransports()

	srvSession, err := srv.Connect(ctx, srvT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer srvSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	cliSession, err := client.Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cliSession.Close()

	// Verify all 6 tools are registered.
	listed, err := cliSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(listed.Tools) != 6 {
		t.Fatalf("expected 6 MCP tools, got %d", len(listed.Tools))
	}

	// Call sidera_record via MCP.
	recRes, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_record",
		Arguments: map[string]any{
			"scope":   "project:sidera",
			"title":   "MCP round-trip test",
			"summary": "Verified 6-verb MCP server over in-memory transport.",
		},
	})
	if err != nil || recRes.IsError {
		t.Fatalf("sidera_record failed: err=%v res=%+v", err, recRes)
	}

	// Call sidera_recall via MCP.
	recallRes, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_recall",
		Arguments: map[string]any{
			"scope": "project:sidera",
			"query": "MCP round-trip",
		},
	})
	if err != nil || recallRes.IsError {
		t.Fatalf("sidera_recall failed: err=%v res=%+v", err, recallRes)
	}

	var parsed memory.RecallResponse
	b, _ := json.Marshal(recallRes.StructuredContent)
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("decode structured recall: %v", err)
	}
	if len(parsed.Memories) != 1 || parsed.Memories[0].Title != "MCP round-trip test" {
		t.Fatalf("unexpected recalled memories: %+v", parsed)
	}

	// Verify optional fields on ProposalDraft (e.g. SUPERSEDE without scope/target_ref/summary)
	// and nested EvidenceInput pass MCP JSON Schema validation.
	addPropRes, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_reflect",
		Arguments: map[string]any{
			"mode": "propose",
			"proposal": map[string]any{
				"proposal_id": "P-mcp-schema",
				"kind":        "custom",
				"scope":       "project:sidera",
				"target_ref":  "doc:1",
				"summary":     "initial proposal",
			},
		},
	})
	if err != nil || addPropRes.IsError {
		t.Fatalf("sidera_reflect ADD failed: err=%v res=%+v", err, addPropRes)
	}
	supRes, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_reflect",
		Arguments: map[string]any{
			"mode": "propose",
			"proposal": map[string]any{
				"decision":           "REINFORCE",
				"target_proposal_id": "P-mcp-schema",
				"evidence": map[string]any{
					"root_conv_id": "conv-mcp",
					"task_id":      "task-mcp",
				},
			},
		},
	})
	if err != nil || supRes.IsError {
		t.Fatalf("sidera_reflect REINFORCE with partial ProposalDraft/EvidenceInput failed MCP schema: err=%v res=%+v", err, supRes)
	}

	// Verify DisableResolve hides sidera_resolve.
	restrictedSrv := mcpadapter.NewServer(eng, mcpadapter.Options{DisableResolve: true})
	rSrvT, rCliT := mcp.NewInMemoryTransports()
	rs, err := restrictedSrv.Connect(ctx, rSrvT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	rc, err := client.Connect(ctx, rCliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	rListed, err := rc.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rListed.Tools) != 5 {
		t.Fatalf("expected 5 MCP tools when DisableResolve=true, got %d", len(rListed.Tools))
	}

	// Opus B1: DisableResolve=true MUST block privileged curation field writes on sidera_discover.
	curateAttempt, err := rc.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_discover",
		Arguments: map[string]any{
			"mode":             "upsert_target",
			"root_id":          "docs",
			"rel_path":         "foo.md",
			"canonical_status": "canonical",
			"authority_weight": 2.0,
		},
	})
	if err == nil && (curateAttempt == nil || !curateAttempt.IsError) {
		t.Fatalf("expected DisableResolve MCP to reject curation metadata writes on sidera_discover, got %+v", curateAttempt)
	}
}
