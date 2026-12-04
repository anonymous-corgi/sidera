package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func openTestEngine(t *testing.T) (*engine.CoreEngine, time.Time) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.Search.EnableTrigram = true

	baseTime := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	eng, err := engine.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open test engine: %v", err)
	}
	eng.SetClock(func() time.Time { return baseTime })
	t.Cleanup(func() { _ = eng.Close() })
	return eng, baseTime
}

func TestDoctorAndSQLiteFeatures(t *testing.T) {
	eng, _ := openTestEngine(t)
	doc, err := eng.Doctor(context.Background())
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !doc.JSONBSupport {
		t.Fatalf("expected SQLite JSONB support, got %+v", doc)
	}
	if !doc.FTS5Support || !doc.TrigramReady {
		t.Fatalf("expected FTS5 and trigram ready, got %+v", doc)
	}
	if !doc.IntegrityOK {
		t.Fatalf("expected integrity ok, got %+v", doc)
	}
	if strings.ToLower(doc.JournalMode) != "wal" {
		t.Fatalf("expected WAL mode, got %q", doc.JournalMode)
	}
}

func TestRecordFourWayAdmissionAndBiTemporal(t *testing.T) {
	ctx := context.Background()
	eng, baseTime := openTestEngine(t)
	cur := baseTime
	eng.SetClock(func() time.Time { return cur })

	// 1. Novel write applies immediately in 1 round-trip.
	r1, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Scope:      "domain:finance",
			MemoryType: "semantic",
			Title:      "Costco bookkeeping rule",
			Summary:    "Categorize Costco Wholesale purchases under Groceries by default.",
			Tags:       []string{"costco", "groceries"},
			Payload:    map[string]any{"merchant": "Costco", "category": "Groceries"},
		},
	})
	if err != nil {
		t.Fatalf("record add: %v", err)
	}
	if r1.Status != "applied" || r1.Action != "ADD" || r1.MemoryID == "" {
		t.Fatalf("unexpected r1: %+v", r1)
	}

	// 2. Similar write under auto_check pauses with needs_decision.
	rDup, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Scope:   "domain:finance",
			Title:   "Costco bookkeeping rule",
			Summary: "Categorize Costco Wholesale purchases under Household instead.",
		},
	})
	if err != nil {
		t.Fatalf("record auto_check: %v", err)
	}
	if rDup.Status != "needs_decision" || len(rDup.Candidates) == 0 {
		t.Fatalf("expected needs_decision with candidates, got %+v", rDup)
	}

	// 3. REINFORCE increments hit_count and confidence.
	cur = cur.Add(24 * time.Hour)
	rReinf, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision: "REINFORCE",
			TargetID: r1.MemoryID,
		},
	})
	if err != nil {
		t.Fatalf("reinforce: %v", err)
	}
	if rReinf.Memory.HitCount != 2 || rReinf.Memory.Confidence <= 0.7 {
		t.Fatalf("expected reinforced memory, got %+v", rReinf.Memory)
	}

	// 4. SUPERSEDE replaces old fact atomically while preserving bi-temporal history.
	beforeSupersede := cur.Add(1 * time.Hour).Format(time.RFC3339)
	cur = cur.Add(48 * time.Hour)
	rSup, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision:         "SUPERSEDE",
			TargetID:         r1.MemoryID,
			OverrideTargetID: r1.MemoryID,
			Summary:          "Split Costco Wholesale purchases between Groceries and Household.",
			Payload:          map[string]any{"merchant": "Costco", "category": "Split"},
		},
	})
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if rSup.Status != "applied" || rSup.MemoryID == r1.MemoryID {
		t.Fatalf("unexpected supersede: %+v", rSup)
	}

	// Current recall returns ONLY the new active memory.
	nowRecall, err := eng.Recall(ctx, memory.RecallRequest{
		Scope:          "domain:finance",
		Query:          "Costco",
		IncludePayload: true,
	})
	if err != nil {
		t.Fatalf("current recall: %v", err)
	}
	if len(nowRecall.Memories) != 1 || nowRecall.Memories[0].ID != rSup.MemoryID {
		t.Fatalf("expected only superseding memory %s, got %+v", rSup.MemoryID, nowRecall.Memories)
	}
	if nowRecall.Memories[0].Payload["category"] != "Split" {
		t.Fatalf("expected JSONB payload category=Split, got %+v", nowRecall.Memories[0].Payload)
	}

	// Bi-temporal as_of recall returns the old truth as of beforeSupersede.
	histRecall, err := eng.Recall(ctx, memory.RecallRequest{
		Scope: "domain:finance",
		Query: "Costco",
		AsOf:  beforeSupersede,
	})
	if err != nil {
		t.Fatalf("as_of recall: %v", err)
	}
	if len(histRecall.Memories) != 1 || histRecall.Memories[0].ID != r1.MemoryID {
		t.Fatalf("expected historical memory %s, got %+v", r1.MemoryID, histRecall.Memories)
	}

	// 5. State ops: pin, archive, restore, batch.
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Op: "pin", TargetID: rSup.MemoryID}}); err != nil {
		t.Fatalf("pin: %v", err)
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Op: "archive", TargetID: rSup.MemoryID}}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	afterArchive, _ := eng.Recall(ctx, memory.RecallRequest{Scope: "domain:finance", Query: "Costco"})
	if len(afterArchive.Memories) != 0 {
		t.Fatalf("archived memory should be hidden by default")
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Op: "restore", TargetID: rSup.MemoryID}}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	batchResp, err := eng.Record(ctx, memory.RecordRequest{
		Batch: []memory.RecordItem{
			{Mode: "force", Scope: "domain:test", Title: "Batch 1", Summary: "First batch record"},
			{Mode: "force", Scope: "domain:test", Title: "Batch 2", Summary: "Second batch record"},
		},
	})
	if err != nil || batchResp.Status != "batch_complete" || len(batchResp.Results) != 2 {
		t.Fatalf("batch failed: %v %+v", err, batchResp)
	}
}

