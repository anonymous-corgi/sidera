package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// TestRound17_253_MustNotChangeGuards directly guards the four core invariants
// listed first in #253 so removing any one of them fails this test immediately:
//  1. guardian_live_apply: false -> write MUST NOT apply at once.
//  2. Non-guardian root -> write MUST NOT apply at once.
//  3. write --delete with wrong base_sha -> MUST be refused.
//  4. Direct-apply snapshot row MUST store the exact non-empty original bytes.
func TestRound17_253_MustNotChangeGuards(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsGuardian := filepath.Join(tmp, "ws-g")
	wsHuman := filepath.Join(tmp, "ws-h")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsGuardian, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsHuman, "docs"), 0o755)

	origG := "# Guardian\noriginal-guardian-bytes\n"
	origH := "# Human\noriginal-human-bytes\n"
	_ = os.WriteFile(filepath.Join(wsGuardian, "docs", "g.md"), []byte(origG), 0o644)
	_ = os.WriteFile(filepath.Join(wsHuman, "docs", "h.md"), []byte(origH), 0o644)

	// 1. guardian_live_apply: false -> write MUST NOT apply at once.
	cfgOff := config.Default()
	cfgOff.Database.Path = filepath.Join(tmp, "off.db")
	cfgOff.ProposalStore.Dir = storeDir
	cfgOff.Governance.HumanActors = []string{"alice-op"}
	cfgOff.Lifecycle.GuardianLiveApply = false
	cfgOff.WriteRoots = []config.RootConfig{
		{ID: "kb", Path: wsGuardian, AccessMode: "read_write", PromotionPolicy: "guardian"},
		{ID: "hr", Path: wsHuman, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}
	engOff, err := Open(ctx, cfgOff)
	if err != nil {
		t.Fatal(err)
	}
	defer engOff.Close()

	wOff, err := engOff.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "kb", TargetPath: "docs/g.md",
		Content: "# Guardian\nchanged-while-off\n", BaseSHA: testSHA256(origG), Summary: "off test",
	})
	if err != nil {
		t.Fatalf("write with guardian_live_apply=false: %v", err)
	}
	if wOff.Outcome == "applied" {
		t.Fatalf("#253 guard 1: write MUST NOT apply when guardian_live_apply=false, got %+v", wOff)
	}
	if got, _ := os.ReadFile(filepath.Join(wsGuardian, "docs", "g.md")); string(got) != origG {
		t.Fatalf("#253 guard 1: disk file was mutated while guardian_live_apply=false: %q", string(got))
	}

	// 2. Non-guardian root (human_review) with guardian_live_apply: true -> write MUST NOT apply at once.
	cfgOn := config.Default()
	cfgOn.Database.Path = filepath.Join(tmp, "on.db")
	cfgOn.ProposalStore.Dir = storeDir
	cfgOn.Governance.HumanActors = []string{"alice-op"}
	cfgOn.Lifecycle.GuardianLiveApply = true
	cfgOn.WriteRoots = []config.RootConfig{
		{ID: "kb", Path: wsGuardian, AccessMode: "read_write", PromotionPolicy: "guardian"},
		{ID: "hr", Path: wsHuman, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}
	engOn, err := Open(ctx, cfgOn)
	if err != nil {
		t.Fatal(err)
	}
	defer engOn.Close()

	wHR, err := engOn.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "hr", TargetPath: "docs/h.md",
		Content: "# Human\nchanged-on-hr\n", BaseSHA: testSHA256(origH), Summary: "hr test",
	})
	if err != nil {
		t.Fatalf("write on human_review root: %v", err)
	}
	if wHR.Outcome != "waits_for_approval" {
		t.Fatalf("#253 guard 2: write on non-guardian root MUST NOT apply at once, got %+v", wHR)
	}
	if got, _ := os.ReadFile(filepath.Join(wsHuman, "docs", "h.md")); string(got) != origH {
		t.Fatalf("#253 guard 2: disk file on human_review root was mutated: %q", string(got))
	}

	// 3. write --delete with wrong base_sha MUST be refused!
	wrongSHA := testSHA256("completely-different-content")
	if _, err := engOn.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "kb", TargetPath: "docs/g.md",
		Delete: true, BaseSHA: wrongSHA, Summary: "delete with wrong sha",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#253 guard 3: write --delete with wrong base_sha MUST fail with ErrConflict, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(wsGuardian, "docs", "g.md")); string(got) != origG {
		t.Fatalf("#253 guard 3: file was deleted or modified despite wrong base_sha!")
	}

	// 4. Direct-apply snapshot row MUST store the exact non-empty original bytes!
	wOK, err := engOn.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "kb", TargetPath: "docs/g.md",
		Content: "# Guardian\nv2-bytes\n", BaseSHA: testSHA256(origG), Summary: "direct apply v2",
	})
	if err != nil || wOK.Outcome != "applied" || wOK.SnapshotID == "" {
		t.Fatalf("direct apply failed: err=%v resp=%+v", err, wOK)
	}
	var preContent []byte
	var preSHA string
	if err := engOn.handles.RO.QueryRowContext(ctx,
		`SELECT pre_content, pre_sha FROM file_snapshots WHERE snapshot_id = ?`, wOK.SnapshotID,
	).Scan(&preContent, &preSHA); err != nil {
		t.Fatalf("read file_snapshots row: %v", err)
	}
	if string(preContent) != origG || preSHA != testSHA256(origG) {
		t.Fatalf("#253 guard 4: snapshot row lost original bytes! got pre_content=%q pre_sha=%q", string(preContent), preSHA)
	}
}

// TestRound17_239_RevisedProposalDropsStaleFieldsAcrossThreeMachines verifies #239:
// When rev 1 has content_b64 or advisory_notes and rev 2 drops them, a machine
// that previously synced rev 1 converges to the exact same payload, patch_sha,
// and notes as the author and a fresh machine, and approves rev 2 cleanly.
func TestRound17_239_RevisedProposalDropsStaleFieldsAcrossThreeMachines(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	doc1 := filepath.Join(wsDir, "gated", "bin.md")
	doc2 := filepath.Join(wsDir, "gated", "sec.md")
	_ = os.WriteFile(doc1, []byte("# Bin\nv0\n"), 0o644)
	_ = os.WriteFile(doc2, []byte("# Sec\nv0\n"), 0o644)

	engA := makeEng("a.db")
	engB := makeEng("b.db")
	engC := makeEng("c.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// Case 1: rev 1 has non-UTF-8 content_b64; rev 2 is plain text.
	nonUTF8 := string([]byte{'#', ' ', 'B', 'i', 'n', '\n', 0xff, 0xfe, '\n'})
	w1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/bin.md", Content: nonUTF8,
		BaseSHA: testSHA256("# Bin\nv0\n"), Summary: "rev1 non-utf8",
	})
	if err != nil || w1.Outcome != "waits_for_approval" {
		t.Fatalf("rev1 write: err=%v resp=%+v", err, w1)
	}
	// Machine B syncs rev 1!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pB1, err := engB.getProposalByID(ctx, w1.ProposalID)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasB64 := stringField(pB1.Payload, "content_b64"); !hasB64 {
		t.Fatalf("expected rev 1 on B to have content_b64")
	}

	// Author revises to plain text (rev 2, no content_b64).
	plainV2 := "# Bin\nplain-utf8-v2\n"
	w2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/bin.md", Content: plainV2,
		BaseSHA: testSHA256("# Bin\nv0\n"), Summary: "rev2 plain",
	})
	if err != nil || w2.ProposalID != w1.ProposalID {
		t.Fatalf("rev2 write: err=%v resp=%+v", err, w2)
	}
	// Both B (previously synced rev 1) and C (fresh) sync rev 2.
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	_, _ = engC.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})

	pA2, _ := engA.getProposalByID(ctx, w1.ProposalID)
	pB2, _ := engB.getProposalByID(ctx, w1.ProposalID)
	pC2, _ := engC.getProposalByID(ctx, w1.ProposalID)
	if _, hasB64 := stringField(pB2.Payload, "content_b64"); hasB64 {
		t.Fatalf("#239 case 1: Machine B leaked stale content_b64 from rev 1 into rev 2! payload=%+v", pB2.Payload)
	}
	if pB2.PatchSHA != pA2.PatchSHA || pB2.PatchSHA != pC2.PatchSHA {
		t.Fatalf("#239 case 1: patch_sha diverged: A=%s B=%s C=%s", pA2.PatchSHA, pB2.PatchSHA, pC2.PatchSHA)
	}
	// Machine B approves rev 2 with the canonical patch_sha and writes plainV2!
	resB, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: w1.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pB2.PatchRev, ExpectedPatchSHA: pC2.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil || resB.Status != "applied" {
		t.Fatalf("#239 case 1: Machine B failed to approve rev 2: err=%v resp=%+v", err, resB)
	}
	if got, _ := os.ReadFile(doc1); string(got) != plainV2 {
		t.Fatalf("#239 case 1: Machine B wrote wrong bytes: %q != %q", string(got), plainV2)
	}

	// Case 2: rev 1 has advisory_notes (key-like string); rev 2 is clean.
	wSec1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/sec.md",
		Content: "# Sec\nAKIAIOSFODNN7EXAMPLE\n", BaseSHA: testSHA256("# Sec\nv0\n"), Summary: "rev1 with key",
	})
	if err != nil || len(wSec1.AdvisoryNotes) == 0 {
		t.Fatalf("rev1 sec write: err=%v resp=%+v", err, wSec1)
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})

	wSec2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/sec.md",
		Content: "# Sec\nclean text\n", BaseSHA: testSHA256("# Sec\nv0\n"), Summary: "rev2 clean",
	})
	if err != nil || len(wSec2.AdvisoryNotes) != 0 {
		t.Fatalf("rev2 sec write: err=%v resp=%+v", err, wSec2)
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pSecB, _ := engB.getProposalByID(ctx, wSec1.ProposalID)
	if notes := stringSliceFromAny(pSecB.Payload["advisory_notes"]); len(notes) != 0 {
		t.Fatalf("#239 case 2: Machine B leaked stale advisory_notes from rev 1: %+v", notes)
	}
}

