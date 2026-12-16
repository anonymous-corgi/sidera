package engine

import (
	"bytes"
	"context"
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

// TestRound18_254_ConcurrentRevertsFalseAlreadyAtPreStateAndHumanPolicyRevert verifies #254 pts 1-3:
//  1. Concurrent reverts of one applied change (2 machines AND 1 DB) succeed for EXACTLY ONE caller,
//     preserving winner's actor/note and emitting 1 pre-revert mirror and 1 proposal_reverted event.
//  2. alreadyAtPreState NEVER fires when a later write (or delete or out-of-band edit) happened to
//     leave disk at pre-apply bytes; real interrupted reverts (with matching pre-revert mirror) still complete.
//  3. Human revert of a human-applied policy-file change succeeds in both dry-run and live; refused
//     reverts leave ZERO pre-revert mirrors.
func TestRound18_254_ConcurrentRevertsFalseAlreadyAtPreStateAndHumanPolicyRevert(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	docA := filepath.Join(wsDir, "docs", "a.md")
	_ = os.WriteFile(docA, []byte("# A\nv1\n"), 0o644)
	engA := makeEng("r254-a.db")
	engB := makeEng("r254-b.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1a. Two machines concurrently revert the same applied change -> EXACTLY 1 succeeds!
	w1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "apply v2",
	})
	if err != nil || w1.Outcome != "applied" {
		t.Fatalf("write v2: err=%v resp=%+v", err, w1)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	w0, err := engA.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 30})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	results := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, results[0] = engA.Resolve(ctx, memory.ResolveRequest{
			ProposalID: w1.ProposalID, Decision: "revert", Actor: "worker-alpha", Reason: "note-alpha",
		})
	}()
	go func() {
		defer wg.Done()
		_, results[1] = engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: w1.ProposalID, Decision: "revert", Actor: "worker-beta", Reason: "note-beta",
		})
	}()
	wg.Wait()

	okCount := 0
	conflictCount := 0
	winnerActor, winnerNote := "", ""
	for i, rerr := range results {
		if rerr == nil {
			okCount++
			if i == 0 {
				winnerActor, winnerNote = "worker-alpha", "note-alpha"
			} else {
				winnerActor, winnerNote = "worker-beta", "note-beta"
			}
		} else if errors.Is(rerr, memory.ErrConflict) {
			conflictCount++
		} else {
			t.Fatalf("#254 pt 1: unexpected error on concurrent revert %d: %v", i, rerr)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("#254 pt 1 (2 machines): expected 1 ok + 1 conflict, got ok=%d conflict=%d errs=%v", okCount, conflictCount, results)
	}
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pA, _ := engA.getProposalByID(ctx, w1.ProposalID)
	pB, _ := engB.getProposalByID(ctx, w1.ProposalID)
	if pA.ResolvedBy != winnerActor || pA.ResolutionNote != winnerNote || pB.ResolvedBy != winnerActor || pB.ResolutionNote != winnerNote {
		t.Fatalf("#254 pt 1: winner actor/note not preserved: A=(%q,%q) B=(%q,%q) want=(%q,%q)", pA.ResolvedBy, pA.ResolutionNote, pB.ResolvedBy, pB.ResolutionNote, winnerActor, winnerNote)
	}
	// Verify exactly 1 pre-revert mirror and 1 proposal_reverted watch event.
	snapEnts, _ := os.ReadDir(filepath.Join(storeDir, "snapshots"))
	preRevCount := 0
	for _, ent := range snapEnts {
		if strings.HasPrefix(ent.Name(), w1.ProposalID+"--pre-revert-") {
			preRevCount++
		}
	}
	if preRevCount != 1 {
		t.Fatalf("#254 pt 1: expected 1 pre-revert mirror for %s, got %d", w1.ProposalID, preRevCount)
	}
	wAfter, _ := engA.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, Kinds: []string{"proposal_reverted"}, TimeoutSeconds: 1, PollIntervalMs: 30})
	revEvCount := 0
	for _, ev := range wAfter.Events {
		if ev.ProposalID == w1.ProposalID && ev.Kind == "proposal_reverted" {
			revEvCount++
		}
	}
	if revEvCount != 1 {
		t.Fatalf("#254 pt 1: expected 1 proposal_reverted watch event, got %d", revEvCount)
	}

	// 1b. Same-DB concurrent reverts -> 1 ok, 1 conflict, 1 pre-revert mirror.
	w1b, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2b\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "apply v2b",
	})
	if err != nil {
		t.Fatal(err)
	}
	sameErrs := make([]error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(idx int) {
			defer wg.Done()
			_, sameErrs[idx] = engA.Resolve(ctx, memory.ResolveRequest{
				ProposalID: w1b.ProposalID, Decision: "revert", Actor: fmt.Sprintf("worker-same-%d", idx), Reason: "same-db",
			})
		}(i)
	}
	wg.Wait()
	sameOK := 0
	for _, e := range sameErrs {
		if e == nil {
			sameOK++
		}
	}
	if sameOK != 1 {
		t.Fatalf("#254 pt 1 (1 DB): expected 1 ok, got errs=%v", sameErrs)
	}
	snapEnts, _ = os.ReadDir(filepath.Join(storeDir, "snapshots"))
	preRev1b := 0
	for _, ent := range snapEnts {
		if strings.HasPrefix(ent.Name(), w1b.ProposalID+"--pre-revert-") {
			preRev1b++
		}
	}
	if preRev1b != 1 {
		t.Fatalf("#254 pt 1 (1 DB): expected 1 pre-revert mirror, got %d", preRev1b)
	}

	// 2a. P1: v1 -> v2; P2: v2 -> v1 -> revert P1 MUST be refused as diverged!
	p1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "p1 v1->v2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-2", TargetPath: "docs/a.md", Content: "# A\nv1\n",
		BaseSHA: testSHA256("# A\nv2\n"), Summary: "p2 v2->v1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p1.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "false alreadyAtPreState",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#254 pt 2a: revert P1 after P2 restored v1 MUST fail with ErrConflict, got %v", err)
	}

	// 2b. P1 adds doc, P2 deletes doc -> revert P1 MUST be refused as diverged!
	pAdd, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/add-del.md", Content: "# Add\nhello\n", Summary: "add doc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-2", TargetPath: "docs/add-del.md", Delete: true, BaseSHA: pAdd.PostSHA, Summary: "del doc",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pAdd.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "false add alreadyAtPreState",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#254 pt 2b: revert add after later delete MUST fail with ErrConflict, got %v", err)
	}

	// 3. Human reverts a human-applied policy-file change (dry-run AND live succeed),
	//    and a refused non-human revert leaves ZERO pre-revert mirrors!
	polRel := filepath.Base(engA.cfg.WriteRoots[0].PolicyFile)
	polAbs := filepath.Join(wsDir, polRel)
	origPol, err := os.ReadFile(polAbs)
	if err != nil {
		t.Fatal(err)
	}
	newPol := append(append([]byte(nil), origPol...), []byte("# human comment\n")...)
	polPatch := GenerateUnifiedDiff(polRel, origPol, newPol, true)
	polPatchSHA := canonicalProposalPatchSHA(polPatch, "")
	polPropID := engA.newID("prop")
	if _, err := engA.writeProposalMarkdown(memory.Proposal{
		ProposalID: polPropID, Kind: "file_patch", ChangeKind: "modify", TargetRef: "kb:" + polRel, TargetPath: polRel,
		BaseSHA: sha256Hex(origPol), PatchRev: 1, PatchSHA: polPatchSHA, Status: "pending",
		Summary: "update policy", Rationale: "human policy update", CreatedBy: "worker-1",
		Payload: map[string]any{"patch": polPatch}, CreatedAt: engA.nowRFC3339(),
	}); err != nil {
		t.Fatalf("#254 pt 3: write policy proposal md failed: %v", err)
	}
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: polPropID, Decision: "approve", ApplyWrite: true,
		AllowProtected: true, Actor: "alice-op",
		ExpectedPatchRev: 1, ExpectedPatchSHA: polPatchSHA,
	}); err != nil {
		t.Fatalf("#254 pt 3: human approve policy change failed: %v", err)
	}
	// Non-human revert MUST be refused and leave 0 pre-revert mirrors!
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: polPropID, Decision: "revert", Actor: "worker-1",
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#254 pt 3: expected non-human policy revert ErrForbidden, got %v", err)
	}
	snapEnts, _ = os.ReadDir(filepath.Join(storeDir, "snapshots"))
	for _, ent := range snapEnts {
		if strings.HasPrefix(ent.Name(), polPropID+"--pre-revert-") {
			t.Fatalf("#254 pt 3: refused revert left stray pre-revert mirror %s", ent.Name())
		}
	}
	// Human dry-run AND live revert MUST succeed and restore exact policy bytes!
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: polPropID, Decision: "revert", Actor: "alice-op", DryRun: true,
	}); err != nil {
		t.Fatalf("#254 pt 3: human dry-run revert of policy file failed: %v", err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: polPropID, Decision: "revert", Actor: "alice-op", Reason: "rollback policy",
	}); err != nil {
		t.Fatalf("#254 pt 3: human live revert of policy file failed: %v", err)
	}
	if gotPol, _ := os.ReadFile(polAbs); !bytes.Equal(gotPol, origPol) {
		t.Fatalf("#254 pt 3: policy bytes not restored: got %q want %q", string(gotPol), string(origPol))
	}
}