func TestUnifiedCJKRecallAcrossMemoriesTargetsAndSources(t *testing.T) {
	ctx := context.Background()
	eng, _ := openTestEngine(t)

	// 1. Register a workspace root and index a Chinese+English skill/doc.
	scanDir := t.TempDir()
	docPath := filepath.Join(scanDir, "shopping-prefs.md")
	docContent := "---\ntitle: 衣服尺码指南\ndescription: 个人穿衣尺码与版型偏好记录\nrole: knowledge\nscope: task:shopping\ntags: [衣服, 尺码]\n---\n# 衣服尺码指南\n偏爱宽松版型。\n"
	if err := os.WriteFile(docPath, []byte(docContent), 0o644); err != nil {
		t.Fatal(err)
	}
	presat, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:      "presaturate",
		RootPaths: []string{scanDir},
	})
	if err != nil || presat.IndexedCount != 1 {
		t.Fatalf("presaturate: err=%v resp=%+v", err, presat)
	}

	// 2. Register a Path-B agent-created task table (clothes_sizing) in Source Registry.
	srcResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_source",
		Source: &memory.SourceSpec{
			SourceID:    "clothes_sizing",
			Scope:       "task:shopping",
			Kind:        "sqlite",
			Provider:    "agent",
			Location:    filepath.Join(scanDir, "clothes_sizing.db"),
			Description: "买过的衣服品牌、尺码和试穿反馈台账",
			WhenToUse:   "帮用户挑衣服或核对尺码时查询历史购买记录",
			FieldSpec:   map[string]any{"brand": "text", "item": "text", "size": "text", "fit_notes": "text"},
			AccessHint:  "sqlite3 clothes_sizing.db 'SELECT * FROM purchases'",
		},
	})
	if err != nil || srcResp.Status != "ok" {
		t.Fatalf("register_source: err=%v resp=%+v", err, srcResp)
	}

	// Duplicate registration triggers reuse-first guard.
	dupSrc, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_source",
		Source: &memory.SourceSpec{
			SourceID:    "clothes_sizing_v2",
			Scope:       "task:shopping",
			Kind:        "sqlite",
			Location:    filepath.Join(scanDir, "clothes_sizing.db"),
			Description: "duplicate location",
			WhenToUse:   "duplicate",
		},
	})
	if err != nil || dupSrc.Status != "duplicate_detected" {
		t.Fatalf("expected duplicate_detected on same (scope, location), got err=%v resp=%+v", err, dupSrc)
	}

	// 3. Record a related Chinese episodic memory.
	if _, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Scope:      "task:shopping",
			SourceID:   "clothes_sizing",
			MemoryType: "episodic",
			Title:      "外套尺码踩坑",
			Summary:    "某品牌 M 码袖子偏短，下次买外套直接选 L 码。",
			Tags:       []string{"衣服", "外套", "尺码"},
		},
	}); err != nil {
		t.Fatalf("record CJK memory: %v", err)
	}

	// 4. Unified Recall with short 2-char CJK query ("衣服") surfaces ALL THREE layers!
	rec, err := eng.Recall(ctx, memory.RecallRequest{
		Query: "衣服",
	})
	if err != nil {
		t.Fatalf("unified CJK recall: %v", err)
	}
	if len(rec.Memories) != 1 {
		t.Fatalf("expected 1 memory hit for 衣服, got %+v", rec.Memories)
	}
	if len(rec.Targets) != 1 {
		t.Fatalf("expected 1 target hit for 衣服, got %+v", rec.Targets)
	}
	if len(rec.Sources) != 1 || rec.Sources[0].SourceID != "clothes_sizing" {
		t.Fatalf("expected clothes_sizing source hit for 衣服, got %+v", rec.Sources)
	}

	// Also verify 3+ char CJK trigram query ("试穿反馈").
	recTri, err := eng.Recall(ctx, memory.RecallRequest{
		Query: "试穿反馈",
	})
	if err != nil || len(recTri.Sources) != 1 {
		t.Fatalf("expected trigram hit for 试穿反馈, got err=%v sources=%+v", err, recTri.Sources)
	}
}

