package mcpadapter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

	// #97b + #210: Default MCP server (EnableResolve=false) exposes 6 worker tools
	// (including sidera_write, excluding sidera_resolve) and blocks target metadata mutations.
	defaultSrv := mcpadapter.NewServer(eng, mcpadapter.Options{Version: "0.3.0-test"})
	dSrvT, dCliT := mcp.NewInMemoryTransports()
	ds, err := defaultSrv.Connect(ctx, dSrvT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	dc, err := mcp.NewClient(&mcp.Implementation{Name: "default-client", Version: "0.3.0"}, nil).Connect(ctx, dCliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	dListed, err := dc.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(dListed.Tools) != 7 {
		t.Fatalf("expected 7 MCP tools by default (worker tools incl. sidera_revert; opt-in resolve/watch), got %d", len(dListed.Tools))
	}

	// Opt-in EnableResolve=true exposes all 9 tools (7 worker + sidera_resolve + sidera_watch).
	srv := mcpadapter.NewServer(eng, mcpadapter.Options{Version: "0.3.0-test", EnableResolve: true})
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

	// Verify all 8 tools are registered.
	listed, err := cliSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(listed.Tools) != 9 {
		t.Fatalf("expected 9 MCP tools with EnableResolve=true, got %d", len(listed.Tools))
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
	// pass MCP JSON Schema validation.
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
				"rationale":          "confirmed across a second session",
			},
		},
	})
	if err != nil || supRes.IsError {
		t.Fatalf("sidera_reflect REINFORCE with partial ProposalDraft failed MCP schema: err=%v res=%+v", err, supRes)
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
	if len(rListed.Tools) != 7 {
		t.Fatalf("expected 7 MCP tools when DisableResolve=true, got %d", len(rListed.Tools))
	}

	// #186: Registering a real root in eng so we can test presaturate root_paths inside vs outside it.
	regRootDir := filepath.Join(t.TempDir(), "registered")
	regSubDir := filepath.Join(regRootDir, "sub")
	_ = os.MkdirAll(regSubDir, 0o755)
	_ = os.WriteFile(filepath.Join(regSubDir, "a.md"), []byte("# A\nhello\n"), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root", Actor: "guardian-agent",
		Root: &memory.RootSpec{RootID: "docs", Path: regRootDir, AccessMode: "scan_only"},
	}); err != nil {
		t.Fatal(err)
	}

	// Restricted MCP blocks maintenance-only discover mutations (promotion_policy,
	// mark_missing, retire_root, register_root, repair_store_marker, ad-hoc
	// presaturate outside active roots), while named workers can curate (#236)
	// and default actor "mcp" is still refused for curation.
	for _, args := range []map[string]any{
		{"mode": "upsert_target", "root_id": "docs", "rel_path": "foo.md", "canonical_status": "canonical", "authority_weight": 2.0},
		{"mode": "upsert_target", "root_id": "docs", "rel_path": "foo.md", "role": "rule"},
		{"mode": "upsert_target", "root_id": "docs", "rel_path": "foo.md", "promotion_policy": "auto"},
		{"mode": "mark_missing", "root_id": "docs", "rel_path": "foo.md"},
		{"mode": "retire_root", "root_id": "docs"},
		{"mode": "register_root", "root": map[string]any{"root_id": "rogue", "path": "/tmp"}},
		{"mode": "repair_store_marker"},
		{"mode": "presaturate", "root_paths": []string{"/tmp"}},
	} {
		curateAttempt, err := rc.CallTool(ctx, &mcp.CallToolParams{
			Name:      "sidera_discover",
			Arguments: args,
		})
		if err == nil && (curateAttempt == nil || !curateAttempt.IsError) {
			t.Fatalf("expected restricted MCP to reject %v on sidera_discover, got %+v", args, curateAttempt)
		}
		if args["mode"] == "presaturate" {
			cb, _ := json.Marshal(curateAttempt.Content)
			gotText := fmt.Sprintf("%v %s", err, string(cb))
			if !strings.Contains(gotText, "registering a new root") {
				t.Fatalf("#186: expected dedicated new-root message on unregistered presaturate path, got %s", gotText)
			}
		}
	}
	for _, args := range []map[string]any{
		{"mode": "check_drift", "scope": "root:docs"},
		{"mode": "presaturate", "role": "knowledge"},
		{"mode": "presaturate", "root_paths": []string{regRootDir}},
		{"mode": "presaturate", "root_paths": []string{regSubDir}},
	} {
		okAttempt, err := rc.CallTool(ctx, &mcp.CallToolParams{
			Name:      "sidera_discover",
			Arguments: args,
		})
		if err != nil || okAttempt == nil || okAttempt.IsError {
			t.Fatalf("#177/#186: expected restricted MCP to allow %v on sidera_discover, got err=%v res=%+v", args, err, okAttempt)
		}
	}

	// Restricted MCP MUST block maintenance-only reflect mutations (dismiss, compact_signals)
	// even if caller passes actor="guardian-agent", and default actor "mcp" is refused on
	// verified/clear_misleading, while read-only dismiss.list remains allowed (#237).
	for _, args := range []map[string]any{
		{"mode": "dismiss", "actor": "guardian-agent", "dismiss": map[string]any{"kind": "zero_hit_query", "key": "q"}},
		{"mode": "compact_signals", "actor": "guardian-agent"},
		{"mode": "feedback", "feedback": map[string]any{"target_key": "docs:foo.md", "signal": "verified"}},
		{"mode": "feedback", "feedback": map[string]any{"target_key": "docs:foo.md", "signal": "clear_misleading"}},
	} {
		reflectAttempt, err := rc.CallTool(ctx, &mcp.CallToolParams{
			Name:      "sidera_reflect",
			Arguments: args,
		})
		if err == nil && (reflectAttempt == nil || !reflectAttempt.IsError) {
			t.Fatalf("expected restricted MCP to reject %v on sidera_reflect, got %+v", args, reflectAttempt)
		}
	}
	dismissList, err := rc.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sidera_reflect",
		Arguments: map[string]any{"mode": "dismiss", "dismiss": map[string]any{"list": true}},
	})
	if err != nil || dismissList == nil || dismissList.IsError {
		t.Fatalf("expected restricted MCP to allow read-only dismiss.list, got err=%v res=%+v", err, dismissList)
	}

	// #136: DefaultActor session identity applies to requests omitting actor.
	wsSrv := mcpadapter.NewServer(eng, mcpadapter.Options{DefaultActor: "worker-mcp-1"})
	wt1, wt2 := mcp.NewInMemoryTransports()
	if _, err := wsSrv.Connect(ctx, wt1, nil); err != nil {
		t.Fatal(err)
	}
	wc, err := client.Connect(ctx, wt2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wc.Close()
	propRes, err := wc.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_reflect",
		Arguments: map[string]any{
			"mode": "propose",
			"proposal": map[string]any{
				"kind":       "custom",
				"scope":      "docs",
				"target_ref": "docs:a.md",
				"summary":    "mcp session default actor test",
			},
		},
	})
	if err != nil || propRes == nil || propRes.IsError {
		t.Fatalf("#136: sidera_reflect propose with DefaultActor failed: err=%v res=%+v", err, propRes)
	}
	catProps, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	foundWorker := false
	for _, p := range catProps.Proposals {
		if p.Summary == "mcp session default actor test" && p.CreatedBy == "worker-mcp-1" {
			foundWorker = true
		}
	}
	if !foundWorker {
		t.Fatalf("#136: expected proposal created_by='worker-mcp-1', got %+v", catProps.Proposals)
	}
}