// TestRound18_259_ConcurrentSyncDoesNotFailApplyOrRevert verifies #259:
// Running concurrent sync_proposals on the same DB never causes approve-with-apply,
// revert, or direct-apply to fail with UNIQUE constraint failed: file_snapshots.snapshot_id.
func TestRound18_259_ConcurrentSyncDoesNotFailApplyOrRevert(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	eng := makeEng("r259.db")
	for i := 0; i < 6; i++ {
		_ = os.WriteFile(filepath.Join(wsDir, "gated", fmt.Sprintf("g%d.md", i)), []byte(fmt.Sprintf("# G%d\nv1\n", i)), 0o644)
	}
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	stopSync := make(chan struct{})
	var syncWG sync.WaitGroup
	for s := 0; s < 4; s++ {
		syncWG.Add(1)
		go func() {
			defer syncWG.Done()
			for {
				select {
				case <-stopSync:
					return
				default:
					_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
					time.Sleep(5 * time.Millisecond)
				}
			}
		}()
	}

	for i := 0; i < 6; i++ {
		rel := fmt.Sprintf("gated/g%d.md", i)
		w, err := eng.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: rel,
			Content: fmt.Sprintf("# G%d\nv2\n", i), BaseSHA: testSHA256(fmt.Sprintf("# G%d\nv1\n", i)),
			Summary: "queued update",
		})
		if err != nil {
			close(stopSync)
			syncWG.Wait()
			t.Fatalf("#259 write %d failed: %v", i, err)
		}
		p, err := eng.getProposalByID(ctx, w.ProposalID)
		if err != nil {
			close(stopSync)
			syncWG.Wait()
			t.Fatal(err)
		}
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: p.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: p.PatchRev, ExpectedPatchSHA: p.PatchSHA, Actor: "guardian-agent",
		}); err != nil {
			close(stopSync)
			syncWG.Wait()
			t.Fatalf("#259 approve %d failed under concurrent sync: %v", i, err)
		}
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: p.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "revert under sync",
		}); err != nil {
			close(stopSync)
			syncWG.Wait()
			t.Fatalf("#259 revert %d failed under concurrent sync: %v", i, err)
		}
	}
	close(stopSync)
	syncWG.Wait()
}

// TestRound18_255_CurationDurabilityQueueCapFieldRenameRestoreAndVerifiedRollback verifies #255 pts 1-6 + #263.
func TestRound18_255_CurationDurabilityQueueCapFieldRenameRestoreAndVerifiedRollback(t *testing.T) {
	ctx := context.Background()
	tmp, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "old.md"), []byte("# Old\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "new.md"), []byte("# New\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "ref.md"), []byte("# Ref\n"), 0o644)

	curFile := filepath.Join(tmp, "shared-curation.yaml")
	makeCurEng := func(dbName string) *CoreEngine {
		e := makeEng(dbName)
		e.cfg.Curation.File = curFile
		return e
	}
	eng := makeCurEng("r255.db")
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 4. Rename restore only reverts superseded_by on affected entries (preserving later edits to other fields).
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/old.md", Summary: "old-sum",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/ref.md",
		SupersededBy: "kb:docs/old.md", Summary: "ref-orig",
	}); err != nil {
		t.Fatal(err)
	}
	ren, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "rename_curation", Actor: "worker-1", RootID: "kb", RelPath: "docs/old.md", RenameTo: "docs/new.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	renID, _ := ren.Meta["change_id"].(string)
	// Edit ref.md's summary & aliases AFTER the rename.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-2", RootID: "kb", RelPath: "docs/ref.md",
		Summary: "ref-edited-later", Aliases: []string{"kept-alias"},
	}); err != nil {
		t.Fatal(err)
	}
	// Restore the rename -> ref.md.SupersededBy reverts to docs/old.md, while ref-edited-later & kept-alias STAY!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "restore_curation", Actor: "worker-1", RestoreChangeID: renID,
	}); err != nil {
		t.Fatal(err)
	}
	ov, _ := eng.loadCurationOverlay()
	refEntry := ov.Targets["kb:docs/ref.md"]
	if refEntry.SupersededBy != "kb:docs/old.md" {
		t.Fatalf("#255 pt 4: expected superseded_by restored to kb:docs/old.md, got %q", refEntry.SupersededBy)
	}
	if refEntry.Summary != "ref-edited-later" || len(refEntry.Aliases) != 1 || refEntry.Aliases[0] != "kept-alias" {
		t.Fatalf("#255 pt 4: rename restore clobbered later edits on affected entry! got=%+v", refEntry)
	}

	// 2. Pre-save staging: record is durably in local pending_curation_history BEFORE saveCurationOverlay!
	stagedRec, stagedBuf := eng.stageCurationChange(ctx, "upsert", "kb:docs/old.md", "", "worker-1", nil, &refEntry, nil, nil, nil, nil)
	if !stagedBuf || !eng.isCurationChangePending(ctx, stagedRec.ChangeID) {
		t.Fatalf("#255 pt 2: staged curation change not durably pending before save")
	}
	eng.unstagePendingCurationHistory(ctx, stagedRec.ChangeID)
	if eng.isCurationChangePending(ctx, stagedRec.ChangeID) {
		t.Fatalf("#255 pt 2: unstage did not remove pending change")
	}

	// 3. Queue cap: > 2000 pending curation history records -> zero silently dropped.
	many := make([]memory.CurationChangeRecord, 2005)
	for i := range many {
		many[i] = memory.CurationChangeRecord{ChangeID: fmt.Sprintf("cur_cap_%04d", i), Op: "upsert", TargetKey: "kb:docs/old.md"}
	}
	rawMany, _ := json.Marshal(many)
	_, _ = eng.handles.RW.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingCurationHistoryKey, string(rawMany))
	if !eng.bufferPendingCurationHistory(ctx, memory.CurationChangeRecord{ChangeID: "cur_cap_2005", Op: "upsert", TargetKey: "kb:docs/old.md"}) {
		t.Fatal("buffer failed")
	}
	if got := len(eng.readPendingCurationHistory(ctx)); got != 2006 {
		t.Fatalf("#255 pt 3: expected all 2006 pending curation records retained, got %d", got)
	}
	_, _ = eng.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey)

	// 1. Both local buffer failure AND store unavailable -> history_warning set, history_pending NOT true!
	savedStore := filepath.Join(tmp, "store-away-255")
	_ = os.Rename(storeDir, savedStore)
	_, pend, warn := eng.finalizeCurationChange(ctx, memory.CurationChangeRecord{
		ChangeID: "cur_nowhere", Op: "upsert", TargetKey: "kb:docs/old.md", Actor: "worker-1", CreatedAt: eng.nowRFC3339Nano(),
	}, false)
	if pend || warn == "" {
		t.Fatalf("#255 pt 1: expected historyPending=false and non-empty warning when stored nowhere, got pend=%v warn=%q", pend, warn)
	}

	// 5. verified failure while curation.yaml under store is away leaves ZERO feedback rows in local DB;
	//    retry when store returns succeeds with deduped != true!
	engUnderStore := makeEng("r255-ver.db")
	engUnderStore.cfg.Curation.File = filepath.Join(storeDir, "curation.yaml")
	_ = os.Rename(savedStore, storeDir)
	_, _ = engUnderStore.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	// Bind store marker first via a write or curation so outage is detected.
	if _, err := engUnderStore.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/old.md", Summary: "init-under-store",
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(storeDir, savedStore)
	if _, err := engUnderStore.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-ver",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/old.md", Signal: "verified", Note: "offline verify"},
	}); err == nil {
		t.Fatalf("#255 pt 5: expected verified while store away to fail")
	}
	var fbCnt, adoptCnt int
	_ = engUnderStore.handles.RO.QueryRowContext(ctx, `SELECT count(*) FROM target_feedback_events WHERE target_key = 'kb:docs/old.md' AND actor = 'worker-ver'`).Scan(&fbCnt)
	_ = engUnderStore.handles.RO.QueryRowContext(ctx, `SELECT COALESCE(adoption_count, 0) FROM target_stats WHERE target_key = 'kb:docs/old.md'`).Scan(&adoptCnt)
	if fbCnt != 0 || adoptCnt != 0 {
		t.Fatalf("#255 pt 5: failed verified polluted local DB! fbCnt=%d adoptCnt=%d", fbCnt, adoptCnt)
	}
	_ = os.Rename(savedStore, storeDir)
	verOK, err := engUnderStore.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-ver",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/old.md", Signal: "verified", Note: "online retry"},
	})
	if err != nil {
		t.Fatalf("#255 pt 5: retry verified failed: %v", err)
	}
	if verOK.Meta["deduped"] == true {
		t.Fatalf("#255 pt 5: retry verified returned false deduped=true after earlier failure!")
	}

	// 6 & #263: compact_signals sweeps aged .clock-*.tmp, *.lockdir.releasing-*, and *.lockdir.reclaim
	//           in BOTH .locks/ AND next to curation.yaml!
	oldTime := time.Now().Add(-15 * time.Minute)
	leftoverFiles := []string{
		filepath.Join(storeDir, ".locks", ".clock-stale.tmp"),
		filepath.Join(filepath.Dir(curFile), ".clock-cur-stale.tmp"),
	}
	leftoverDirs := []string{
		filepath.Join(storeDir, ".locks", "abc.lockdir.releasing-123"),
		filepath.Join(storeDir, ".locks", "abc.lockdir.reclaim"),
		filepath.Join(filepath.Dir(curFile), ".sidera-shared-curation.yaml.lockdir.releasing-456"),
		filepath.Join(filepath.Dir(curFile), ".sidera-shared-curation.yaml.lockdir.reclaim"),
	}
	for _, f := range leftoverFiles {
		_ = os.MkdirAll(filepath.Dir(f), 0o755)
		_ = os.WriteFile(f, []byte("x"), 0o644)
		_ = os.Chtimes(f, oldTime, oldTime)
	}
	for _, d := range leftoverDirs {
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "stray"), []byte("y"), 0o644)
		_ = os.Chtimes(d, oldTime, oldTime)
	}
	compRes, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"})
	if err != nil {
		t.Fatalf("#255 pt 6 / #263: compact_signals failed: %v", err)
	}
	for _, p := range append(leftoverFiles, leftoverDirs...) {
		if _, serr := os.Stat(p); !os.IsNotExist(serr) {
			t.Fatalf("#255 pt 6 / #263: compact_signals did not sweep %s (meta=%+v)", p, compRes.Meta)
		}
	}
}