// TestRound17_240_CurationCrossDBLockHistoryBufferVerifiedAndRenameRestore verifies all 4 code asks of #240.
func TestRound17_240_CurationCrossDBLockHistoryBufferVerifiedAndRenameRestore(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	curPath := filepath.Join(tmp, "shared-curation.yaml") // outside store so Fault C is testable!
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	for i := 0; i < 20; i++ {
		_ = os.WriteFile(filepath.Join(wsDir, "docs", fmt.Sprintf("d%02d.md", i)), []byte(fmt.Sprintf("# D%02d\nbody\n", i)), 0o644)
	}
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "shared.md"), []byte("# Shared\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "old.md"), []byte("# Old\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "new.md"), []byte("# New\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "ref.md"), []byte("# Ref\nbody\n"), 0o644)

	makeEng := func(name string) *CoreEngine {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, name)
		cfg.ProposalStore.Dir = storeDir
		cfg.Curation.File = curPath
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian",
		}}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng
	}
	engA := makeEng("a.db")
	engB := makeEng("b.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1a. 20 concurrent curations (10 from DB A, 10 from DB B) -> 20 of 20 in curation.yaml!
	var wg sync.WaitGroup
	var mu sync.Mutex
	var concErrs []error
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			eng := engA
			actor := "worker-a"
			if idx >= 10 {
				eng = engB
				actor = "worker-b"
			}
			_, err := eng.Discover(ctx, memory.DiscoverRequest{
				Mode: "upsert_target", Actor: actor, RootID: "kb",
				RelPath: fmt.Sprintf("docs/d%02d.md", idx), Title: fmt.Sprintf("Curated %02d", idx),
			})
			if err != nil {
				mu.Lock()
				concErrs = append(concErrs, err)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(concErrs) > 0 {
		t.Fatalf("#240 pt 1a: concurrent curations errored: %v", concErrs)
	}
	ov, err := engA.loadCurationOverlay()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		k := fmt.Sprintf("kb:docs/d%02d.md", i)
		if ov.Targets[k].Title != fmt.Sprintf("Curated %02d", i) {
			t.Fatalf("#240 pt 1a: lost curation entry %s (got %+v)", k, ov.Targets[k])
		}
	}

	// 1b. 10 concurrent --add-alias calls (5 from DB A, 5 from DB B) on ONE doc -> 10 of 10 aliases!
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			eng := engA
			actor := "worker-a"
			if idx >= 5 {
				eng = engB
				actor = "worker-b"
			}
			_, err := eng.Discover(ctx, memory.DiscoverRequest{
				Mode: "upsert_target", Actor: actor, RootID: "kb",
				RelPath: "docs/shared.md", AddAliases: []string{fmt.Sprintf("alias-%02d", idx)},
			})
			if err != nil {
				mu.Lock()
				concErrs = append(concErrs, err)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(concErrs) > 0 {
		t.Fatalf("#240 pt 1b: concurrent add-alias errored: %v", concErrs)
	}
	ov, _ = engA.loadCurationOverlay()
	if len(ov.Targets["kb:docs/shared.md"].Aliases) != 10 {
		t.Fatalf("#240 pt 1b: expected 10 aliases, got %d: %v", len(ov.Targets["kb:docs/shared.md"].Aliases), ov.Targets["kb:docs/shared.md"].Aliases)
	}

	// 2. History durability under fault (dead history lock & store away while curation.yaml is elsewhere):
	//    returns ok + change_id + history_pending=true, local history lists it, local restore finds it,
	//    and sync_proposals flushes it to Machine B once store returns!
	savedStore := filepath.Join(tmp, "store-away")
	if err := os.Rename(storeDir, savedStore); err != nil {
		t.Fatal(err)
	}
	curOff, err := engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-a", RootID: "kb",
		RelPath: "docs/shared.md", Summary: "offline-curated-summary",
	})
	if err != nil {
		t.Fatalf("#240 pt 2: curation while store away failed: %v", err)
	}
	offCID, _ := curOff.Meta["change_id"].(string)
	if offCID == "" || curOff.Meta["history_pending"] != true {
		t.Fatalf("#240 pt 2: expected change_id and history_pending=true while store away, got %+v", curOff.Meta)
	}
	catOff, err := engA.Catalog(ctx, memory.CatalogRequest{View: "curation_history", Limit: 50})
	if err != nil {
		t.Fatalf("#240 pt 2: local curation_history while store away failed: %v", err)
	}
	foundPending := false
	for _, r := range catOff.CurationHistory {
		if r.ChangeID == offCID && r.Pending {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatalf("#240 pt 2: local curation_history did not list pending change %s", offCID)
	}
	// Restore locally while store is still away!
	restOff, err := engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "restore_curation", Actor: "worker-a", RestoreChangeID: offCID,
	})
	if err != nil || restOff.Meta["history_pending"] != true {
		t.Fatalf("#240 pt 2: local restore while store away failed: err=%v meta=%+v", err, restOff.Meta)
	}
	// Bring store back online -> sync_proposals flushes pending history -> Machine B sees it!
	if err := os.Rename(savedStore, storeDir); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	catB, err := engB.Catalog(ctx, memory.CatalogRequest{View: "curation_history", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	foundOnB := false
	for _, r := range catB.CurationHistory {
		if r.ChangeID == offCID {
			foundOnB = true
		}
	}
	if !foundOnB {
		t.Fatalf("#240 pt 2: Machine B did not see flushed curation change %s after sync", offCID)
	}

	// 3. reflect feedback --signal verified writes curation.yaml AND records curation history!
	fbVer, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-a",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/shared.md", Signal: "verified", Note: "checked"},
	})
	if err != nil {
		t.Fatal(err)
	}
	verCID, _ := fbVer.Meta["change_id"].(string)
	if verCID == "" {
		t.Fatalf("#240 pt 3: expected change_id in verified feedback meta, got %+v", fbVer.Meta)
	}
	catVer, _ := engB.Catalog(ctx, memory.CatalogRequest{View: "curation_history", EntityID: "kb:docs/shared.md", Limit: 50})
	sawVer := false
	for _, r := range catVer.CurationHistory {
		if r.ChangeID == verCID && r.Op == "verified" {
			sawVer = true
		}
	}
	if !sawVer {
		t.Fatalf("#240 pt 3: verified feedback change %s not found in shared curation_history", verCID)
	}

	// 4. Rename -> restore rename (undoes superseded_by too!) -> restore THAT restore!
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-a", RootID: "kb", RelPath: "docs/old.md", Title: "Old Title",
	})
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-a", RootID: "kb", RelPath: "docs/ref.md", SupersededBy: "kb:docs/old.md",
	})
	renResp, err := engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "rename_curation", Actor: "worker-a", RootID: "kb", RelPath: "docs/old.md", RenameTo: "docs/new.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	renCID, _ := renResp.Meta["change_id"].(string)
	ov, _ = engA.loadCurationOverlay()
	if ov.Targets["kb:docs/ref.md"].SupersededBy != "kb:docs/new.md" {
		t.Fatalf("expected rename to rewrite superseded_by to kb:docs/new.md, got %q", ov.Targets["kb:docs/ref.md"].SupersededBy)
	}

	// Restore the rename -> old.md returns, new.md gone, ref.md points back to old.md!
	rest1, err := engB.Discover(ctx, memory.DiscoverRequest{
		Mode: "restore_curation", Actor: "guardian-agent", RestoreChangeID: renCID,
	})
	if err != nil {
		t.Fatalf("#240 pt 4: restore rename failed: %v", err)
	}
	rest1CID, _ := rest1.Meta["new_change_id"].(string)
	ov, _ = engA.loadCurationOverlay()
	if ov.Targets["kb:docs/old.md"].Title != "Old Title" {
		t.Fatalf("#240 pt 4: expected old.md restored, got %+v", ov.Targets["kb:docs/old.md"])
	}
	if _, hasNew := ov.Targets["kb:docs/new.md"]; hasNew {
		t.Fatalf("#240 pt 4: expected new.md removed after restoring rename")
	}
	if ov.Targets["kb:docs/ref.md"].SupersededBy != "kb:docs/old.md" {
		t.Fatalf("#240 pt 4: expected ref.md superseded_by restored to kb:docs/old.md, got %q", ov.Targets["kb:docs/ref.md"].SupersededBy)
	}

	// Restore THAT restore -> exact state right before rest1 (old.md gone, new.md present, ref.md -> new.md)!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{
		Mode: "restore_curation", Actor: "guardian-agent", RestoreChangeID: rest1CID,
	}); err != nil {
		t.Fatalf("#240 pt 4: restore of restore failed: %v", err)
	}
	ov, _ = engA.loadCurationOverlay()
	if _, hasOld := ov.Targets["kb:docs/old.md"]; hasOld {
		t.Fatalf("#240 pt 4: expected old.md absent after restoring the restore")
	}
	if ov.Targets["kb:docs/new.md"].Title != "Old Title" {
		t.Fatalf("#240 pt 4: expected new.md restored after restoring the restore, got %+v", ov.Targets["kb:docs/new.md"])
	}
	if ov.Targets["kb:docs/ref.md"].SupersededBy != "kb:docs/new.md" {
		t.Fatalf("#240 pt 4: expected ref.md superseded_by back at kb:docs/new.md, got %q", ov.Targets["kb:docs/ref.md"].SupersededBy)
	}
}