func TestRound5_155a_MCPRejectsPerCallHumanActors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "mcp.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "ws",
		Path:            wsDir,
		AccessMode:      "read_write",
		PromotionPolicy: "human_review",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Even with EnableResolve=true and without passing IsHumanActor explicitly in Options,
	// NewServer automatically enforces CoreEngine's human_actors check on every per-call actor.
	srv := mcpadapter.NewServer(eng, mcpadapter.Options{
		Version:       "0.3.0-test",
		EnableResolve: true,
		DefaultActor:  "guardian-agent",
	})
	srvT, cliT := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, srvT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cliSession, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil).Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cliSession.Close()

	for _, actor := range []string{"alice-op", "ALICE-OP", "human"} {
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"sidera_recall", map[string]any{"query": "test", "actor": actor}},
			{"sidera_record", map[string]any{"scope": "docs", "title": "t", "summary": "s", "actor": actor}},
			{"sidera_record", map[string]any{"batch": []map[string]any{{"scope": "docs", "title": "t", "summary": "s", "actor": actor}}}},
			{"sidera_discover", map[string]any{"mode": "presaturate", "actor": actor}},
			{"sidera_reflect", map[string]any{"mode": "diagnose", "actor": actor}},
			{"sidera_write", map[string]any{"target_path": "notes/a.md", "content": "hi\n", "summary": "x", "actor": actor}},
			{"sidera_resolve", map[string]any{"proposal_id": "P-1", "decision": "approve", "allow_protected": true, "actor": actor}},
		} {
			res, callErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
				Name:      tc.tool,
				Arguments: tc.args,
			})
			if callErr == nil && (res == nil || !res.IsError) {
				t.Fatalf("#155a: expected %s with actor=%q to be refused over MCP, got res=%+v", tc.tool, actor, res)
			}
		}
	}
}