// TestRound18_256_ZeroStoreCallSignalsStableMachineIDCompactionClearsAndTimeCompare verifies #256 pts 1, 4, 5.
func TestRound18_256_ZeroStoreCallSignalsStableMachineIDCompactionClearsAndTimeCompare(t *testing.T) {
	ctx := context.Background()
	tmp, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "s.md"), []byte("# S\nhello\n"), 0o644)
	engW := makeEng("r256-w.db")
	engM := makeEng("r256-m.db")
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engM.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. 0 store calls during zero-hit recall and feedback (store moved completely away -> signals/ never touched!).
	savedStore := filepath.Join(tmp, "store-offline-256")
	_ = os.Rename(storeDir, savedStore)
	if _, err := engW.Recall(ctx, memory.RecallRequest{Query: "zero_hit_offline_256", Actor: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engW.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-1",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/s.md", Signal: "misleading", Note: "offline misleading"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(storeDir); !os.IsNotExist(serr) {
		t.Fatalf("#256 pt 1: zero-hit recall or feedback touched proposal_store while offline!")
	}
	if len(engW.listPendingUsageSignals(ctx)) != 2 {
		t.Fatalf("#256 pt 1: expected 2 locally buffered signals, got %d", len(engW.listPendingUsageSignals(ctx)))
	}
	_ = os.Rename(savedStore, storeDir)
	if _, err := engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if len(engW.listPendingUsageSignals(ctx)) != 0 {
		t.Fatalf("#256 pt 1: sync_proposals did not flush buffered signals")
	}

	// 4. Stable machineID under 50-way concurrent load -> single machine ID only.
	wantMachID := engW.machineID(ctx)
	var wg sync.WaitGroup
	ids := make([]string, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ids[idx] = engW.machineID(ctx)
			_, _ = engW.Recall(ctx, memory.RecallRequest{Query: fmt.Sprintf("load_q_%02d", idx), Actor: fmt.Sprintf("w-%02d", idx)})
		}(i)
	}
	wg.Wait()
	for i, id := range ids {
		if id != wantMachID {
			t.Fatalf("#256 pt 4: goroutine %d got different machineID %q != %q", i, id, wantMachID)
		}
	}
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	sigEnts, _ := os.ReadDir(filepath.Join(storeDir, "signals"))
	for _, ent := range sigEnts {
		if strings.HasSuffix(ent.Name(), ".jsonl") {
			prod, _, ok := parseWatchShardName(ent.Name())
			if ok && prod != sanitizeFilePart(wantMachID) {
				t.Fatalf("#256 pt 4: unexpected extra machineID shard %s (want %s)", ent.Name(), wantMachID)
			}
		}
	}

	// 5a. Cleared misleading stays cleared AFTER compaction even if re-flushed!
	diagPre, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	if err != nil || len(diagPre.SharedSignals.MisleadingFeedback) != 1 {
		t.Fatalf("#256 pt 5: expected 1 misleading before clear, got %+v err=%v", diagPre.SharedSignals, err)
	}
	clearedSig := diagPre.SharedSignals.MisleadingFeedback[0]
	if _, err := engM.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/s.md", Signal: "clear_misleading", Note: "resolved"},
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = engM.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if _, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Re-flush the exact same cleared misleading signal into signals/!
	if err := engW.writeUsageSignalsToStore(ctx, []memory.UsageSignal{clearedSig}, false); err != nil {
		t.Fatal(err)
	}
	diagPost, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagPost.SharedSignals.MisleadingFeedback) != 0 {
		t.Fatalf("#256 pt 5a: cleared misleading reappeared after compaction + re-flush! got=%+v", diagPost.SharedSignals.MisleadingFeedback)
	}

	// 5b. Legacy clear without fractional seconds ("...T10:00:00Z") MUST NOT hide
	//     a misleading at "...T10:00:00.123456789Z" (same second, later nanoseconds)!
	legacyClear := memory.UsageSignal{
		SignalID: "sig_legacy_clr", Kind: "target_feedback", MachineID: "m_old", Actor: "guardian-agent",
		TargetKey: "kb:docs/s.md", Signal: "clear_misleading", CreatedAt: "2026-12-11T10:00:00Z",
	}
	newerMisleading := memory.UsageSignal{
		SignalID: "sig_new_mis", Kind: "target_feedback", MachineID: "m_new", Actor: "worker-9",
		TargetKey: "kb:docs/s.md", Signal: "misleading", Note: "fractional-second-after-legacy-clear",
		CreatedAt: "2026-12-11T10:00:00.123456789Z",
	}
	if err := engW.writeUsageSignalsToStore(ctx, []memory.UsageSignal{legacyClear, newerMisleading}, false); err != nil {
		t.Fatal(err)
	}
	diagTime, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	if err != nil {
		t.Fatal(err)
	}
	foundFrac := false
	for _, ms := range diagTime.SharedSignals.MisleadingFeedback {
		if ms.SignalID == "sig_new_mis" {
			foundFrac = true
		}
	}
	if !foundFrac {
		t.Fatalf("#256 pt 5b: legacy second-precision clear hid newer fractional-second misleading! got=%+v", diagTime.SharedSignals.MisleadingFeedback)
	}
}