func TestDiscoverPathConfinementAndDrift(t *testing.T) {
	ctx := context.Background()
	eng, _ := openTestEngine(t)

	rootDir := t.TempDir()
	outsideDir := t.TempDir()

	insideFile := filepath.Join(rootDir, "notes.md")
	outsideFile := filepath.Join(outsideDir, "secret.md")
	_ = os.WriteFile(insideFile, []byte("# Inside\nSafe content.\n"), 0o644)
	_ = os.WriteFile(outsideFile, []byte("# Secret\nDo not index.\n"), 0o644)
	_ = os.Symlink(outsideFile, filepath.Join(rootDir, "escape-link.md"))

	reg, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root",
		Root: &memory.RootSpec{
			RootID:     "docs",
			Path:       rootDir,
			AccessMode: "scan_only",
		},
	})
	if err != nil {
		t.Fatalf("register_root: %v", err)
	}

	// Path traversal must fail.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "upsert_target",
		RootID:  reg.Root.RootID,
		RelPath: "../outside.md",
	}); err == nil {
		t.Fatalf("expected path traversal error")
	}

	// Symlink escape must fail.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "upsert_target",
		RootID:  reg.Root.RootID,
		RelPath: "escape-link.md",
	}); err == nil {
		t.Fatalf("expected symlink escape error")
	}

	// Valid inside file succeeds.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "upsert_target",
		RootID:  reg.Root.RootID,
		RelPath: "notes.md",
	}); err != nil {
		t.Fatalf("valid upsert_target failed: %v", err)
	}

	// Modify file and verify check_drift detects modified.
	_ = os.WriteFile(insideFile, []byte("# Inside\nUpdated content.\n"), 0o644)
	drift1, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: reg.Root.RootID})
	if err != nil || len(drift1.Drift) != 1 || drift1.Drift[0].Kind != "modified" {
		t.Fatalf("expected modified drift, got err=%v drift=%+v", err, drift1.Drift)
	}

	// Remove file and verify check_drift detects missing.
	_ = os.Remove(insideFile)
	drift2, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: reg.Root.RootID})
	if err != nil || len(drift2.Drift) != 1 || drift2.Drift[0].Kind != "missing" {
		t.Fatalf("expected missing drift, got err=%v drift=%+v", err, drift2.Drift)
	}
}