// TestRound17_241_RevertRejectNoteSyncAndCrashResumableRevert verifies #241 pts 1 & 2.
func TestRound17_241_RevertRejectNoteSyncAndCrashResumableRevert(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	docA := filepath.Join(wsDir, "docs", "a.md")
	docG := filepath.Join(wsDir, "gated", "g.md")
	_ = os.WriteFile(docA, []byte("# A\nv1\n"), 0o644)
	_ = os.WriteFile(docG, []byte("# G\nv1\n"), 0o644)

	engA := makeEng("a.db")
	engB := makeEng("b.db")
	engC := makeEng("c.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1a. Direct apply on A, reverted with reason on B -> A and fresh C BOTH show B's revert reason (not direct_apply:direct)!
	w1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "apply v2",
	})
	if err != nil || w1.Outcome != "applied" {
		t.Fatalf("write v2: err=%v resp=%+v", err, w1)
	}
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: w1.ProposalID, Decision: "revert", Actor: "worker-2", Reason: "broke staging config",
	}); err != nil {
		t.Fatalf("revert on B: %v", err)
	}
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	_, _ = engC.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pA, _ := engA.getProposalByID(ctx, w1.ProposalID)
	pC, _ := engC.getProposalByID(ctx, w1.ProposalID)
	if pA.ResolutionNote != "broke staging config" || pC.ResolutionNote != "broke staging config" {
		t.Fatalf("#241 pt 1: revert note did not sync! A=%q C=%q", pA.ResolutionNote, pC.ResolutionNote)
	}

	// 1b. Reject with reason on A -> synced to B and fresh C!
	wG, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/g.md", Content: "# G\nv2\n",
		BaseSHA: testSHA256("# G\nv1\n"), Summary: "gated change",
	})
	if err != nil || wG.Outcome != "waits_for_approval" {
		t.Fatalf("gated write: err=%v resp=%+v", err, wG)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wG.ProposalID, Decision: "reject", Actor: "guardian-agent", Reason: "duplicates existing doc",
	}); err != nil {
		t.Fatalf("reject on A: %v", err)
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	_, _ = engC.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pGB, _ := engB.getProposalByID(ctx, wG.ProposalID)
	pGC, _ := engC.getProposalByID(ctx, wG.ProposalID)
	if pGB.ResolutionNote != "duplicates existing doc" || pGC.ResolutionNote != "duplicates existing doc" {
		t.Fatalf("#241 pt 1: reject note did not sync! B=%q C=%q", pGB.ResolutionNote, pGC.ResolutionNote)
	}

	// 2. Killed revert (disk already restored to pre-state, proposal still status=applied):
	//    a worker completes the revert WITHOUT --force!
	w2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv3\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "apply v3",
	})
	if err != nil || w2.Outcome != "applied" {
		t.Fatalf("write v3: err=%v resp=%+v", err, w2)
	}
	// Simulate crash right after writing the pre-revert safety mirror & restoring
	// disk bytes to v1, and before SQLite commit (#241 pt 2, #254 pt 2).
	if _, err := engA.writePreRevertSnapshotMirror(fileSnapshotDisk{
		SnapshotID:    "snap_prerev_killed",
		ProposalID:    w2.ProposalID,
		RootID:        "kb",
		RelPath:       "docs/a.md",
		Existed:       true,
		PreSHA:        w2.PostSHA,
		PostSHA:       testSHA256("# A\nv1\n"),
		PreContentB64: base64.StdEncoding.EncodeToString([]byte("# A\nv3\n")),
		CreatedAt:     engA.nowRFC3339Nano(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(docA, []byte("# A\nv1\n"), 0o644)
	resResume, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: w2.ProposalID, Decision: "revert", Actor: "worker-2", Reason: "finish interrupted revert",
	})
	if err != nil || resResume.Status != "reverted" {
		t.Fatalf("#241 pt 2: worker could not complete half-finished revert without --force: err=%v resp=%+v", err, resResume)
	}
}