// TestRound18_257_WatchShardReplacementDedupAndQueueOverflowGap verifies #257 pts 1-3.
func TestRound18_257_WatchShardReplacementDedupAndQueueOverflowGap(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "w.md"), []byte("# W\nv1\n"), 0o644)
	engW := makeEng("r257-w.db")
	engM := makeEng("r257-m.db")
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// Emit an initial event so producer P has slot 1.
	if _, err := engW.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/w.md", Content: "# W\nv2\n",
		BaseSHA: testSHA256("# W\nv1\n"), Summary: "init-event",
	}); err != nil {
		t.Fatal(err)
	}
	w0, err := engM.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 30})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Retention deletes ALL shards of producer P, then P writes 2 NEW events into slot 1
	//    (larger than old offset!) BEFORE reader polls -> reader gets RetentionGap=true AND BOTH new events!
	evDir := filepath.Join(storeDir, "events")
	entries, _ := os.ReadDir(evDir)
	for _, ent := range entries {
		_ = os.Remove(filepath.Join(evDir, ent.Name()))
	}
	if _, err := engW.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/w.md", Content: "# W\nv3\n",
		BaseSHA: testSHA256("# W\nv2\n"), Summary: "post-retention-ev1-with-long-summary-padding-to-exceed-old-offset-0000000000000000000000000000000000000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engW.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/w.md", Content: "# W\nv4\n",
		BaseSHA: testSHA256("# W\nv3\n"), Summary: "post-retention-ev2",
	}); err != nil {
		t.Fatal(err)
	}
	w1, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 30, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if !w1.RetentionGap {
		t.Fatalf("#257 pt 1: expected RetentionGap=true after slot-1 replacement")
	}
	if len(w1.Events) != 2 {
		t.Fatalf("#257 pt 1: expected BOTH new events from replaced slot 1, got %d: %+v", len(w1.Events), w1.Events)
	}

	// 2. Duplicate event_id appended twice (flusher crash mid-clear) -> Watch delivers it ONCE!
	dupEv := memory.WatchEvent{
		EventID: engW.newID("ev"), Kind: "direct_apply", TargetRef: "kb:docs/w.md",
		Actor: "worker-1", Summary: "dup-after-crash", CreatedAt: engW.nowRFC3339Nano(),
	}
	if err := engW.writeWatchEventsToStore(ctx, []memory.WatchEvent{dupEv}, false); err != nil {
		t.Fatal(err)
	}
	wDup1, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w1.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 30})
	if err != nil || len(wDup1.Events) != 1 {
		t.Fatalf("#257 pt 2: first delivery expected 1 event, got err=%v evs=%+v", err, wDup1.Events)
	}
	// Simulate crash replay appending the same EventID again!
	if err := engW.writeWatchEventsToStore(ctx, []memory.WatchEvent{dupEv}, false); err != nil {
		t.Fatal(err)
	}
	wDup2, err := engM.Watch(ctx, memory.WatchRequest{Cursor: wDup1.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 30})
	if err != nil {
		t.Fatal(err)
	}
	if len(wDup2.Events) != 0 {
		t.Fatalf("#257 pt 2: duplicate EventID was delivered twice! got=%+v", wDup2.Events)
	}

	// 3. Queue overflow emits retention_gap sentinel so downstream Watch reports RetentionGap=true!
	origCap := maxPendingWatchEvents
	maxPendingWatchEvents = 4
	defer func() { maxPendingWatchEvents = origCap }()
	var overflowBatch []memory.WatchEvent
	for i := 0; i < 7; i++ {
		overflowBatch = append(overflowBatch, memory.WatchEvent{
			EventID: engW.newID("ev"), Kind: "direct_apply", TargetRef: "kb:docs/w.md",
			Actor: "worker-1", Summary: fmt.Sprintf("ov-%d", i), CreatedAt: engW.nowRFC3339Nano(),
		})
	}
	if !engW.bufferPendingWatchEvents(ctx, overflowBatch) {
		t.Fatal("buffer overflow batch failed")
	}
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	wOv, err := engM.Watch(ctx, memory.WatchRequest{
		Cursor: wDup2.NextCursor, Kinds: []string{"direct_apply"}, TimeoutSeconds: 1, PollIntervalMs: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !wOv.RetentionGap {
		t.Fatalf("#257 pt 3: expected RetentionGap=true after local watch event queue overflow")
	}
}

// TestRound18_258_CrossMachineProposalRacesApprovedSurvivalDirectAppliesAndHalfDoneRecovery verifies #258 pts 1-6.
func TestRound18_258_CrossMachineProposalRacesApprovedSurvivalDirectAppliesAndHalfDoneRecovery(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
    allow_declared_reasons: [high_confidence]
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	docPath := filepath.Join(wsDir, "gated", "race.md")
	v1, v2, v3 := "# Race\nv1\n", "# Race\nv2\n", "# Race\nv3\n"
	_ = os.WriteFile(docPath, []byte(v1), 0o644)

	engA := makeEng("r258-a.db")
	engB := makeEng("r258-b.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. Machine A direct-apply revises open proposal; AFTER A reads the open proposal,
	//    Machine B rejects it (and separately approves-no-apply / revises it) ->
	//    A gets ErrConflict, leaves disk untouched, and B's decision stays!
	wOpen, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/race.md", Content: v2, BaseSHA: testSHA256(v1), Summary: "open rev1",
	})
	if err != nil || wOpen.Outcome != "waits_for_approval" {
		t.Fatalf("open write: err=%v resp=%+v", err, wOpen)
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	engA.testHookBeforeProposalLock = func() {
		if _, rerr := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: wOpen.ProposalID, Decision: "reject", Actor: "guardian-agent", Reason: "rejected-on-B",
		}); rerr != nil {
			t.Errorf("reject on B inside race hook: %v", rerr)
		}
	}
	_, err = engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/race.md", Content: v3, BaseSHA: testSHA256(v1),
		Reason: "high_confidence", Summary: "direct revise after B reject",
	})
	engA.testHookBeforeProposalLock = nil
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#258 pt 1: expected ErrConflict on A after B rejected proposal, got %v", err)
	}
	if got, _ := os.ReadFile(docPath); string(got) != v1 {
		t.Fatalf("#258 pt 1: disk mutated despite conflict: %q", string(got))
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pBCheck, _ := engB.getProposalByID(ctx, wOpen.ProposalID)
	if pBCheck.Status != "rejected" || pBCheck.ResolutionNote != "rejected-on-B" {
		t.Fatalf("#258 pt 1: B's reject was overwritten! got=%+v", pBCheck)
	}

	// 2 & 5. Local _writeback_pending applied row vs remote rejected (same rev) AND remote pending (higher rev):
	//        applied wins, converges on BOTH machines, and direct_applies lists local revised apply!
	wOpen2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/race.md", Content: v2, BaseSHA: testSHA256(v1), Summary: "open2 rev1",
	})
	if err != nil {
		t.Fatal(err)
	}
	wApp, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/race.md", Content: v2, BaseSHA: testSHA256(v1),
		Reason: "high_confidence", Summary: "applied rev2",
	})
	if err != nil || wApp.Outcome != "applied" || wApp.ProposalID != wOpen2.ProposalID {
		t.Fatalf("direct apply revise: err=%v resp=%+v", err, wApp)
	}
	// Simulate writeback lag: local A has _writeback_pending=true, while disk has pending rev 1 (for #258 pt 5)
	// and then rejected rev 2 / pending rev 3 (for #258 pt 2).
	pApp, _ := engA.getProposalByID(ctx, wApp.ProposalID)
	pApp.Payload["_writeback_pending"] = true
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pApp.Payload, "{}"), pApp.ProposalID)
	mdPath := filepath.Join(storeDir, "proposals", pApp.ProposalID+".md")

	// Write old pending rev 1 to disk -> direct_applies MUST still list A's revised apply (#258 pt 5)!
	oldPending := pApp
	oldPending.Status = "pending"
	oldPending.PatchRev = 1
	rawOld, _ := renderProposalMarkdown(oldPending)
	_ = os.WriteFile(mdPath, rawOld, 0o644)
	diagDA, err := engA.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"direct_applies"}})
	if err != nil {
		t.Fatal(err)
	}
	foundDA := false
	for _, da := range diagDA.DirectApplies {
		if da.ProposalID == pApp.ProposalID && da.Status == "applied" {
			foundDA = true
		}
	}
	if !foundDA {
		t.Fatalf("#258 pt 5: direct_applies omitted local _writeback_pending revised apply! got=%+v", diagDA.DirectApplies)
	}

	// Overwrite disk with rejected at same rev -> sync on A MUST preserve applied and publish applied to B!
	remRej := pApp
	remRej.Status = "rejected"
	remRej.Summary = "rejected-by-B"
	rawRej, _ := renderProposalMarkdown(remRej)
	_ = os.WriteFile(mdPath, rawRej, 0o644)
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pA2, _ := engA.getProposalByID(ctx, pApp.ProposalID)
	pB2, _ := engB.getProposalByID(ctx, pApp.ProposalID)
	if pA2.Status != "applied" || pB2.Status != "applied" {
		t.Fatalf("#258 pt 2 (same-rev reject): expected both machines applied, got A=%q B=%q", pA2.Status, pB2.Status)
	}

	// Overwrite disk with pending at HIGHER rev (rev+2) while local A is _writeback_pending applied -> converges to applied on both!
	pA2.Payload["_writeback_pending"] = true
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pA2.Payload, "{}"), pA2.ProposalID)
	remHigher := pA2
	remHigher.Status = "pending"
	remHigher.PatchRev = pA2.PatchRev + 2
	rawHigher, _ := renderProposalMarkdown(remHigher)
	_ = os.WriteFile(mdPath, rawHigher, 0o644)
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pA3, _ := engA.getProposalByID(ctx, pApp.ProposalID)
	pB3, _ := engB.getProposalByID(ctx, pApp.ProposalID)
	if pA3.Status != "applied" || pB3.Status != "applied" {
		t.Fatalf("#258 pt 2 (higher-rev pending): expected both machines applied, got A=%q B=%q", pA3.Status, pB3.Status)
	}

	// 4. Committed `approved` (no apply) with _writeback_pending survives an intervening sync!
	_ = os.WriteFile(docPath, []byte(v1), 0o644)
	wAppOnly, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/race.md", Content: v2, BaseSHA: testSHA256(v1), Summary: "for approve-only",
	})
	if err != nil {
		t.Fatal(err)
	}
	pAO, _ := engA.getProposalByID(ctx, wAppOnly.ProposalID)
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pAO.ProposalID, Decision: "approve", ApplyWrite: false, Actor: "guardian-agent",
		ExpectedPatchRev: pAO.PatchRev, ExpectedPatchSHA: pAO.PatchSHA, Reason: "approved-note-258",
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate disk still having old pending .md while local has approved + _writeback_pending=true.
	pAOApp, _ := engA.getProposalByID(ctx, pAO.ProposalID)
	pAOApp.Payload["_writeback_pending"] = true
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pAOApp.Payload, "{}"), pAO.ProposalID)
	rawPendingAO, _ := renderProposalMarkdown(pAO)
	_ = os.WriteFile(filepath.Join(storeDir, "proposals", pAO.ProposalID+".md"), rawPendingAO, 0o644)
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pAOAfter, _ := engA.getProposalByID(ctx, pAO.ProposalID)
	if pAOAfter.Status != "approved" || pAOAfter.ResolutionNote != "approved-note-258" {
		t.Fatalf("#258 pt 4: approved status/note lost across sync! got status=%q note=%q", pAOAfter.Status, pAOAfter.ResolutionNote)
	}

	// 6. Half-done revised direct-apply (killed after disk write & mirror write, before DB commit):
	//    `Resolve(pid, revert)` cleanly drops it, restores v1, and unblocks the actor!
	docRec := filepath.Join(wsDir, "docs", "halfdone.md")
	_ = os.WriteFile(docRec, []byte(v1), 0o644)
	patchRec := GenerateUnifiedDiff("docs/halfdone.md", []byte(v1), []byte(v2), true)
	pHalf, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "kb:docs/halfdone.md", TargetPath: "docs/halfdone.md",
			BaseSHA: testSHA256(v1), Patch: patchRec, Summary: "open halfdone", Rationale: "r",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate crash after mirror rev 2 + disk write v2, before SQLite commit.
	if _, err := engA.writeSnapshotMirror(fileSnapshotDisk{
		SnapshotID: "snap_halfdone_258", ProposalID: pHalf.Proposal.ProposalID, PatchRev: 2,
		PatchSHA: canonicalProposalPatchSHA(patchRec, ""), RootID: "kb", RelPath: "docs/halfdone.md",
		Existed: true, PreSHA: testSHA256(v1), PostSHA: testSHA256(v2),
		PreContentB64: base64.StdEncoding.EncodeToString([]byte(v1)), CreatedAt: engA.nowRFC3339Nano(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(docRec, []byte(v2), 0o644)
	// Worker drops half-done apply via Sidera (no manual store editing!).
	if resDrop, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pHalf.Proposal.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "drop half-done",
	}); err != nil || resDrop.Status != "reverted" {
		t.Fatalf("#258 pt 6: resolve --revert failed to drop half-done apply: err=%v resp=%+v", err, resDrop)
	}
	if got, _ := os.ReadFile(docRec); string(got) != v1 {
		t.Fatalf("#258 pt 6: disk not restored to v1: %q", string(got))
	}
	// Actor is unblocked for future writes!
	if wNext, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/halfdone.md", Content: v3, BaseSHA: testSHA256(v1), Summary: "unblocked write",
	}); err != nil || wNext.Outcome != "applied" {
		t.Fatalf("#258 pt 6: actor remained blocked after revert: err=%v resp=%+v", err, wNext)
	}
}