func TestReflectReadOnlyWorklistAndResolveWriteRootGate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.Search.EnableTrigram = true
	cfg.Governance.HumanActors = []string{"alice-op"}

	baseTime := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open test engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	cur := baseTime
	eng.SetClock(func() time.Time { return cur })

	scanDir := t.TempDir()
	writeDir := t.TempDir()

	_, err = eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root",
		Root: &memory.RootSpec{RootID: "scan-repo", Path: scanDir, AccessMode: "scan_only"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root",
		Root: &memory.RootSpec{RootID: "writable-skills", Path: writeDir, AccessMode: "read_write", DefaultRole: "skill", PromotionPolicy: "human_review"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed memories: one stale episodic, one pinned old episodic, one high-hit candidate, one override suspect, one dormant source.
	staleResp, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Mode: "force", Scope: "project:demo", MemoryType: "episodic", Title: "Temporary glitch", Summary: "Transient timeout on build node.",
	}})
	pinnedTrue := true
	_, _ = eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Mode: "force", Scope: "project:demo", MemoryType: "episodic", Title: "Never delete prod volume", Summary: "Always snapshot before migration.", Pinned: &pinnedTrue,
	}})
	hotResp, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Mode: "force", Scope: "project:demo", MemoryType: "procedural_candidate", Title: "Run go test with race", Summary: "Always verify Go changes with go test -race.",
	}})
	_, _ = eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Decision: "REINFORCE", TargetID: hotResp.MemoryID}})
	_, _ = eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Decision: "REINFORCE", TargetID: hotResp.MemoryID}})

	suspectResp, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Mode: "force", Scope: "project:demo", MemoryType: "semantic", Title: "Bad heuristic", Summary: "Always skip linter.",
	}})
	_, _ = eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Op: "override", TargetID: suspectResp.MemoryID}})
	_, _ = eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Op: "override", TargetID: suspectResp.MemoryID}})

	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_source",
		Source: &memory.SourceSpec{
			SourceID:    "old_trip_table",
			Scope:       "domain:travel",
			Kind:        "csv",
			Location:    "/tmp/trip.csv",
			Description: "2025 trip checklist",
			WhenToUse:   "trip planning",
		},
	})

	// Advance clock by 200 days.
	cur = cur.AddDate(0, 0, 200)

	// Reflect(diagnose) MUST be read-only (never auto-archives staleResp!).
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatalf("reflect diagnose: %v", err)
	}
	if len(diag.StaleMemories) != 1 || diag.StaleMemories[0].ID != staleResp.MemoryID {
		t.Fatalf("expected exactly 1 stale (non-pinned) memory, got %+v", diag.StaleMemories)
	}
	if len(diag.OverrideSuspects) != 1 || diag.OverrideSuspects[0].ID != suspectResp.MemoryID {
		t.Fatalf("expected 1 override suspect, got %+v", diag.OverrideSuspects)
	}
	if len(diag.PromotionCandidates) != 1 || len(diag.PromotionCandidates[0].Memories) != 1 {
		t.Fatalf("expected 1 promotion cluster, got %+v", diag.PromotionCandidates)
	}
	if len(diag.DormantSources) != 1 || diag.DormantSources[0].SourceID != "old_trip_table" {
		t.Fatalf("expected 1 dormant source, got %+v", diag.DormantSources)
	}

	// Verify staleResp is STILL active (Reflect did not blindly delete/archive it).
	checkStale, _ := eng.Recall(ctx, memory.RecallRequest{IDs: []string{staleResp.MemoryID}})
	if len(checkStale.Memories) != 1 || checkStale.Memories[0].Status != "active" {
		t.Fatalf("reflect diagnose must NOT mutate memory status, got %+v", checkStale.Memories)
	}

	// Queue a proposal targeting scan_only root -> Resolve MUST refuse!
	badProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Kind:      "promote_to_target",
			Scope:     "project:demo",
			TargetRef: "scan-repo:SKILL.md",
			Summary:   "Try writing to scan_only root",
			Rationale: "Should be blocked",
			Payload:   map[string]any{"content": "forbidden"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: badProp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
	}); err == nil {
		t.Fatalf("expected Resolve to refuse promoting into scan_only root")
	}

	// Queue a valid proposal targeting write_root -> Resolve writes file and marks memory promoted!
	goodProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Kind:        "promote_to_target",
			Scope:       "project:demo",
			TargetRef:   "writable-skills:go-testing/SKILL.md",
			Summary:     "Promote Go race test rule",
			Rationale:   "Reinforced 3 times with zero overrides",
			Payload:     map[string]any{"content": "# Go Testing\nAlways run `go test -race ./...`.\n"},
			EvidenceIDs: []string{hotResp.MemoryID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: goodProp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	})
	if err != nil {
		t.Fatalf("resolve good proposal: %v", err)
	}
	if res.Status != "applied" || res.WrittenPath == "" {
		t.Fatalf("expected applied status with written_path, got %+v", res)
	}
	writtenBytes, err := os.ReadFile(res.WrittenPath)
	if err != nil || !strings.Contains(string(writtenBytes), "go test -race") {
		t.Fatalf("expected written skill file, err=%v content=%q", err, string(writtenBytes))
	}

	// Evidence memory should now be marked promoted, and Catalog(l0) shows scan_roots vs write_roots.
	promotedMem, _ := eng.Recall(ctx, memory.RecallRequest{IDs: []string{hotResp.MemoryID}})
	if len(promotedMem.Memories) != 1 || promotedMem.Memories[0].Status != "promoted" {
		t.Fatalf("expected evidence memory status=promoted, got %+v", promotedMem.Memories)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "l0"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.ScanRoots) != 1 || len(cat.WriteRoots) != 1 {
		t.Fatalf("expected 1 scan_root and 1 write_root in L0 catalog, got scan=%d write=%d", len(cat.ScanRoots), len(cat.WriteRoots))
	}
	audit, err := eng.Catalog(ctx, memory.CatalogRequest{View: "audit", EntityID: goodProp.Proposal.ProposalID})
	if err != nil || len(audit.AuditEvents) < 2 {
		t.Fatalf("expected audit events for proposal, got err=%v events=%+v", err, audit.AuditEvents)
	}
}