// TestRound17_242_SignalConcurrencyBoundAndCausalClear verifies #242 pts 1-5.
func TestRound17_242_SignalConcurrencyBoundAndCausalClear(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "sig.md"), []byte("# Sig\nhello\n"), 0o644)
	engW := makeEng("worker.db")
	engM := makeEng("maint.db")
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engM.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. 50 concurrent zero-hit recalls behind a stuck signal lock -> 50 of 50 buffered, fast!
	machID := engW.machineID(ctx)
	sigLockDir := filepath.Join(storeDir, ".locks", "sig-"+sanitizeFilePart(machID)+".lockdir")
	heldSig, err := fsutil.AcquireDirLockHandle(ctx, sigLockDir, "dead-holder", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	const nConc = 50
	var wg sync.WaitGroup
	start50 := time.Now()
	for i := 0; i < nConc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = engW.Recall(ctx, memory.RecallRequest{
				Query: fmt.Sprintf("missing_burst_query_%02d", idx), Actor: fmt.Sprintf("worker-%02d", idx),
			})
		}(i)
	}
	wg.Wait()
	elapsed50 := time.Since(start50)
	if elapsed50 > 5*time.Second {
		t.Fatalf("#242 pt 1: 50 concurrent zero-hit recalls took too long: %v", elapsed50)
	}
	buffered := engW.listPendingUsageSignals(ctx)
	if len(buffered) != nConc {
		t.Fatalf("#242 pt 1: expected %d buffered signals under stuck lock, got %d", nConc, len(buffered))
	}

	// 4. sync_proposals behind stuck signal lock is bounded (does not block for 20s lease) and keeps buffer!
	tSync := time.Now()
	if _, err := engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(tSync); d > 5*time.Second {
		t.Fatalf("#242 pt 4: sync_proposals blocked behind stuck signal lock for %v", d)
	}
	if len(engW.listPendingUsageSignals(ctx)) != nConc {
		t.Fatalf("#242 pt 4: signals lost during timed-out sync flush")
	}

	// 3. Release signal lock while HOLDING event lock -> signals flush to store AND watch events stay durably buffered!
	evLockDir := filepath.Join(storeDir, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir")
	heldEv, err := fsutil.AcquireDirLockHandle(ctx, evLockDir, "dead-ev", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = heldSig.Unlock()

	w0, err := engM.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil {
		t.Fatal(err)
	}
	// Flush signals while event lock is held!
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if len(engW.listPendingUsageSignals(ctx)) != 0 {
		t.Fatalf("#242 pt 3: expected signals flushed to store")
	}
	if len(engW.listPendingWatchEvents(ctx)) < nConc {
		t.Fatalf("#242 pt 3: expected %d watch events durably buffered while event lock held, got %d", nConc, len(engW.listPendingWatchEvents(ctx)))
	}
	// Release event lock -> next sync flushes watch events -> watcher receives them!
	_ = heldEv.Unlock()
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	w1, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50, Limit: 100})
	if err != nil || len(w1.Events) < nConc {
		t.Fatalf("#242 pt 3: expected %d watch events after event lock cleared, got err=%v count=%d", nConc, err, len(w1.Events))
	}

	// 5. Causal clear_misleading:
	//    (a) Same-second clear then misleading (20 trials) -> misleading ALWAYS listed.
	//    (b) Clear from a clock 5s ahead does NOT hide a misleading given 2s later!
	baseTime := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	engW.nowFn = func() time.Time { return baseTime }
	engM.nowFn = func() time.Time { return baseTime.Add(5 * time.Second) } // M is 5s ahead!

	// First misleading, then M (clock +5s) clears it.
	if _, err := engW.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-1",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/sig.md", Signal: "misleading", Note: "old issue"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engM.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/sig.md", Signal: "clear_misleading", Note: "fixed old"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engM.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	// Now W (clock at baseTime + 2s, STILL 3s behind M's clear timestamp!) reports a new misleading!
	engW.nowFn = func() time.Time { return baseTime.Add(2 * time.Second) }
	if _, err := engW.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-2",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/sig.md", Signal: "misleading", Note: "new issue after skewed clear"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	diag, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	if err != nil || diag.SharedSignals == nil {
		t.Fatal(err)
	}
	foundNew := false
	for _, ms := range diag.SharedSignals.MisleadingFeedback {
		if ms.Note == "new issue after skewed clear" {
			foundNew = true
		}
		if ms.Note == "old issue" {
			t.Fatalf("#242 pt 5: cleared old misleading still listed!")
		}
	}
	if !foundNew {
		t.Fatalf("#242 pt 5: misleading emitted after +5s clock-skewed clear was hidden! got=%+v", diag.SharedSignals.MisleadingFeedback)
	}
	// Same-second clear then misleading (20 trials) -> misleading ALWAYS listed!
	engM.nowFn = func() time.Time { return baseTime.Add(10 * time.Second) }
	engW.nowFn = func() time.Time { return baseTime.Add(10 * time.Second) }
	for trial := 0; trial < 20; trial++ {
		if _, err := engM.Reflect(ctx, memory.ReflectRequest{
			Mode: "feedback", Actor: "guardian-agent",
			Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/sig.md", Signal: "clear_misleading", Note: fmt.Sprintf("clear-%d", trial)},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := engM.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
			t.Fatal(err)
		}
		note := fmt.Sprintf("same-sec-misleading-%d", trial)
		if _, err := engW.Reflect(ctx, memory.ReflectRequest{
			Mode: "feedback", Actor: "worker-same-sec",
			Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/sig.md", Signal: "misleading", Note: note},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
			t.Fatal(err)
		}
		d, derr := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
		if derr != nil || d.SharedSignals == nil {
			t.Fatal(derr)
		}
		found := false
		for _, ms := range d.SharedSignals.MisleadingFeedback {
			if ms.Note == note {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("#242 pt 5: same-second misleading trial %d was hidden!", trial)
		}
	}
}

// TestRound17_243_WatchRetentionGapPruneAndDurableEvents verifies #243 pts 1-4.
func TestRound17_243_WatchRetentionGapPruneAndDurableEvents(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "w.md"), []byte("# W\nv1\n"), 0o644)
	engW := makeEng("w.db")
	engM := makeEng("m.db")
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	w0, _ := engM.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 50})
	if _, err := engW.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/w.md", Content: "# W\nv2\n", BaseSHA: testSHA256("# W\nv1\n"), Summary: "v2",
	}); err != nil {
		t.Fatal(err)
	}
	w1, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50})
	if err != nil || len(w1.Events) != 1 {
		t.Fatalf("expected 1 event, got err=%v resp=%+v", err, w1)
	}

	// 1 & 2. Age event files past 7 days (with NO signals/ dir!), run compact_signals -> prunes event files!
	//        Then Watch with w1.NextCursor -> reports retention_gap ONCE (and NOT on the next call)!
	evDir := filepath.Join(storeDir, "events")
	_ = os.RemoveAll(filepath.Join(storeDir, "signals"))
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	entries, _ := os.ReadDir(evDir)
	for _, ent := range entries {
		_ = os.Chtimes(filepath.Join(evDir, ent.Name()), oldTime, oldTime)
	}
	compRes, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"})
	if err != nil || compRes.Meta["pruned_event_files"].(int) == 0 {
		t.Fatalf("#243 pt 2: expected compact_signals without signals/ dir to prune expired event shards, got err=%v meta=%+v", err, compRes.Meta)
	}
	wGap, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w1.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil || !wGap.RetentionGap {
		t.Fatalf("#243 pt 1: expected retention_gap=true when tracked producer's files disappeared, got err=%v resp=%+v", err, wGap)
	}
	wAfterGap, err := engM.Watch(ctx, memory.WatchRequest{Cursor: wGap.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil || wAfterGap.RetentionGap || !wAfterGap.TimedOut {
		t.Fatalf("#243 pt 1: expected retention_gap reported ONCE (next poll clean timeout), got err=%v resp=%+v", err, wAfterGap)
	}

	// 3. Direct apply behind stuck event lock completes fast (<1s) and delivers event ONCE on next sync!
	machID := engW.machineID(ctx)
	evLockDir := filepath.Join(storeDir, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir")
	heldEv, err := fsutil.AcquireDirLockHandle(ctx, evLockDir, "dead-ev", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, err := engW.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/w.md", Content: "# W\nv3\n", BaseSHA: testSHA256("# W\nv2\n"), Summary: "v3 stuck ev",
	}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(t0); elapsed > 1500*time.Millisecond {
		t.Fatalf("#243 pt 3: direct apply stalled for %v behind stuck event lock", elapsed)
	}
	_ = heldEv.Unlock()
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	wEv, err := engM.Watch(ctx, memory.WatchRequest{Cursor: wAfterGap.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50})
	if err != nil || len(wEv.Events) != 1 || wEv.Events[0].Summary != "v3 stuck ev" {
		t.Fatalf("#243 pt 3: expected deferred direct_apply event delivered once, got err=%v resp=%+v", err, wEv)
	}
}

// TestRound17_244_RevisedOpenDirectApplyMirrorsAndSyncGuards verifies #244 pts 1-6.
func TestRound17_244_RevisedOpenDirectApplyMirrorsAndSyncGuards(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	docPath := filepath.Join(wsDir, "docs", "m.md")
	v1 := "# M\nv1\n"
	v2 := "# M\nv2\n"
	v3 := "# M\nv3\n"
	_ = os.WriteFile(docPath, []byte(v1), 0o644)
	engA := makeEng("a.db")
	engB := makeEng("b.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. Open proposal rev 1 on v1; killed direct apply wrote v2 and left P--rev2.json with v1.
	//    Next write (v2 -> v3) MUST NOT delete P--rev2.json (preserving v1!).
	pOpen, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "docs", TargetRef: "kb:docs/m.md",
			BaseSHA: testSHA256(v1), Summary: "open rev1",
			Patch: "--- a/docs/m.md\n+++ b/docs/m.md\n@@ -1,2 +1,2 @@\n # M\n-v1\n+v1b\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	killedMirror := fileSnapshotDisk{
		SnapshotID: "snap_killed_v1", ProposalID: pOpen.Proposal.ProposalID, PatchRev: 2,
		RootID: "kb", RelPath: "docs/m.md", Existed: true, PreSHA: testSHA256(v1), PostSHA: testSHA256(v2),
		PreContentB64: "IyBNCnYxCg==", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	mPath, err := engA.writeSnapshotMirror(killedMirror)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(docPath, []byte(v2), 0o644)
	if _, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/m.md", Content: v3, BaseSHA: testSHA256(v2), Summary: "v2 to v3",
	}); err == nil {
		t.Fatalf("#244 pt 1: expected write to refuse overwriting mirror holding v1")
	}
	if _, statErr := os.Stat(mPath); statErr != nil {
		t.Fatalf("#244 pt 1: mirror holding v1 was deleted by later write! err=%v", statErr)
	}
	_ = os.Remove(mPath)
	_ = os.WriteFile(docPath, []byte(v1), 0o644)

	// 2. Interleaved reject between directApplyWrite's read of open proposal and its commit:
	//    direct apply MUST roll back disk and return ErrConflict without overwriting reject!
	//    (Simulate the DB-level race directly inside the hook since proposalLock now
	//    serializes live Resolve("reject") calls; cross-machine concurrent races are
	//    tested separately in TestRound18_258.)
	engA.testHookBeforeDirectApplyWrite = func() {
		_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET status = 'rejected', resolved_by = 'guardian-agent', resolution_note = 'rejected in between' WHERE proposal_id = ?`, pOpen.Proposal.ProposalID)
	}
	_, err = engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/m.md", Content: v2, BaseSHA: testSHA256(v1), Summary: "raced apply",
	})
	engA.testHookBeforeDirectApplyWrite = nil
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#244 pt 2: expected ErrConflict when open proposal rejected concurrently, got %v", err)
	}
	if got, _ := os.ReadFile(docPath); string(got) != v1 {
		t.Fatalf("#244 pt 2: disk was not rolled back after concurrent reject conflict: %q", string(got))
	}
	pCheck, _ := engA.getProposalByID(ctx, pOpen.Proposal.ProposalID)
	if pCheck.Status != "rejected" || pCheck.ResolutionNote != "rejected in between" {
		t.Fatalf("#244 pt 2: concurrent reject was overwritten! got status=%q note=%q", pCheck.Status, pCheck.ResolutionNote)
	}

	// 3. Sync when local row is applied (_writeback_pending) and remote disk has pending at higher rev:
	//    sync MUST NOT downgrade applied to pending or replace its summary/diff!
	wApp, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/m.md", Content: v2, BaseSHA: testSHA256(v1), Summary: "real applied summary",
	})
	if err != nil || wApp.Outcome != "applied" {
		t.Fatal(err)
	}
	// Mark local row _writeback_pending and overwrite disk .md with pending rev 3 from another machine.
	pApp, _ := engA.getProposalByID(ctx, wApp.ProposalID)
	pApp.Payload["_writeback_pending"] = true
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pApp.Payload, "{}"), pApp.ProposalID)
	fakeHigher := pApp
	fakeHigher.Status = "pending"
	fakeHigher.PatchRev = pApp.PatchRev + 2
	fakeHigher.Summary = "unapplied remote rev"
	rawFake, _ := renderProposalMarkdown(fakeHigher)
	mdPath := filepath.Join(storeDir, "proposals", pApp.ProposalID+".md")
	_ = os.WriteFile(mdPath, rawFake, 0o644)

	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pAfterSync, _ := engA.getProposalByID(ctx, pApp.ProposalID)
	if pAfterSync.Status != "applied" || pAfterSync.Summary != "real applied summary" {
		t.Fatalf("#244 pt 3: sync downgraded applied row or replaced summary! got status=%q summary=%q", pAfterSync.Status, pAfterSync.Summary)
	}

	// 4 & 6. _writeback_pending when proposals/ does not exist yet (and dry-run loadProposalReadOnly):
	//    loadProposalReadOnly MUST keep the row, and sync_proposals MUST create proposals/<pid>.md!
	//    Remove proposals/ and clear source_file on all local rows so this accurately models
	//    a store where proposals/ has never been created yet (initial direct-apply writeback pending).
	_ = os.RemoveAll(filepath.Join(storeDir, "proposals"))
	pApp2, _ := engA.getProposalByID(ctx, wApp.ProposalID)
	pApp2.Payload["_writeback_pending"] = true
	delete(pApp2.Payload, "source_file")
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pApp2.Payload, "{}"), pApp2.ProposalID)
	_, _ = engA.handles.RW.ExecContext(ctx, `DELETE FROM proposals WHERE proposal_id != ?`, pApp2.ProposalID)
	if loaded, lerr := engA.loadProposalReadOnly(ctx, wApp.ProposalID, true); lerr != nil || loaded.Status != "applied" {
		t.Fatalf("#244 pt 6: loadProposalReadOnly must keep _writeback_pending row, got err=%v prop=%+v", lerr, loaded)
	}
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mdPath); err != nil {
		t.Fatalf("#244 pt 4: sync_proposals did not recreate missing proposals/<pid>.md on store without proposals/: %v", err)
	}
	_ = engB
}

// TestRound17_245_UpgradedExistingDBPreservesDriftAndReadOnlyRecall verifies #245.
func TestRound17_245_UpgradedExistingDBPreservesDriftAndReadOnlyRecall(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	docPath := filepath.Join(wsDir, "docs", "existing.md")
	_ = os.WriteFile(docPath, []byte("# Existing\noriginal-term\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "upgraded.db")
	cfg.ProposalStore.Dir = filepath.Join(tmp, "store")
	cfg.WriteRoots = []config.RootConfig{{
		ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian",
	}}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Simulate pre-c401a29 DB: delete root_full_scanned:* from sidera_meta!
	_, _ = eng.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key LIKE 'root_full_scanned:%'`)
	// Make an out-of-band edit on disk!
	_ = os.WriteFile(docPath, []byte("# Existing\nout-of-band-edit\n"), 0o644)

	drBefore, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if drBefore.DriftedCount != 1 {
		t.Fatalf("expected 1 drift before recall, got %d", drBefore.DriftedCount)
	}
	// First recall MUST NOT re-bootstrap or clear the drift!
	if _, err := eng.Recall(ctx, memory.RecallRequest{Query: "original-term", Actor: "worker-1"}); err != nil {
		t.Fatalf("#245: recall on upgraded DB failed: %v", err)
	}
	drAfterRecall, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if drAfterRecall.DriftedCount != 1 {
		t.Fatalf("#245: recall wiped out-of-band drift on upgraded DB! before=1 after=%d", drAfterRecall.DriftedCount)
	}
	// First sync_proposals MUST NOT wipe drift either!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	drAfterSync, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if drAfterSync.DriftedCount != 1 {
		t.Fatalf("#245: sync_proposals wiped drift on upgraded DB! got %d", drAfterSync.DriftedCount)
	}
	_ = eng.Close()

	// Read-only Recall on upgraded DB (without root_full_scanned key) MUST succeed!
	roEng, err := OpenReadOnly(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer roEng.Close()
	if _, err := roEng.Recall(ctx, memory.RecallRequest{Query: "original-term", Actor: "worker-1", SkipTelemetry: true}); err != nil {
		t.Fatalf("#245: read-only recall on upgraded DB failed: %v", err)
	}
}

// TestRound17_246_ClockSkewCausalOpOrderThreeCases verifies all 3 clock-skew cases of #246
// with Machine B's clock 5 seconds behind Machine A.
func TestRound17_246_ClockSkewCausalOpOrderThreeCases(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	engA := makeEng("a.db")
	engB := makeEng("b.db")
	engC := makeEng("c.db")

	baseT := time.Date(2026, 12, 11, 12, 0, 10, 0, time.UTC)
	engA.nowFn = func() time.Time { return baseT }
	engB.nowFn = func() time.Time { return baseT.Add(-5 * time.Second) } // 5s behind A!

	doc1 := filepath.Join(wsDir, "docs", "skew1.md")
	doc3 := filepath.Join(wsDir, "docs", "skew3.md")
	_ = os.WriteFile(doc1, []byte("# S1\nv0-token\n"), 0o644)
	_ = os.WriteFile(doc3, []byte("# S3\norig-s3-token\n"), 0o644)
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engC.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// Case 1: A applies v1, then B (5s behind) applies v2 -> all 3 recall v2, 0 drift, has_later_update right!
	w1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-a", TargetPath: "docs/skew1.md", Content: "# S1\nv1-token\n",
		BaseSHA: testSHA256("# S1\nv0-token\n"), Summary: "v1",
	})
	if err != nil || w1.Outcome != "applied" {
		t.Fatal(err)
	}
	w2, err := engB.Write(ctx, memory.WriteRequest{
		Actor: "worker-b", TargetPath: "docs/skew1.md", Content: "# S1\nv2-token\n",
		BaseSHA: testSHA256("# S1\nv1-token\n"), Summary: "v2",
	})
	if err != nil || w2.Outcome != "applied" {
		t.Fatal(err)
	}
	for name, eng := range map[string]*CoreEngine{"A": engA, "B": engB, "C": engC} {
		_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
		rec, _ := eng.Recall(ctx, memory.RecallRequest{Query: "v2-token", SkipTelemetry: true})
		if len(rec.Targets) == 0 {
			t.Fatalf("#246 case 1: machine %s did not find v2-token in recall", name)
		}
		dr, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
		if dr.DriftedCount != 0 {
			t.Fatalf("#246 case 1: machine %s reported drift=%d: %+v", name, dr.DriftedCount, dr.Drift)
		}
		diag, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"direct_applies"}})
		for _, da := range diag.DirectApplies {
			if da.ProposalID == w1.ProposalID && !da.HasLaterUpdate {
				t.Fatalf("#246 case 1: machine %s expected has_later_update=true on older w1", name)
			}
			if da.ProposalID == w2.ProposalID && da.HasLaterUpdate {
				t.Fatalf("#246 case 1: machine %s expected has_later_update=false on newer w2", name)
			}
		}
	}

	// Case 2: A adds skew2.md, then B (5s behind) deletes skew2.md -> all 3 drop it, 0 drift!
	wAdd, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-a", TargetPath: "docs/skew2.md", Content: "# S2\nskew2-added\n", Summary: "add skew2",
	})
	if err != nil || wAdd.Outcome != "applied" {
		t.Fatal(err)
	}
	if _, err := engB.Write(ctx, memory.WriteRequest{
		Actor: "worker-b", TargetPath: "docs/skew2.md", Delete: true,
		BaseSHA: testSHA256("# S2\nskew2-added\n"), Summary: "delete skew2",
	}); err != nil {
		t.Fatal(err)
	}
	for name, eng := range map[string]*CoreEngine{"A": engA, "B": engB, "C": engC} {
		_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
		rec, _ := eng.Recall(ctx, memory.RecallRequest{Query: "skew2-added", SkipTelemetry: true})
		if len(rec.Targets) != 0 {
			t.Fatalf("#246 case 2: machine %s still found deleted skew2-added in recall", name)
		}
		dr, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
		if dr.DriftedCount != 0 {
			t.Fatalf("#246 case 2: machine %s reported drift=%d: %+v", name, dr.DriftedCount, dr.Drift)
		}
	}

	// Case 3: A applies P1 & P2 and reverts P2, then B (5s behind) reverts P1 -> all 3 converge to orig-s3-token, 0 drift!
	p1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-a", TargetPath: "docs/skew3.md", Content: "# S3\np1-s3-token\n",
		BaseSHA: testSHA256("# S3\norig-s3-token\n"), Summary: "p1",
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-a", TargetPath: "docs/skew3.md", Content: "# S3\np2-s3-token\n",
		BaseSHA: testSHA256("# S3\np1-s3-token\n"), Summary: "p2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{ProposalID: p2.ProposalID, Decision: "revert", Actor: "worker-a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{ProposalID: p1.ProposalID, Decision: "revert", Actor: "worker-b"}); err != nil {
		t.Fatal(err)
	}
	for name, eng := range map[string]*CoreEngine{"A": engA, "B": engB, "C": engC} {
		_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
		rec, _ := eng.Recall(ctx, memory.RecallRequest{Query: "orig-s3-token", SkipTelemetry: true})
		if len(rec.Targets) == 0 {
			t.Fatalf("#246 case 3: machine %s did not converge to orig-s3-token", name)
		}
		dr, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
		if dr.DriftedCount != 0 {
			t.Fatalf("#246 case 3: machine %s reported drift=%d: %+v", name, dr.DriftedCount, dr.Drift)
		}
	}
}