func TestMCPServerWriteToolWorkerEnforcement(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "mcp-write.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Worker MCP session (EnableResolve=false) pinned to actor "worker-alpha".
	srv := mcpadapter.NewServer(eng, mcpadapter.Options{
		Version:       "0.3.0-test",
		EnableResolve: false,
		DefaultActor:  "worker-alpha",
	})
	srvT, cliT := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, srvT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cliSession, err := mcp.NewClient(&mcp.Implementation{Name: "worker-client", Version: "0.3.0"}, nil).Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cliSession.Close()

	// 1. Per-call actor differing from session actor MUST be refused (#210 pt 5).
	badRes, badErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_write",
		Arguments: map[string]any{
			"actor":       "worker-beta",
			"target_path": "notes/mcp-note.md",
			"content":     "# MCP Note\nhello\n",
			"summary":     "add via mcp",
		},
	})
	if badErr == nil && (badRes == nil || !badRes.IsError) {
		t.Fatalf("#210 MCP: expected mismatched per-call actor to be refused, got res=%+v", badRes)
	}

	// 2. Omitted actor (or matching session actor) applies directly in worker mode!
	okRes, okErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_write",
		Arguments: map[string]any{
			"target_path": "notes/mcp-note.md",
			"content":     "# MCP Note\nhello\n",
			"summary":     "add via mcp",
		},
	})
	if okErr != nil || okRes == nil || okRes.IsError {
		t.Fatalf("#210 MCP: expected worker sidera_write to succeed, err=%v res=%+v", okErr, okRes)
	}
	if got, err := os.ReadFile(filepath.Join(wsDir, "notes", "mcp-note.md")); err != nil || string(got) != "# MCP Note\nhello\n" {
		t.Fatalf("#210 MCP: expected written file on disk, err=%v got=%q", err, string(got))
	}

	// 3. Decision 9 (#235): Worker MCP exposes sidera_revert to roll back non-human applies!
	var writeResp memory.WriteResponse
	wb, _ := json.Marshal(okRes.StructuredContent)
	_ = json.Unmarshal(wb, &writeResp)
	revRes, revErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_revert",
		Arguments: map[string]any{
			"proposal_id": writeResp.ProposalID,
			"reason":      "undo via worker mcp",
		},
	})
	if revErr != nil || revRes == nil || revRes.IsError {
		t.Fatalf("#235 MCP: expected worker sidera_revert to succeed, err=%v res=%+v", revErr, revRes)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "notes", "mcp-note.md")); !os.IsNotExist(err) {
		t.Fatalf("#235 MCP: expected reverted added file to be removed, stat err=%v", err)
	}

	// 4. Decision 9 (#236, #237): Named worker MCP can curate with add_aliases & record verified/clear_misleading!
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "existing.md"), []byte("# Existing\nbody\n"), 0o644)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	curRes, curErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_discover",
		Arguments: map[string]any{
			"mode":        "upsert_target",
			"root_id":     "kb",
			"rel_path":    "notes/existing.md",
			"add_aliases": []string{"mcp-curated-alias"},
		},
	})
	if curErr != nil || curRes == nil || curRes.IsError {
		t.Fatalf("#236 MCP: expected named worker curation to succeed, err=%v res=%+v", curErr, curRes)
	}
	fbRes, fbErr := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_reflect",
		Arguments: map[string]any{
			"mode": "feedback",
			"feedback": map[string]any{
				"target_key": "kb:notes/existing.md",
				"signal":     "verified",
				"note":       "checked via mcp",
			},
		},
	})
	if fbErr != nil || fbRes == nil || fbRes.IsError {
		t.Fatalf("#237 MCP: expected named worker verified feedback to succeed, err=%v res=%+v", fbErr, fbRes)
	}

	// 5. #249 & #252: MCP server info includes version+commit, promotion_policy error does not mention curation.
	srvVer := mcpadapter.NewServer(eng, mcpadapter.Options{
		Version: "0.5.0", Commit: "deadbee", DefaultActor: "worker-1",
	})
	st2, ct2 := mcp.NewInMemoryTransports()
	ss2, err := srvVer.Connect(ctx, st2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss2.Close()
	cs2, err := mcp.NewClient(&mcp.Implementation{Name: "ver-client", Version: "0.5.0"}, nil).Connect(ctx, ct2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs2.Close()
	initRes := cs2.InitializeResult()
	if initRes == nil || initRes.ServerInfo == nil || !strings.Contains(initRes.ServerInfo.Version, "0.5.0") || !strings.Contains(initRes.ServerInfo.Version, "deadbee") {
		t.Fatalf("#249 MCP: expected server version+commit in InitializeResult, got %+v", initRes)
	}
	ppRes, ppErr := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: "sidera_discover",
		Arguments: map[string]any{
			"mode":             "upsert_target",
			"root_id":          "kb",
			"rel_path":         "notes/existing.md",
			"promotion_policy": "human_review",
		},
	})
	if ppErr == nil && (ppRes == nil || !ppRes.IsError) {
		t.Fatalf("#252 MCP: expected worker promotion_policy mutation refused")
	}
	errText := ""
	if ppErr != nil {
		errText = ppErr.Error()
	} else if ppRes != nil {
		b, _ := json.Marshal(ppRes.Content)
		errText = string(b)
	}
	if strings.Contains(strings.ToLower(errText), "curation") {
		t.Fatalf("#252 MCP: promotion_policy refusal should not mention curation, got %q", errText)
	}
}