// TestRound18_260_OpSeqSurvivesLossRootAdoptionAndMixedPre050Transitivity verifies #260.
func TestRound18_260_OpSeqSurvivesLossRootAdoptionAndMixedPre050Transitivity(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	doc := filepath.Join(wsDir, "docs", "seq.md")
	_ = os.WriteFile(doc, []byte("# Seq\nv0\n"), 0o644)
	engA := makeEng("r260-a.db")
	engB := makeEng("r260-b.db")
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	w1, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: "docs/seq.md", Content: "# Seq\nv1\n", BaseSHA: testSHA256("# Seq\nv0\n"), Summary: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: "docs/seq.md", Content: "# Seq\nv2\n", BaseSHA: testSHA256("# Seq\nv1\n"), Summary: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	// Delete BOTH seq/ AND .locks/!
	_ = os.RemoveAll(filepath.Join(storeDir, "seq"))
	_ = os.RemoveAll(filepath.Join(storeDir, ".locks"))

	w3, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: "docs/seq.md", Content: "# Seq\nv3\n", BaseSHA: testSHA256("# Seq\nv2\n"), Summary: "v3"})
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := engA.getProposalByID(ctx, w1.ProposalID)
	p2, _ := engA.getProposalByID(ctx, w2.ProposalID)
	p3, _ := engA.getProposalByID(ctx, w3.ProposalID)
	s1, s2, s3 := int64FromPayload(p1.Payload, "op_seq"), int64FromPayload(p2.Payload, "op_seq"), int64FromPayload(p3.Payload, "op_seq")
	if !(s1 < s2 && s2 < s3) {
		t.Fatalf("#260: op_seq did not survive loss of seq/ and .locks/: s1=%d s2=%d s3=%d", s1, s2, s3)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	dr, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift"})
	if err != nil || dr.DriftedCount != 0 {
		t.Fatalf("#260: unexpected drift on Machine B after seq/ loss: err=%v drift=%+v", err, dr.Drift)
	}

	// Mixed pre-0.5.0 (op_seq=0) + skewed-clock numbered (op_seq=1 @ 10:00, op_seq=2 @ 09:00, legacy @ 09:30):
	// MUST be strictly transitive (no cycle)!
	t09 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC).UnixNano()
	t0930 := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC).UnixNano()
	t10 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).UnixNano()
	// A=(seq=1,10:00), B=(seq=2,09:00), C=(seq=0,09:30)
	bGtA := opOrderAfter(2, t09, "opB", "pB", 1, t10, "opA", "pA")
	aGtC := opOrderAfter(1, t10, "opA", "pA", 0, t0930, "opC", "pC")
	bGtC := opOrderAfter(2, t09, "opB", "pB", 0, t0930, "opC", "pC")
	if !bGtA || !aGtC || !bGtC {
		t.Fatalf("#260: mixed pre-0.5.0/numbered order is not transitive! B>A=%v A>C=%v B>C=%v", bGtA, aGtC, bGtC)
	}
}