// TestRound17_247_ResolveAndRevertDoNotHoldDBLock verifies #247 pt 2:
// While resolve/revert waits behind a held document lock on docA, queued write,
// resolve --reject on another proposal, and discover curate on docB complete immediately.
func TestRound17_247_ResolveAndRevertDoNotHoldDBLock(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "a.md"), []byte("# A\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "b.md"), []byte("# B\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "gated", "p1.md"), []byte("# P1\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "gated", "p2.md"), []byte("# P2\nv1\n"), 0o644)

	eng := makeEng("noblk.db")
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	wA, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "apply a",
	})
	if err != nil {
		t.Fatal(err)
	}
	wP1, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/p1.md", Content: "# P1\nv2\n",
		BaseSHA: testSHA256("# P1\nv1\n"), Summary: "queue p1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Hold targetLock on docs/a.md for 2s while revert waits on docs/a.md!
	held, err := eng.acquireCrossMachineTargetLockHandle(ctx, "kb", "docs/a.md", "other-holder")
	if err != nil {
		t.Fatal(err)
	}
	revDone := make(chan error, 1)
	go func() {
		_, rerr := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wA.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "waits on docA",
		})
		revDone <- rerr
	}()
	time.Sleep(150 * time.Millisecond) // let revert enter targetLock wait

	// Sibling operations on OTHER docs/proposals MUST complete quickly (<800ms), NOT wait 2s!
	t0 := time.Now()
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-2", TargetPath: "gated/p2.md", Content: "# P2\nv2\n",
		BaseSHA: testSHA256("# P2\nv1\n"), Summary: "queued p2",
	}); err != nil {
		t.Fatalf("#247 pt 2: queued write failed while revert waited: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wP1.ProposalID, Decision: "reject", Actor: "guardian-agent", Reason: "reject p1",
	}); err != nil {
		t.Fatalf("#247 pt 2: resolve --reject failed while revert waited: %v", err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-2", RootID: "kb", RelPath: "docs/b.md", Title: "B Curated",
	}); err != nil {
		t.Fatalf("#247 pt 2: discover curate failed while revert waited: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 1200*time.Millisecond {
		t.Fatalf("#247 pt 2: sibling ops were blocked behind revert's targetLock for %v!", elapsed)
	}

	_ = held.Unlock()
	if rerr := <-revDone; rerr != nil {
		t.Fatalf("revert after unlock failed: %v", rerr)
	}
}

// TestRound17_248_249_StoreMarkerDryRunLegacyInteropAndFallbackClasses verifies #248 & #249.
func TestRound17_248_249_StoreMarkerDryRunLegacyInteropAndFallbackClasses(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)

	// #249: Policy file omitting risk_classes still loads fact_fix/pitfall/skill (NOT delete!).
	polPath := filepath.Join(tmp, "legacy-pol.yaml")
	_ = os.WriteFile(polPath, []byte(`max_diff_lines_default: 200
path_rules:
  - glob: "docs/**"
    risk_class: fact_fix
  - glob: "gated/**"
    require_review: true
`), 0o644)
	if _, err := LoadPolicy(wsDir, polPath); err != nil {
		t.Fatalf("#249: policy without risk_classes referencing fact_fix must load: %v", err)
	}
	// #253: DefaultPolicy MUST NOT define a built-in "delete" class!
	if _, hasDel := DefaultPolicy().RiskClasses["delete"]; hasDel {
		t.Fatalf("#253/#238: DefaultPolicy must not contain built-in delete risk_class")
	}

	_ = os.WriteFile(filepath.Join(wsDir, "docs", "a.md"), []byte("# A\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "gated", "b.md"), []byte("# B\nv1\n"), 0o644)
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "m.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: polPath,
	}}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// #249 pt 1: Non-UTF-8 content_b64 proposal writes display_patch in ## Payload and NO diff block in ## Patch!
	rawNonUTF8 := []byte{'#', ' ', 'B', '\n', 0x80, 0xfe, '\n'}
	wBin, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/b.md", Content: string(rawNonUTF8),
		BaseSHA: testSHA256("# B\nv1\n"), Summary: "non-utf8 gated",
	})
	if err != nil || wBin.Outcome != "waits_for_approval" {
		t.Fatalf("write non-utf8: err=%v resp=%+v", err, wBin)
	}
	mdBytes, err := os.ReadFile(filepath.Join(storeDir, "proposals", wBin.ProposalID+".md"))
	if err != nil {
		t.Fatal(err)
	}
	_, patchSec, payloadSec, _ := parseProposalBodySections(string(mdBytes))
	if extractFirstFencedBlock(patchSec) != "" {
		t.Fatalf("#249 pt 1: content_b64 proposal must NOT emit a fenced diff in ## Patch (legacy ed84d58 would write lossy bytes): %s", patchSec)
	}
	if !strings.Contains(payloadSec, `"display_patch"`) || !strings.Contains(payloadSec, `"content_b64"`) {
		t.Fatalf("#249 pt 1: expected display_patch and content_b64 in ## Payload: %s", payloadSec)
	}
	// Re-parsing with 0.5.0 recovers patch & identical patch_sha and approves exact bytes!
	parsed, err := parseProposalMarkdownBytes("test.md", mdBytes, eng.nowRFC3339())
	if err != nil {
		t.Fatal(err)
	}
	pDB, _ := eng.getProposalByID(ctx, wBin.ProposalID)
	if parsed.PatchSHA != pDB.PatchSHA {
		t.Fatalf("#249 pt 1: reparsed patch_sha %s != DB %s", parsed.PatchSHA, pDB.PatchSHA)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wBin.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pDB.PatchRev, ExpectedPatchSHA: pDB.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#249 pt 1: 0.5.0 approve failed: err=%v resp=%+v", err, res)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "gated", "b.md")); !bytes.Equal(got, rawNonUTF8) {
		t.Fatalf("#249 pt 1: exact bytes mismatch after approve")
	}

	// #248 pt 1 & 2: resolve --dry-run checks store marker (and error hint includes --actor)!
	markerPath := filepath.Join(storeDir, proposalStoreMarkerFile)
	origMarker, _ := os.ReadFile(markerPath)
	_ = os.WriteFile(markerPath, []byte("{corrupt"), 0o644)
	for _, dec := range []string{"approve", "reject", "revert"} {
		_, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wBin.ProposalID, Decision: dec, DryRun: true, Actor: "guardian-agent",
		})
		if !errors.Is(err, memory.ErrConflict) || !strings.Contains(err.Error(), "--actor") {
			t.Fatalf("#248: dry-run %s must fail with ErrConflict naming --actor, got %v", dec, err)
		}
	}
	_ = os.WriteFile(markerPath, origMarker, 0o644)

	// #248 pt 3: repair-store-marker refuses empty mountpoint without --force, and clears proposal_sync_cache on new ID!
	emptyStore := filepath.Join(tmp, "empty-mount")
	_ = os.MkdirAll(emptyStore, 0o755)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "repair_store_marker", Actor: "guardian-agent", ProposalStoreDir: emptyStore,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#248 pt 3: expected empty mountpoint refused without --force, got %v", err)
	}
	// Populate sync cache, switch marker to a new store_id, repair -> cache must be cleared!
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	propDir := filepath.Join(storeDir, "proposals")
	if eng.loadProposalSyncCache(ctx, propDir) == nil {
		t.Fatalf("expected sync cache populated before store_id switch")
	}
	newM, _ := json.Marshal(proposalStoreMarker{Schema: 1, StoreID: "store_RESTORED_NEW", CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	_ = os.WriteFile(markerPath, newM, 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "repair_store_marker", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if eng.loadProposalSyncCache(ctx, propDir) != nil {
		t.Fatalf("#248 pt 3: expected proposal_sync_cache cleared after binding to new store_id")
	}
}

// TestRound17_251_252_PolicyWarningsAndSmallerItems verifies #251 and #252.
func TestRound17_251_252_PolicyWarningsAndSmallerItems(t *testing.T) {
	ctx := context.Background()

	// #251: PolicyWarnings & CancellationNotes for risk_class require_review, disjoint lists, and disjoint globs.
	pol := GovernancePolicy{
		RiskClasses: map[string]RiskRule{
			"gated_cls": {RequireReview: true},
		},
		PathRules: []PathRule{
			{Glob: "roles/**", RiskClass: "gated_cls"},
			{Glob: "roles/a/**", RequireReview: true, AllowActors: []string{"team-a-*"}, AllowDeclaredReasons: []string{"human_approved"}},
			{Glob: "roles/a/sub/**", RequireReview: true, AllowActors: []string{"team-b-*"}, AllowDeclaredReasons: []string{"high_confidence"}},
		},
	}
	normalizePolicy(&pol)
	warns := PolicyWarnings(pol)
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "gated_cls") {
		t.Fatalf("#251: expected PolicyWarnings to catch require_review inherited via risk_class, got %v", warns)
	}
	if !strings.Contains(joined, "team-a-*") || !strings.Contains(joined, "team-b-*") {
		t.Fatalf("#251: expected PolicyWarnings to catch disjoint globs team-a-* vs team-b-*, got %v", warns)
	}
	eff, err := pol.ResolveRuleForChangeStrict("roles/a/sub/doc.md", "", "modify", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(eff.CancellationNotes) < 2 {
		t.Fatalf("#251: expected CancellationNotes for disjoint actors & reasons, got %+v", eff.CancellationNotes)
	}

	// #252 items:
	tmp := t.TempDir()
	wsG := filepath.Join(tmp, "ws-g")
	wsH := filepath.Join(tmp, "ws-h")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsG, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsH, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(wsG, "docs", "g.md"), []byte("# G\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsH, "docs", "h.md"), []byte("# H\nv1\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "small.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = false
	cfg.WriteRoots = []config.RootConfig{
		{ID: "kb", Path: wsG, AccessMode: "read_write", PromotionPolicy: "guardian"},
		{ID: "hr", Path: wsH, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. Maintenance first write with guardian_live_apply: false answers waits_for_human!
	wMaint, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "guardian-agent", RootID: "kb", TargetPath: "docs/g.md",
		Content: "# G\nv2\n", BaseSHA: testSHA256("# G\nv1\n"), Summary: "maint first write",
	})
	if err != nil || wMaint.Outcome != "waits_for_human" {
		t.Fatalf("#252: expected waits_for_human on maintenance first write with live_apply=false, got err=%v resp=%+v", err, wMaint)
	}

	// 2. SUPERSEDE on non-guardian root without policy_file clears stale advisory_notes!
	wHR1, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "hr", TargetPath: "docs/h.md",
		Content: "# H\nAKIAIOSFODNN7EXAMPLE\n", BaseSHA: testSHA256("# H\nv1\n"), Summary: "hr secret",
	})
	if err != nil || len(wHR1.AdvisoryNotes) == 0 {
		t.Fatalf("expected advisory notes on rev 1: err=%v resp=%+v", err, wHR1)
	}
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "hr", TargetPath: "docs/h.md",
		Content: "# H\nclean\n", BaseSHA: testSHA256("# H\nv1\n"), Summary: "hr clean",
	}); err != nil {
		t.Fatal(err)
	}
	pHR, _ := eng.getProposalByID(ctx, wHR1.ProposalID)
	if notes := stringSliceFromAny(pHR.Payload["advisory_notes"]); len(notes) != 0 {
		t.Fatalf("#252: stale advisory_notes survived SUPERSEDE on non-guardian root without policy_file: %+v", notes)
	}

	// 3. resolve --reject --declared-reason refused; unknown --declared-reason refused even on open path!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wHR1.ProposalID, Decision: "reject", Actor: "alice-op", DeclaredReason: "human_approved",
	}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("#252: expected ErrInvalidInput for reject --declared-reason, got %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wHR1.ProposalID, Decision: "revert", Actor: "worker-1", DeclaredReason: "bogus_reason",
	}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("#252: expected ErrInvalidInput for unknown declared_reason, got %v", err)
	}

	// 4. OpenReadOnly Recall matching an external source_registry row does NOT panic!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_source", Actor: "guardian-agent",
		Source: &memory.SourceSpec{
			SourceID: "ext-orders", Scope: "domain:ops", Kind: "custom", Provider: "local",
			Location: "/tmp/orders.db", Description: "zealous_external_orders_table", WhenToUse: "orders lookup",
		},
	}); err != nil {
		t.Fatal(err)
	}
	roEng, err := OpenReadOnly(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer roEng.Close()
	roRec, err := roEng.Recall(ctx, memory.RecallRequest{Query: "zealous_external_orders_table", Actor: "worker-1"})
	if err != nil || len(roRec.Sources) == 0 {
		t.Fatalf("#252: OpenReadOnly recall matching external source failed: err=%v resp=%+v", err, roRec)
	}

	// 5. upsert_target with ONLY promotion_policy does not emit no-op curation history!
	histBefore, _, _ := eng.listCurationHistory(ctx, "kb:docs/g.md", 50)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "guardian-agent", RootID: "kb", RelPath: "docs/g.md", PromotionPolicy: "human_review",
	}); err != nil {
		t.Fatal(err)
	}
	histAfter, _, _ := eng.listCurationHistory(ctx, "kb:docs/g.md", 50)
	if len(histAfter) != len(histBefore) {
		t.Fatalf("#252: promotion_policy-only upsert_target emitted no-op curation history (%d -> %d)", len(histBefore), len(histAfter))
	}
}