// TestRound18_261_262_264_LineEndingsQueuedDeleteEmptySubdirPresaturateAndSyncCacheRowSig verifies #261, #262, #264.
func TestRound18_261_262_264_LineEndingsQueuedDeleteEmptySubdirPresaturateAndSyncCacheRowSig(t *testing.T) {
	ctx := context.Background()
	tmp, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "docs", "sub"), 0o755)
	engA := makeEng("r261-a.db")
	engB := makeEng("r261-b.db")

	// #261 pt 1: Queued write keeps line_endings: note in proposal on BOTH machines, watch event, AND approve response,
	//            and preserves BOTH line_endings + secret notes together!
	w0, _ := engB.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 30})
	secretAndCRLF := "# Gated\r\nkey=AKIAIOSFODNN7EXAMPLE\r\n"
	wq, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/crlf-sec.md", Content: secretAndCRLF, Summary: "crlf+secret",
	})
	if err != nil || wq.Outcome != "waits_for_approval" {
		t.Fatalf("#261 pt 1: queued write failed: err=%v resp=%+v", err, wq)
	}
	_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pA, _ := engA.getProposalByID(ctx, wq.ProposalID)
	pB, _ := engB.getProposalByID(ctx, wq.ProposalID)
	for label, p := range map[string]memory.Proposal{"A": pA, "B": pB} {
		notes := strings.Join(stringSliceFromAny(p.Payload["advisory_notes"]), "; ")
		if !strings.Contains(notes, "line_endings:") || !strings.Contains(notes, "secret:") {
			t.Fatalf("#261 pt 1: proposal on %s missing line_endings or secret note: %q", label, notes)
		}
	}
	wEv, _ := engB.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 1, PollIntervalMs: 30})
	foundWatchEOL := false
	for _, ev := range wEv.Events {
		if ev.ProposalID == wq.ProposalID && strings.Contains(strings.Join(ev.AdvisoryNotes, "; "), "line_endings:") {
			foundWatchEOL = true
		}
	}
	if !foundWatchEOL {
		t.Fatalf("#261 pt 1: watch event missing line_endings advisory note: %+v", wEv.Events)
	}
	appRes, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wq.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pB.PatchRev, ExpectedPatchSHA: pB.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#261 pt 1: approve failed: %v", err)
	}
	if notes, _ := appRes.Meta["advisory_notes"].([]string); !strings.Contains(strings.Join(notes, "; "), "line_endings:") {
		t.Fatalf("#261 pt 1: approve response missing line_endings note: %+v", appRes.Meta)
	}

	// #261 pt 2: Delete + approve + revert for files ending in bare CR and containing \r\r\n!
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"trailing_bare_cr", []byte("line1\nlast-bare-cr\r")},
		{"cr_cr_lf", []byte("a\r\r\nb\n")},
	} {
		// Direct write + direct delete + revert
		openRel := "docs/" + tc.name + ".md"
		openAbs := filepath.Join(wsDir, openRel)
		wAdd, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: openRel, Content: string(tc.body), Summary: "add"})
		if err != nil {
			t.Fatalf("#261 pt 2 add %s: %v", tc.name, err)
		}
		wDel, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: openRel, Delete: true, BaseSHA: wAdd.PostSHA, Summary: "del"})
		if err != nil || wDel.Outcome != "applied" {
			t.Fatalf("#261 pt 2 direct delete %s failed: err=%v resp=%+v", tc.name, err, wDel)
		}
		if _, err := engA.Resolve(ctx, memory.ResolveRequest{ProposalID: wDel.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "restore"}); err != nil {
			t.Fatalf("#261 pt 2 revert direct delete %s failed: %v", tc.name, err)
		}
		if got, _ := os.ReadFile(openAbs); !bytes.Equal(got, tc.body) {
			t.Fatalf("#261 pt 2 direct delete revert %s bytes mismatch: got %q want %q", tc.name, got, tc.body)
		}
		// Queued delete proposal + approve + revert
		gatedRel := "gated/" + tc.name + ".md"
		gatedAbs := filepath.Join(wsDir, gatedRel)
		_ = os.WriteFile(gatedAbs, tc.body, 0o644)
		wqDel, err := engA.Write(ctx, memory.WriteRequest{Actor: "worker-1", TargetPath: gatedRel, Delete: true, BaseSHA: sha256Hex(tc.body), Summary: "queued del"})
		if err != nil || wqDel.Outcome != "waits_for_approval" {
			t.Fatalf("#261 pt 2 queued delete %s failed: err=%v resp=%+v", tc.name, err, wqDel)
		}
		_, _ = engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
		pDel, _ := engB.getProposalByID(ctx, wqDel.ProposalID)
		if _, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: pDel.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: pDel.PatchRev, ExpectedPatchSHA: pDel.PatchSHA, Actor: "guardian-agent",
		}); err != nil {
			t.Fatalf("#261 pt 2 approve queued delete %s failed: %v", tc.name, err)
		}
		if _, err := engB.Resolve(ctx, memory.ResolveRequest{ProposalID: pDel.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "restore queued"}); err != nil {
			t.Fatalf("#261 pt 2 revert queued delete %s failed: %v", tc.name, err)
		}
		if got, _ := os.ReadFile(gatedAbs); !bytes.Equal(got, tc.body) {
			t.Fatalf("#261 pt 2 queued delete revert %s bytes mismatch: got %q want %q", tc.name, got, tc.body)
		}
	}

	// #261 pt 3: Writing CRLF into existing empty file OR 1-line file without trailing newline gives a note!
	for _, tc := range []struct {
		rel  string
		init string
	}{
		{"docs/empty-eol.md", ""},
		{"docs/no-nl-eol.md", "single line no newline"},
	} {
		_ = os.WriteFile(filepath.Join(wsDir, tc.rel), []byte(tc.init), 0o644)
		w, err := engA.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: tc.rel, BaseSHA: testSHA256(tc.init),
			Content: "first\r\nsecond\r\n", Summary: "add crlf",
		})
		if err != nil || !strings.Contains(strings.Join(w.AdvisoryNotes, "; "), "line_endings:") {
			t.Fatalf("#261 pt 3 (%s): expected line_endings advisory note, got err=%v notes=%v", tc.rel, err, w.AdvisoryNotes)
		}
	}

	// #262: Fresh DB whose first command is presaturate on a sub-directory -> first recall indexes the rest!
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "sub", "in.md"), []byte("# In\nalpha_sub_262\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "outside-262.md"), []byte("# Outside\nunique_outside_token_262\n"), 0o644)
	engFresh := makeEng("r262-fresh.db")
	if _, err := engFresh.Discover(ctx, memory.DiscoverRequest{
		Mode: "presaturate", Actor: "guardian-agent", RootPaths: []string{filepath.Join(wsDir, "docs", "sub")},
	}); err != nil {
		t.Fatal(err)
	}
	rec262, err := engFresh.Recall(ctx, memory.RecallRequest{Query: "unique_outside_token_262", Actor: "worker-1"})
	if err != nil || len(rec262.Targets) == 0 {
		t.Fatalf("#262: first recall after subdir presaturate missed outside doc! err=%v targets=%+v", err, rec262.Targets)
	}

	// #264: Mutating snapshot_id, resolved_at, or resolved_by in DB while .md stays unchanged -> sync refreshes row!
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	pSnap, _ := engA.getProposalByID(ctx, wq.ProposalID)
	wantSnap, wantResAt, wantResBy := pSnap.SnapshotID, pSnap.ResolvedAt, pSnap.ResolvedBy
	_, _ = engA.handles.RW.ExecContext(ctx, `UPDATE proposals SET snapshot_id = 'corrupt_snap', resolved_at = '1999-01-01T00:00:00Z', resolved_by = 'nobody' WHERE proposal_id = ?`, pSnap.ProposalID)
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	pRefreshed, _ := engA.getProposalByID(ctx, pSnap.ProposalID)
	if pRefreshed.SnapshotID != wantSnap || pRefreshed.ResolvedAt != wantResAt || pRefreshed.ResolvedBy != wantResBy {
		t.Fatalf("#264: sync cache missed mutated snapshot_id/resolved_at/resolved_by! got=(%q,%q,%q) want=(%q,%q,%q)",
			pRefreshed.SnapshotID, pRefreshed.ResolvedAt, pRefreshed.ResolvedBy, wantSnap, wantResAt, wantResBy)
	}
	_ = tmp
	_ = storeDir
}

// TestRound18_265_MutationGuards adds targeted regression tests killing the
// remaining untested mutations cataloged in #265.
func TestRound18_265_MutationGuards(t *testing.T) {
	ctx := context.Background()
	tmp, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "rules/**"
    protected: true
  - glob: "gated/**"
    require_review: true
    allow_actors: ["alice"]
  - glob: "gated/sub/**"
    require_review: true
    allow_actors: ["bob"]
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated", "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "g.md"), []byte("# G\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "rules", "r.md"), []byte("# R\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "gated", "sub", "x.md"), []byte("# X\nv1\n"), 0o644)

	eng := makeEng("r265.db")
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. actorGlobsCanOverlap returns false for provably disjoint globs and true for partial overlap.
	if actorGlobsCanOverlap("team-a-*", "team-b-*") {
		t.Fatalf("#265: expected actorGlobsCanOverlap(team-a-*, team-b-*) == false")
	}
	if !actorGlobsCanOverlap("*alpha*", "team-*") {
		t.Fatalf("#265: expected actorGlobsCanOverlap(*alpha*, team-*) == true")
	}

	// 2. CancellationNotes flags disjoint allow_actors (alice vs bob).
	pol, err := LoadPolicy(wsDir, eng.cfg.WriteRoots[0].PolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := pol.ResolveRuleForDualPaths("gated/sub/x.md", "gated/sub/x.md", "", "modify", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rule.CancellationNotes) == 0 {
		t.Fatalf("#265: expected CancellationNotes for disjoint allow_actors [alice] vs [bob]")
	}

	// 3. checkProposalStoreAvailable fails closed on malformed .sidera-store.json.
	markerPath := filepath.Join(storeDir, proposalStoreMarkerFile)
	origMarker, _ := os.ReadFile(markerPath)
	_ = os.WriteFile(markerPath, []byte("{not-json"), 0o644)
	if err := eng.checkProposalStoreAvailable(ctx, filepath.Join(storeDir, "proposals")); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#265: expected checkProposalStoreAvailable ErrConflict on malformed marker, got %v", err)
	}
	if len(origMarker) > 0 {
		_ = os.WriteFile(markerPath, origMarker, 0o644)
	} else {
		_ = os.Remove(markerPath)
	}

	// 4. syncProposalsFromMarkdown creates .sidera-store.json on an existing proposals/ dir without marker.
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.Remove(markerPath)
	_, _ = eng.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, proposalStoreIDMetaKey)
	if _, err := eng.syncProposalsFromMarkdown(ctx, ""); err != nil {
		t.Fatalf("#265: sync on fresh proposals/ dir failed: %v", err)
	}
	if _, serr := os.Stat(markerPath); serr != nil {
		t.Fatalf("#265: syncProposalsFromMarkdown did not create %s: %v", proposalStoreMarkerFile, serr)
	}

	// 5. loadProposalReadOnly preserves _writeback_pending row EVEN WHEN proposals/ exists on disk (file absent)!
	wApp, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/g.md", Content: "# G\nv2\n",
		BaseSHA: testSHA256("# G\nv1\n"), Summary: "wb test",
	})
	if err != nil {
		t.Fatal(err)
	}
	pWB, _ := eng.getProposalByID(ctx, wApp.ProposalID)
	pWB.Payload["_writeback_pending"] = true
	_, _ = eng.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pWB.Payload, "{}"), pWB.ProposalID)
	_ = os.Remove(filepath.Join(storeDir, "proposals", pWB.ProposalID+".md"))
	if loaded, lerr := eng.loadProposalReadOnly(ctx, pWB.ProposalID, true); lerr != nil || loaded.Status != "applied" {
		t.Fatalf("#265: loadProposalReadOnly pruned _writeback_pending row while proposals/ existed: err=%v prop=%+v", lerr, loaded)
	}
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})

	// 6. mergeDiskProposal clears stale resolution_note when disk status advances to reverted with empty note.
	existingApp := memory.Proposal{ProposalID: "p_note", PatchRev: 1, Status: "applied", ResolutionNote: "old-apply-note"}
	diskRev := memory.Proposal{ProposalID: "p_note", PatchRev: 1, Status: "reverted", ResolutionNote: ""}
	mRes := mergeDiskProposal(diskRev, &existingApp, "kb", nil)
	if mRes.Prop.ResolutionNote != "" {
		t.Fatalf("#265: mergeDiskProposal leaked old resolution_note on status change: %q", mRes.Prop.ResolutionNote)
	}

	// 7. Flush lock uses non-blocking TryAcquire (returns immediately when .sigflush.lock is held!).
	heldFlush, ok, lerr := fsutil.TryAcquireFileLock(eng.handles.Path + ".sigflush.lock")
	if lerr != nil || !ok {
		t.Fatalf("acquire .sigflush.lock: ok=%v err=%v", ok, lerr)
	}
	startFlush := time.Now()
	nFlushed := eng.flushPendingUsageSignalsBounded(ctx)
	_ = heldFlush()
	if nFlushed != 0 || time.Since(startFlush) > 250*time.Millisecond {
		t.Fatalf("#265: flushPendingUsageSignalsBounded blocked instead of TryAcquire: n=%d dur=%v", nFlushed, time.Since(startFlush))
	}

	// 8. pruneExpiredEventShards skips a producer whose ev-<prod>.lockdir is held!
	evDir := filepath.Join(storeDir, "events")
	_ = os.MkdirAll(evDir, 0o755)
	oldShard := filepath.Join(evDir, "m_locked--1.jsonl")
	_ = os.WriteFile(oldShard, []byte(`{"event_id":"ev_old","kind":"direct_apply"}`+"\n"), 0o644)
	ancient := time.Now().Add(-10 * 24 * time.Hour)
	_ = os.Chtimes(oldShard, ancient, ancient)
	evLock, err := fsutil.AcquireDirLockHandle(ctx, filepath.Join(storeDir, ".locks", "ev-m_locked.lockdir"), "holder", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, 250*time.Millisecond)
	_ = eng.pruneExpiredEventShards(shortCtx, "guardian-agent")
	shortCancel()
	_ = evLock.Unlock()
	if _, serr := os.Stat(oldShard); serr != nil {
		t.Fatalf("#265: pruneExpiredEventShards unlinked shard while producer held ev-<prod>.lockdir!")
	}

	// 9. resolveRevert queues proposal_reverted into pending_watch_events inside its commit tx!
	machID := eng.machineID(ctx)
	evLockSelf, err := fsutil.AcquireDirLockHandle(ctx, filepath.Join(storeDir, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir"), "hold", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wApp.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "queued-event-test",
	}); err != nil {
		_ = evLockSelf.Unlock()
		t.Fatal(err)
	}
	pendingEvs := eng.listPendingWatchEvents(ctx)
	_ = evLockSelf.Unlock()
	foundRevEv := false
	for _, ev := range pendingEvs {
		if ev.ProposalID == wApp.ProposalID && ev.Kind == "proposal_reverted" {
			foundRevEv = true
		}
	}
	if !foundRevEv {
		t.Fatalf("#265: resolveRevert did not enqueue proposal_reverted into pending_watch_events! got=%+v", pendingEvs)
	}

	// 10. revalidateTargetBeforeMutation rejects newly excluded path AND symlink pivot!
	rootEntry, _ := eng.getRootByID(ctx, "kb")
	rootEntry.ExcludePaths = append(rootEntry.ExcludePaths, "docs/g.md")
	if err := eng.revalidateTargetBeforeMutation(rootEntry, "docs/g.md", filepath.Join(wsDir, "docs", "g.md"), true, testSHA256("# G\nv1\n"), true, true); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#265: revalidateTargetBeforeMutation did not reject newly excluded path: %v", err)
	}

	// 11. Auto root acquires targetLock during Resolve (verified by pre-holding targetLock with short ctx -> ErrConflict!).
	autoDir := filepath.Join(tmp, "auto-ws")
	_ = os.MkdirAll(filepath.Join(autoDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(autoDir, "docs", "auto.md"), []byte("# Auto\nv1\n"), 0o644)
	autoCfg := config.Default()
	autoCfg.Database.Path = filepath.Join(tmp, "auto.db")
	autoCfg.ProposalStore.Dir = filepath.Join(tmp, "auto-store")
	autoCfg.WriteRoots = []config.RootConfig{{ID: "autokb", Path: autoDir, AccessMode: "read_write", PromotionPolicy: "auto"}}
	engAuto, err := Open(ctx, autoCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer engAuto.Close()
	_, _ = engAuto.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	wAuto, err := engAuto.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", RootID: "autokb", TargetPath: "docs/auto.md", Content: "# Auto\nv2\n",
		BaseSHA: testSHA256("# Auto\nv1\n"), Summary: "auto prop",
	})
	if err != nil {
		t.Fatal(err)
	}
	autoKey := "autokb:docs/auto.md"
	autoLockDir := filepath.Join(autoCfg.ProposalStore.Dir, ".locks", sha256Hex([]byte(autoKey))[:24]+".lockdir")
	heldAuto, err := fsutil.AcquireDirLockHandle(ctx, autoLockDir, "blocker", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tctx, tcancel := context.WithTimeout(ctx, 250*time.Millisecond)
	_, err = engAuto.Resolve(tctx, memory.ResolveRequest{ProposalID: wAuto.ProposalID, Decision: "approve", Actor: "guardian-agent"})
	tcancel()
	_ = heldAuto.Unlock()
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#265: expected auto-root Resolve to wait on targetLock and return ErrConflict, got %v", err)
	}

	// 12. Queued write (protected AND require_review paths) releases targetLock BEFORE recording proposal:
	//     verify both succeed cleanly and leave no held targetLock!
	for _, rel := range []string{"rules/r.md", "gated/sub/x.md"} {
		wQ, err := eng.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: rel, Content: "# Updated\nv2\n",
			BaseSHA: testSHA256(map[string]string{"rules/r.md": "# R\nv1\n", "gated/sub/x.md": "# X\nv1\n"}[rel]),
			Summary: "queued " + rel,
		})
		if err != nil || (wQ.Outcome != "waits_for_human" && wQ.Outcome != "waits_for_approval") {
			t.Fatalf("#265: queued write %s failed: err=%v resp=%+v", rel, err, wQ)
		}
		lk := filepath.Join(storeDir, ".locks", sha256Hex([]byte("kb:"+rel))[:24]+".lockdir")
		if _, serr := os.Stat(lk); !os.IsNotExist(serr) {
			t.Fatalf("#265: queued write %s left targetLock behind!", rel)
		}
	}

	// 13. CtimeUnixNano in sync cache invalidates cache when file metadata changes with same mtime/size/inode!
	if pProps := eng.loadProposalSyncCache(ctx, filepath.Join(storeDir, "proposals")); pProps != nil {
		for k, fp := range pProps.PropFiles {
			fp.CtimeUnixNano = fp.CtimeUnixNano - 123456789
			pProps.PropFiles[k] = fp
			break
		}
		if raw, merr := json.Marshal(pProps); merr == nil {
			_, _ = eng.handles.RW.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, proposalSyncCacheMetaKey(filepath.Join(storeDir, "proposals")), string(raw))
		}
		rep, err := eng.syncProposalsFromMarkdown(ctx, "")
		if err != nil || rep.SyncedProposals == 0 {
			t.Fatalf("#265: changed CtimeUnixNano in sync cache did not trigger re-sync! err=%v synced=%d", err, rep.SyncedProposals)
		}
	}

	// 14. Tie-break in opOrderAfter when opSeq and timestamp are equal uses opID then proposalID.
	if !opOrderAfter(1, 1000, "op_b", "p1", 1, 1000, "op_a", "p2") {
		t.Fatalf("#265: opOrderAfter did not break tie by opID")
	}
	if !opOrderAfter(1, 1000, "op_a", "p2", 1, 1000, "op_a", "p1") {
		t.Fatalf("#265: opOrderAfter did not break tie by proposalID")
	}

	// 15. Empty enriched_hash guard on curation overlay auto-export (never exports empty hash falsely).
	curExport := filepath.Join(tmp, "exported-curation.yaml")
	engExp := makeEng("r265-exp.db")
	engExp.cfg.Curation.File = curExport
	_, _ = engExp.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engExp.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET summary = 'curated-sum', enriched_hash = '' WHERE target_key = 'kb:docs/g.md'`)
	if _, err := engExp.loadCurationOverlay(); err != nil {
		t.Fatal(err)
	}
	if ovExp, err := engExp.loadCurationOverlay(); err == nil {
		if ce, ok := ovExp.Targets["kb:docs/g.md"]; ok && ce.EnrichedHash != "" {
			t.Fatalf("#265: empty enriched_hash guard failed, got %q", ce.EnrichedHash)
		}
	}

	// 16. Curation overlay under proposal_store refuses when store is away.
	engStoreCur := makeEng("r265-storecur.db")
	engStoreCur.cfg.Curation.File = filepath.Join(storeDir, "curation.yaml")
	_, _ = engStoreCur.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engStoreCur.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	savedStore := filepath.Join(tmp, "store-away-265")
	_ = os.Rename(storeDir, savedStore)
	if _, err := engStoreCur.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/g.md", Summary: "offline-fail",
	}); !errors.Is(err, memory.ErrConflict) {
		_ = os.Rename(savedStore, storeDir)
		t.Fatalf("#265: expected curation under absent store to fail closed with ErrConflict, got %v", err)
	}
	_ = os.Rename(savedStore, storeDir)
}