// TestRound17_253_AdditionalMutationGuards covers remaining mutation guards from #253:
//   - Lock ownership verification before disk write in write & resolve.
//   - Document lock enforcement on revert & auto root.
//   - Direct apply sets _writeback_pending & unattributed; syncSingleProposalFromDisk preserves _writeback_pending.
//   - Equal-timestamp op tie-break via op_id.
//   - direct_applies includes local _writeback_pending even when store is readable (#252).
//   - compact_signals deduplicates duplicate signal_ids.
//   - sync cache invalidation on DB row mutation & orphan mirror zero-write second sync.
func TestRound17_253_AdditionalMutationGuards(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "own.md"), []byte("# Own\nv1\n"), 0o644)
	eng := makeEng("mut.db")
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. Lock ownership check before disk write in write.go: swapping owner.json token aborts write!
	lockName := sha256Hex([]byte("kb:docs/own.md"))[:24] + ".lockdir"
	lockDir := filepath.Join(storeDir, ".locks", lockName)
	eng.testHookBeforeDirectApplyWrite = func() {
		_ = os.WriteFile(filepath.Join(lockDir, "owner.json"), []byte(`{"token":"stolen-by-peer","actor":"peer","pid":99}`), 0o600)
	}
	_, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/own.md", Content: "# Own\nstolen\n",
		BaseSHA: testSHA256("# Own\nv1\n"), Summary: "should fail ownership",
	})
	eng.testHookBeforeDirectApplyWrite = nil
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#253: expected ErrConflict when lock ownership lost before write, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "docs", "own.md")); string(got) != "# Own\nv1\n" {
		t.Fatalf("#253: file was mutated despite lost lock ownership!")
	}
	_ = os.RemoveAll(lockDir)

	// 2. Direct apply with unattributed default actor records unattributed=true, and
	//    direct_applies includes local _writeback_pending apply even when store is readable!
	wUnattr, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "cli", TargetPath: "docs/own.md", Content: "# Own\nv2\n",
		BaseSHA: testSHA256("# Own\nv1\n"), Summary: "unattributed edit",
	})
	if err != nil || wUnattr.Outcome != "applied" || !wUnattr.Unattributed {
		t.Fatalf("#253: expected unattributed direct apply, err=%v resp=%+v", err, wUnattr)
	}
	pUn, _ := eng.getProposalByID(ctx, wUnattr.ProposalID)
	if u, _ := pUn.Payload["unattributed"].(bool); !u {
		t.Fatalf("#253: unattributed not persisted in proposal payload")
	}
	// Simulate pending writeback (remove .md, set _writeback_pending=true) while store IS readable:
	_ = os.Remove(filepath.Join(storeDir, "proposals", wUnattr.ProposalID+".md"))
	pUn.Payload["_writeback_pending"] = true
	_, _ = eng.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pUn.Payload, "{}"), wUnattr.ProposalID)
	// syncSingleProposalFromDisk MUST NOT prune a _writeback_pending row!
	if err := eng.syncSingleProposalFromDisk(ctx, wUnattr.ProposalID); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.getProposalByID(ctx, wUnattr.ProposalID); err != nil {
		t.Fatalf("#253: syncSingleProposalFromDisk pruned _writeback_pending row! %v", err)
	}
	// direct_applies MUST still include this local _writeback_pending apply!
	diagDA, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"direct_applies"}})
	if err != nil {
		t.Fatal(err)
	}
	foundPendingDA := false
	for _, da := range diagDA.DirectApplies {
		if da.ProposalID == wUnattr.ProposalID {
			foundPendingDA = true
		}
	}
	if !foundPendingDA {
		t.Fatalf("#252: direct_applies omitted local _writeback_pending apply while store readable")
	}
	// Restore .md via sync_proposals so revert works cleanly below.
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})

	// 3. Document lock enforced on revert: holding targetLock blocks revert until timeout!
	heldRev, err := eng.acquireCrossMachineTargetLockHandle(ctx, "kb", "docs/own.md", "blocker")
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	_, revLockErr := eng.Resolve(shortCtx, memory.ResolveRequest{
		ProposalID: wUnattr.ProposalID, Decision: "revert", Actor: "worker-1",
	})
	cancel()
	_ = heldRev.Unlock()
	if !errors.Is(revLockErr, memory.ErrConflict) {
		t.Fatalf("#253: expected revert to block on held targetLock and return ErrConflict, got %v", revLockErr)
	}

	// 4. Equal-timestamp tie-break via op_id!
	if !opOrderAfter(0, 1000, "op_B", "p1", 0, 1000, "op_A", "p2") {
		t.Fatalf("#253: equal-timestamp tie-break by op_id failed")
	}
	if opOrderAfter(0, 1000, "op_A", "p2", 0, 1000, "op_B", "p1") {
		t.Fatalf("#253: equal-timestamp tie-break reversed")
	}

	// 5. compact_signals deduplicates duplicate signal_id across files!
	sigDir := filepath.Join(storeDir, "signals")
	_ = os.MkdirAll(sigDir, 0o755)
	dupSig := memory.UsageSignal{
		SignalID: "sig_DUP_253", Kind: "zero_hit_query", MachineID: "m1", Actor: "worker-1",
		Query: "dup_signal_term", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	dupLine, _ := json.Marshal(dupSig)
	_ = os.WriteFile(filepath.Join(sigDir, "m1--0001.jsonl"), append(append([]byte{}, dupLine...), '\n'), 0o644)
	_ = os.WriteFile(filepath.Join(sigDir, "m2--0001.jsonl"), append(append([]byte{}, dupLine...), '\n'), 0o644)
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	diagSig, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	for _, fq := range diagSig.SharedSignals.FoldedQueries {
		if fq.Query == "dup_signal_term" && fq.Count != 1 {
			t.Fatalf("#253: compact_signals double-counted duplicate signal_id: count=%d", fq.Count)
		}
	}

	// 6. Sync cache detects DB row mutation (summary changed in SQLite while status/rev/file unchanged)!
	propDir := filepath.Join(storeDir, "proposals")
	mdFile := filepath.Join(propDir, wUnattr.ProposalID+".md")
	past := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(mdFile, past, past)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	// Tamper with summary in SQLite only (status and patch_rev unchanged).
	rawDB, err := sql.Open("sqlite", eng.handles.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	_, _ = rawDB.Exec(`UPDATE proposals SET summary = 'corrupted-summary' WHERE proposal_id = ?`, wUnattr.ProposalID)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pFixed, _ := eng.getProposalByID(ctx, wUnattr.ProposalID)
	if pFixed.Summary != "unattributed edit" {
		t.Fatalf("#252/#253: sync cache missed DB summary mutation! got %q", pFixed.Summary)
	}
}


// TestRound17_250_LineEndingsAllowedDirectlyWithAdvisoryNotes verifies #250:
// All four previously-refused line-ending cases plus editing existing mixed-EOL
// or bare-CR files without normalizing them are allowed directly (preserving
// exact bytes via content_b64 when needed) with advisory_notes — both on direct
// apply and across queued Write -> Markdown sync -> Resolve -> Revert.
func TestRound17_250_LineEndingsAllowedDirectlyWithAdvisoryNotes(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	engA := makeEng("eol-a.db")
	engB := makeEng("eol-b.db")

	type eolCase struct {
		name     string
		rel      string
		old      []byte
		existed  bool
		new      []byte
		wantNote string
	}
	cases := []eolCase{
		{
			name:     "new_crlf",
			rel:      "new-crlf.md",
			existed:  false,
			new:      []byte("# Title\r\nline1\r\nline2\r\n"),
			wantNote: "new file uses crlf",
		},
		{
			name:     "bare_cr_inline",
			rel:      "bare-cr.md",
			existed:  false,
			new:      []byte("alpha\rbeta\ngamma\n"),
			wantNote: "bare carriage return",
		},
		{
			name:     "bare_cr_trailing",
			rel:      "bare-cr-eof.md",
			existed:  false,
			new:      []byte("trailing-cr\r"),
			wantNote: "bare carriage return",
		},
		{
			name:     "mixed_eol_new",
			rel:      "mixed-new.md",
			existed:  false,
			new:      []byte("line1\r\nline2\nline3\r\n"),
			wantNote: "mixes crlf and lf",
		},
		{
			name:     "convert_lf_to_crlf",
			rel:      "lf-to-crlf.md",
			existed:  true,
			old:      []byte("one\ntwo\n"),
			new:      []byte("one\r\ntwo\r\n"),
			wantNote: "from lf to crlf",
		},
		{
			name:     "convert_crlf_to_lf",
			rel:      "crlf-to-lf.md",
			existed:  true,
			old:      []byte("one\r\ntwo\r\n"),
			new:      []byte("one\ntwo\n"),
			wantNote: "from crlf to lf",
		},
		{
			name:     "keep_existing_mixed_eol",
			rel:      "keep-mixed.md",
			existed:  true,
			old:      []byte("keep1\r\nkeep2\n"),
			new:      []byte("keep1\r\nkeep2\nadded\n"),
			wantNote: "mixes crlf and lf",
		},
		{
			name:     "keep_existing_bare_cr",
			rel:      "keep-bare-cr.md",
			existed:  true,
			old:      []byte("untouched\rcr\nsecond\n"),
			new:      []byte("untouched\rcr\nsecond-edited\n"),
			wantNote: "bare carriage return",
		},
	}

	for _, tc := range cases {
		// 1. Direct apply on open path (docs/<rel>).
		openRel := "docs/" + tc.rel
		openAbs := filepath.Join(wsDir, openRel)
		baseSHA := ""
		if tc.existed {
			if err := os.WriteFile(openAbs, tc.old, 0o644); err != nil {
				t.Fatal(err)
			}
			baseSHA = sha256Hex(tc.old)
		}
		wOpen, err := engA.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: openRel, BaseSHA: baseSHA,
			Content: string(tc.new), Summary: "direct " + tc.name,
		})
		if err != nil || wOpen.Outcome != "applied" {
			t.Fatalf("#250 direct %s failed: err=%v resp=%+v", tc.name, err, wOpen)
		}
		joinedNotes := strings.ToLower(strings.Join(wOpen.AdvisoryNotes, "; "))
		if !strings.Contains(joinedNotes, tc.wantNote) {
			t.Fatalf("#250 direct %s missing expected advisory note %q in %v", tc.name, tc.wantNote, wOpen.AdvisoryNotes)
		}
		gotOpen, _ := os.ReadFile(openAbs)
		if !bytes.Equal(gotOpen, tc.new) || sha256Hex(gotOpen) != wOpen.PostSHA {
			t.Fatalf("#250 direct %s exact bytes mismatch: got %q want %q", tc.name, gotOpen, tc.new)
		}
		// Revert direct apply -> restores exact original bytes (or removes added file).
		if _, err := engA.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wOpen.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "revert " + tc.name,
		}); err != nil {
			t.Fatalf("#250 direct %s revert failed: %v", tc.name, err)
		}
		if tc.existed {
			if gotRev, _ := os.ReadFile(openAbs); !bytes.Equal(gotRev, tc.old) {
				t.Fatalf("#250 direct %s revert mismatch: got %q want %q", tc.name, gotRev, tc.old)
			}
		} else {
			if _, serr := os.Stat(openAbs); !os.IsNotExist(serr) {
				t.Fatalf("#250 direct %s revert did not remove newly added file", tc.name)
			}
		}

		// 2. Queued proposal on gated/<rel> -> Machine B sync -> Resolve approve+apply -> Revert!
		gatedRel := "gated/" + tc.rel
		gatedAbs := filepath.Join(wsDir, gatedRel)
		if tc.existed {
			if err := os.WriteFile(gatedAbs, tc.old, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		wQ, err := engA.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: gatedRel, BaseSHA: baseSHA,
			Content: string(tc.new), Summary: "queued " + tc.name,
		})
		if err != nil || wQ.Outcome != "waits_for_approval" {
			t.Fatalf("#250 queued %s failed: err=%v resp=%+v", tc.name, err, wQ)
		}
		if !strings.Contains(strings.ToLower(strings.Join(wQ.AdvisoryNotes, "; ")), tc.wantNote) {
			t.Fatalf("#250 queued %s missing advisory note %q in %v", tc.name, tc.wantNote, wQ.AdvisoryNotes)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
			t.Fatal(err)
		}
		propB, err := engB.getProposalByID(ctx, wQ.ProposalID)
		if err != nil {
			t.Fatal(err)
		}
		resB, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wQ.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: propB.PatchRev, ExpectedPatchSHA: propB.PatchSHA, Actor: "guardian-agent",
		})
		if err != nil || resB.Status != "applied" {
			t.Fatalf("#250 queued %s resolve failed: err=%v resp=%+v", tc.name, err, resB)
		}
		gotQ, _ := os.ReadFile(gatedAbs)
		if !bytes.Equal(gotQ, tc.new) || sha256Hex(gotQ) != wQ.PostSHA {
			t.Fatalf("#250 queued %s exact bytes mismatch: got %q want %q", tc.name, gotQ, tc.new)
		}
		if _, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wQ.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "revert queued " + tc.name,
		}); err != nil {
			t.Fatalf("#250 queued %s revert failed: %v", tc.name, err)
		}
		if tc.existed {
			if gotRev, _ := os.ReadFile(gatedAbs); !bytes.Equal(gotRev, tc.old) {
				t.Fatalf("#250 queued %s revert mismatch: got %q want %q", tc.name, gotRev, tc.old)
			}
		} else {
			if _, serr := os.Stat(gatedAbs); !os.IsNotExist(serr) {
				t.Fatalf("#250 queued %s revert did not remove newly added file", tc.name)
			}
		}
	}
}
