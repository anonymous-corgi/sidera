package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// TestArchRereview_P1_1_DirectApplyPreMutationRevalidation verifies that direct
// apply shares the final destination and base-state revalidation immediately
// before mutating disk, refusing both (a) a concurrent external edit to an
// existing file and (b) an intervening file creation at a previously absent
// path without overwriting external bytes or leaking snapshot mirrors.
func TestArchRereview_P1_1_DirectApplyPreMutationRevalidation(t *testing.T) {
	ctx := context.Background()

	newEnv := func(t *testing.T) (*CoreEngine, string, string) {
		t.Helper()
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, "local.db")
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng, wsDir, storeDir
	}

	t.Run("concurrent_external_edit_existing_file", func(t *testing.T) {
		eng, wsDir, storeDir := newEnv(t)
		docPath := filepath.Join(wsDir, "docs", "note.md")
		v1 := "# Note\nv1\n"
		vExternal := "# Note\nexternal-v2\n"
		if err := os.WriteFile(docPath, []byte(v1), 0o644); err != nil {
			t.Fatal(err)
		}

		// Simulate an external editor overwriting docPath between Write's
		// initial read and directApplyWrite's disk mutation.
		eng.testHookBeforeDirectApplyWrite = func() {
			_ = os.WriteFile(docPath, []byte(vExternal), 0o644)
		}

		resp, err := eng.Write(ctx, memory.WriteRequest{
			RootID:     "ws",
			TargetPath: "docs/note.md",
			BaseSHA:    testSHA256(v1),
			Content:    "# Note\nsidera-v2\n",
			Summary:    "update note",
			Actor:      "worker-1",
		})
		if err == nil || !errors.Is(err, memory.ErrConflict) || !errors.Is(err, ErrNeedsRebase) {
			t.Fatalf("expected ErrConflict/ErrNeedsRebase when file changed after initial read, got resp=%+v err=%v", resp, err)
		}
		if resp.Outcome != "refused" {
			t.Fatalf("expected outcome=refused, got %+v", resp)
		}

		// External edit MUST remain intact on disk!
		got, rerr := os.ReadFile(docPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if string(got) != vExternal {
			t.Fatalf("external edit was clobbered! want %q, got %q", vExternal, string(got))
		}

		// Snapshot mirror must have been cleaned up.
		if snaps, _ := os.ReadDir(filepath.Join(storeDir, "snapshots")); len(snaps) != 0 {
			t.Fatalf("expected snapshot mirror cleaned up after conflict, found %d file(s)", len(snaps))
		}
	})

	t.Run("intervening_creation_at_absent_path", func(t *testing.T) {
		eng, wsDir, storeDir := newEnv(t)
		docPath := filepath.Join(wsDir, "docs", "new.md")
		vExternal := "# Created Externally\nkeep-me\n"

		eng.testHookBeforeDirectApplyWrite = func() {
			_ = os.WriteFile(docPath, []byte(vExternal), 0o644)
		}

		resp, err := eng.Write(ctx, memory.WriteRequest{
			RootID:     "ws",
			TargetPath: "docs/new.md",
			Content:    "# Created By Sidera\n",
			Summary:    "add new note",
			Actor:      "worker-1",
		})
		if err == nil || !errors.Is(err, memory.ErrConflict) || !errors.Is(err, ErrNeedsRebase) {
			t.Fatalf("expected ErrConflict/ErrNeedsRebase on intervening creation, got resp=%+v err=%v", resp, err)
		}
		if resp.Outcome != "refused" {
			t.Fatalf("expected outcome=refused, got %+v", resp)
		}

		got, rerr := os.ReadFile(docPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if string(got) != vExternal {
			t.Fatalf("intervening created file was clobbered! want %q, got %q", vExternal, string(got))
		}
		if snaps, _ := os.ReadDir(filepath.Join(storeDir, "snapshots")); len(snaps) != 0 {
			t.Fatalf("expected snapshot mirror cleaned up after conflict, found %d file(s)", len(snaps))
		}
	})
}

// TestArchRereview_P1_2_WriteLockNoSelfDeadlockAndSharedOrder verifies:
// (a) SQLite-only review-gated and guardian_live_apply=false live writes (ADD
// and in-place SUPERSEDE) never self-deadlock on the DB .lock file, and
// (b) concurrent Write (queuing/revising) and Resolve (approving/rejecting) on
// the same shared target terminate cleanly without lock-order deadlock.
func TestArchRereview_P1_2_WriteLockNoSelfDeadlockAndSharedOrder(t *testing.T) {
	t.Run("sqlite_only_review_gated_and_shadow_no_self_deadlock", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			liveApply bool
		}{
			{"review_gated_live_apply_true", true},
			{"default_shadow_live_apply_false", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				tmp := t.TempDir()
				wsDir := filepath.Join(tmp, "ws")
				_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
				_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`), 0o644)
				orig := "# Gated\nv1\n"
				_ = os.WriteFile(filepath.Join(wsDir, "gated", "doc.md"), []byte(orig), 0o644)

				cfg := config.Default()
				cfg.Database.Path = filepath.Join(tmp, "sqlite-only.db")
				cfg.ProposalStore.Dir = "" // SQLite-only!
				cfg.Governance.HumanActors = []string{"alice-op"}
				cfg.Lifecycle.GuardianLiveApply = tc.liveApply
				cfg.WriteRoots = []config.RootConfig{{
					ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
					PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				}}

				eng, err := Open(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()

				// Preview succeeds.
				dry, err := eng.Write(ctx, memory.WriteRequest{
					RootID: "ws", TargetPath: "gated/doc.md", BaseSHA: testSHA256(orig),
					Content: "# Gated\nv2\n", Summary: "queue v2", Actor: "worker-1", DryRun: true,
				})
				if err != nil || dry.Outcome != "waits_for_approval" {
					t.Fatalf("dry-run write failed: resp=%+v err=%v", dry, err)
				}

				// Live write (ADD) must NOT self-deadlock!
				live1, err := eng.Write(ctx, memory.WriteRequest{
					RootID: "ws", TargetPath: "gated/doc.md", BaseSHA: testSHA256(orig),
					Content: "# Gated\nv2\n", Summary: "queue v2", Actor: "worker-1",
				})
				if err != nil || live1.Outcome != "waits_for_approval" || live1.ProposalID == "" {
					t.Fatalf("live ADD write failed: resp=%+v err=%v", live1, err)
				}

				// Second live write by same actor (SUPERSEDE) must ALSO not self-deadlock!
				live2, err := eng.Write(ctx, memory.WriteRequest{
					RootID: "ws", TargetPath: "gated/doc.md", BaseSHA: testSHA256(orig),
					Content: "# Gated\nv3\n", Summary: "revise to v3", Actor: "worker-1",
				})
				if err != nil || live2.Outcome != "waits_for_approval" || live2.ProposalID != live1.ProposalID {
					t.Fatalf("live SUPERSEDE write failed: resp=%+v err=%v", live2, err)
				}
			})
		}
	})

	t.Run("shared_store_concurrent_write_and_resolve_no_abba_deadlock", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`), 0o644)
		docPath := filepath.Join(wsDir, "gated", "shared.md")
		orig := "# Shared\nv0\n"
		_ = os.WriteFile(docPath, []byte(orig), 0o644)

		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, "shared-order.db")
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()

		// Hammer concurrent Write (queue/revise) and Resolve (apply/reject) on the
		// exact same target from one engine sharing DB .lock and target .lockdir.
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			for i := 1; i <= 15; i++ {
				cur, rerr := os.ReadFile(docPath)
				if rerr != nil {
					continue
				}
				_, _ = eng.Write(ctx, memory.WriteRequest{
					RootID:     "ws",
					TargetPath: "gated/shared.md",
					BaseSHA:    testSHA256(string(cur)),
					Content:    fmt.Sprintf("# Shared\nv%d\n", i),
					Summary:    fmt.Sprintf("propose v%d", i),
					Actor:      "worker-1",
				})
			}
		}()

		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				cat, cerr := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals", Status: "pending"})
				if cerr != nil {
					continue
				}
				for _, p := range cat.Proposals {
					_, _ = eng.Resolve(ctx, memory.ResolveRequest{
						ProposalID:       p.ProposalID,
						Decision:         "approve",
						ApplyWrite:       true,
						ExpectedPatchRev: p.PatchRev,
						ExpectedPatchSHA: p.PatchSHA,
						Actor:            "guardian-agent",
					})
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("concurrent Write and Resolve deadlocked until timeout: %v", ctx.Err())
		}
	})
}

// TestArchRereview_P2_1_BytePreservationAndNewlineOnlyEdits verifies the unified
// byte-preservation contract across direct apply, reviewed apply, and Markdown
// proposal store sync:
//   - New CRLF files are refused up front (never producing a post_sha mismatch).
//   - Existing CRLF files edited with CRLF preserve CRLF byte-for-byte with
//     matching post_sha through both direct and Markdown-synced reviewed apply.
//   - Trailing-newline-only additions and removals round-trip cleanly on both
//     LF and CRLF files through Write -> Markdown sync -> Resolve.
func TestArchRereview_P2_1_BytePreservationAndNewlineOnlyEdits(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "open"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`), 0o644)

	makeEng := func(dbName string) *CoreEngine {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng
	}

	engWriter := makeEng("writer.db")
	engReviewer := makeEng("reviewer.db")

	// 1. Brand-new CRLF file (#250 Decision 9): allowed cleanly via exact-byte
	//    content_b64 with an advisory note, agreeing on exact CRLF bytes & post_sha
	//    across Markdown sync -> Resolve on a second host.
	newCRLFContent := "# New\r\nline1\r\n"
	respCRLFAdd, err := engWriter.Write(ctx, memory.WriteRequest{
		RootID:     "ws",
		TargetPath: "gated/new-crlf.md",
		Content:    newCRLFContent,
		Summary:    "add crlf doc",
		Actor:      "worker-1",
	})
	if err != nil || respCRLFAdd.Outcome != "waits_for_approval" || len(respCRLFAdd.AdvisoryNotes) == 0 {
		t.Fatalf("expected brand-new CRLF file to queue cleanly with advisory_notes, got resp=%+v err=%v", respCRLFAdd, err)
	}
	if _, err := engReviewer.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	propNewCRLF, err := engReviewer.getProposalByID(ctx, respCRLFAdd.ProposalID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engReviewer.Resolve(ctx, memory.ResolveRequest{
		ProposalID: respCRLFAdd.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: propNewCRLF.PatchRev, ExpectedPatchSHA: propNewCRLF.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatalf("resolve new CRLF file failed: %v", err)
	}
	diskNewCRLF, _ := os.ReadFile(filepath.Join(wsDir, "gated", "new-crlf.md"))
	if string(diskNewCRLF) != newCRLFContent || testSHA256(string(diskNewCRLF)) != respCRLFAdd.PostSHA {
		t.Fatalf("new CRLF bytes/hash mismatch: disk=%q sha=%s want=%q sha=%s", string(diskNewCRLF), testSHA256(string(diskNewCRLF)), newCRLFContent, respCRLFAdd.PostSHA)
	}

	// 2. Existing CRLF file edited with CRLF content MUST agree on exact bytes &
	//    post_sha across Markdown sync -> Resolve on a second host.
	crlfPath := filepath.Join(wsDir, "gated", "existing-crlf.md")
	crlfOrig := "# Doc\r\nline1\r\n"
	crlfNew := "# Doc\r\nline2\r\n"
	_ = os.WriteFile(crlfPath, []byte(crlfOrig), 0o644)

	wCRLF, err := engWriter.Write(ctx, memory.WriteRequest{
		RootID:     "ws",
		TargetPath: "gated/existing-crlf.md",
		BaseSHA:    testSHA256(crlfOrig),
		Content:    crlfNew,
		Summary:    "edit crlf doc",
		Actor:      "worker-1",
	})
	if err != nil || wCRLF.Outcome != "waits_for_approval" {
		t.Fatalf("expected CRLF modify to queue cleanly, got resp=%+v err=%v", wCRLF, err)
	}
	if _, err := engReviewer.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	propCRLF, err := engReviewer.getProposalByID(ctx, wCRLF.ProposalID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engReviewer.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wCRLF.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: propCRLF.PatchRev, ExpectedPatchSHA: propCRLF.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatalf("resolve CRLF modify failed: %v", err)
	}
	diskCRLF, _ := os.ReadFile(crlfPath)
	if string(diskCRLF) != crlfNew || testSHA256(string(diskCRLF)) != wCRLF.PostSHA {
		t.Fatalf("CRLF bytes/hash mismatch: disk=%q sha=%s want=%q sha=%s", string(diskCRLF), testSHA256(string(diskCRLF)), crlfNew, wCRLF.PostSHA)
	}

	// 3. Trailing-newline-only edits (add trailing NL and remove trailing NL) on
	//    both LF and CRLF files MUST round-trip cleanly through Write -> Markdown
	//    sync -> Resolve with exact post_sha agreement!
	for _, tc := range []struct {
		name string
		rel  string
		from string
		to   string
	}{
		{"lf_add_trailing_nl", "gated/lf-add-nl.md", "alpha\nbeta", "alpha\nbeta\n"},
		{"lf_remove_trailing_nl", "gated/lf-rm-nl.md", "alpha\nbeta\n", "alpha\nbeta"},
		{"lf_single_line_add_nl", "gated/lf-single.md", "only", "only\n"},
		{"crlf_remove_trailing_nl", "gated/crlf-rm-nl.md", "alpha\r\nbeta\r\n", "alpha\r\nbeta"},
		{"crlf_add_trailing_nl", "gated/crlf-add-nl.md", "alpha\r\nbeta", "alpha\r\nbeta\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := filepath.Join(wsDir, filepath.FromSlash(tc.rel))
			_ = os.WriteFile(full, []byte(tc.from), 0o644)

			wr, err := engWriter.Write(ctx, memory.WriteRequest{
				RootID:     "ws",
				TargetPath: tc.rel,
				BaseSHA:    testSHA256(tc.from),
				Content:    tc.to,
				Summary:    "trailing newline edit " + tc.name,
				Actor:      "worker-1",
			})
			if err != nil || wr.Outcome != "waits_for_approval" {
				t.Fatalf("Write(%s) failed: resp=%+v err=%v", tc.name, wr, err)
			}
			if _, err := engReviewer.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
				t.Fatal(err)
			}
			p, err := engReviewer.getProposalByID(ctx, wr.ProposalID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engReviewer.Resolve(ctx, memory.ResolveRequest{
				ProposalID: wr.ProposalID, Decision: "approve", ApplyWrite: true,
				ExpectedPatchRev: p.PatchRev, ExpectedPatchSHA: p.PatchSHA, Actor: "guardian-agent",
			}); err != nil {
				t.Fatalf("Resolve(%s) failed: %v", tc.name, err)
			}
			got, _ := os.ReadFile(full)
			if string(got) != tc.to || testSHA256(string(got)) != wr.PostSHA {
				t.Fatalf("byte/sha mismatch for %s: got=%q sha=%s want=%q sha=%s",
					tc.name, string(got), testSHA256(string(got)), tc.to, wr.PostSHA)
			}
		})
	}
}

// TestArchRereview_P2_2_WatchVectorCursorClockSkewAndRotation verifies that the
// per-producer vector cursor:
//   - delivers events published by a second machine whose clock is 2s behind
//     the first producer (never missing late-visible events),
//   - resumes cleanly across rotated shards with limit=1 pagination without
//     drops or duplicates, and
//   - signals RetentionGap=true when older shards are pruned past the cursor.
func TestArchRereview_P2_2_WatchVectorCursorClockSkewAndRotation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

	openHost := func(dbName string) *CoreEngine {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng
	}

	engA := openHost("hostA.db")
	engB := openHost("hostB.db")
	engWatch := openHost("watcher.db")

	baseTime := time.Date(2026, 12, 8, 12, 0, 10, 0, time.UTC)
	engA.nowFn = func() time.Time { return baseTime }
	// Producer B's clock is 2 seconds BEHIND Producer A!
	engB.nowFn = func() time.Time { return baseTime.Add(-2 * time.Second) }

	// Step 1: Producer A publishes event 1.
	if _, err := engA.Write(ctx, memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/from-a.md", Content: "# From A\nhello\n",
		Summary: "write from A", Actor: "worker-a",
	}); err != nil {
		t.Fatal(err)
	}

	// Consumer reads from "0" -> sees A's event and receives v2 vector cursor.
	w1, err := engWatch.Watch(ctx, memory.WatchRequest{
		Cursor: "0", TimeoutSeconds: 2, PollIntervalMs: 50,
	})
	if err != nil || w1.Status != "events" || len(w1.Events) != 1 || w1.Events[0].Actor != "worker-a" {
		t.Fatalf("expected 1 event from worker-a, got resp=%+v err=%v", w1, err)
	}
	if !strings.HasPrefix(w1.NextCursor, "v2:") {
		t.Fatalf("expected v2: vector cursor, got %q", w1.NextCursor)
	}

	// Step 2: Producer B (clock 2s behind A!) publishes event 2 AFTER consumer got w1.NextCursor.
	if _, err := engB.Write(ctx, memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/from-b.md", Content: "# From B\nhello\n",
		Summary: "write from B", Actor: "worker-b",
	}); err != nil {
		t.Fatal(err)
	}

	// Resuming from w1.NextCursor MUST immediately deliver B's event (NOT time out)!
	w2, err := engWatch.Watch(ctx, memory.WatchRequest{
		Cursor: w1.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50,
	})
	if err != nil || w2.TimedOut || w2.Status != "events" || len(w2.Events) != 1 || w2.Events[0].Actor != "worker-b" {
		t.Fatalf("clock-skewed late event from B was missed! got resp=%+v err=%v", w2, err)
	}

	// Step 3: Shard rotation & resume with limit=1 pagination.
	origRotate := eventFileRotateBytes
	eventFileRotateBytes = 80 // force rotation after every single event line
	defer func() { eventFileRotateBytes = origRotate }()

	cursor := w2.NextCursor
	for i := 1; i <= 3; i++ {
		engA.nowFn = func() time.Time { return baseTime.Add(time.Duration(i) * time.Second) }
		if _, err := engA.Write(ctx, memory.WriteRequest{
			RootID: "ws", TargetPath: fmt.Sprintf("docs/rot-%d.md", i),
			Content: fmt.Sprintf("# Rot %d\n", i), Summary: fmt.Sprintf("rot %d", i), Actor: "worker-a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Verify multiple shard slots exist on disk for host A.
	evDir := filepath.Join(storeDir, "events")
	shardsA, _ := listWatchShardsByProducer(evDir)
	machA := sanitizeFilePart(engA.machineID(ctx))
	if len(shardsA[machA]) < 3 {
		t.Fatalf("expected >=3 rotated event shards for %s, got %d", machA, len(shardsA[machA]))
	}

	// Drain all 3 events with Limit=1 across rotated shards: zero drops, zero dupes!
	var seen []string
	for i := 0; i < 3; i++ {
		wr, werr := engWatch.Watch(ctx, memory.WatchRequest{
			Cursor: cursor, Limit: 1, TimeoutSeconds: 2, PollIntervalMs: 50,
		})
		if werr != nil || len(wr.Events) != 1 {
			t.Fatalf("rotated drain step %d failed: resp=%+v err=%v", i, wr, werr)
		}
		seen = append(seen, wr.Events[0].Summary)
		cursor = wr.NextCursor
	}
	if strings.Join(seen, ",") != "rot 1,rot 2,rot 3" {
		t.Fatalf("expected exact order [rot 1, rot 2, rot 3], got %v", seen)
	}

	// Step 4: Retention window expiry (remove earliest slot while a stale cursor
	// still points to slot 1 -> Watch MUST report RetentionGap=true).
	oldestSlotPath := shardsA[machA][0].path
	if err := os.Remove(oldestSlotPath); err != nil {
		t.Fatal(err)
	}
	gapResp, err := engWatch.Watch(ctx, memory.WatchRequest{
		Cursor: w1.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50,
	})
	if err != nil || !gapResp.RetentionGap {
		t.Fatalf("expected RetentionGap=true when cursor slot was rotated out, got resp=%+v err=%v", gapResp, err)
	}
}

// TestArchRereview_P2_3_UnmountedStoreEmptyLocalIndexAdoption verifies that a
// host with zero locally cached proposals NEVER acknowledges a pending root
// adoption against an empty unmounted mountpoint directory, and that remounting
// the real store + syncing rewrites remote snapshots/proposals so a fresh DB
// can preview and execute rollback cleanly.
func TestArchRereview_P2_3_UnmountedStoreEmptyLocalIndexAdoption(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	realStore := filepath.Join(tmp, "real-store")
	mountPoint := filepath.Join(tmp, "store-mount")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(mountPoint, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

	orig := "# Doc\nv1\n"
	docPath := filepath.Join(wsDir, "docs", "runbook.md")
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

	// 1. Writer Host A (using runtime root ID "rt-ws") writes & applies a
	//    proposal into the mounted shared store.
	cfgA := config.Default()
	cfgA.Database.Path = filepath.Join(tmp, "hostA.db")
	cfgA.ProposalStore.Dir = mountPoint
	cfgA.Governance.HumanActors = []string{"alice-op"}
	cfgA.Lifecycle.GuardianLiveApply = true
	engA, err := Open(ctx, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root", Actor: "guardian-agent",
		Root: &memory.RootSpec{
			RootID: "rt-ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		},
	}); err != nil {
		t.Fatal(err)
	}
	wA, err := engA.Write(ctx, memory.WriteRequest{
		RootID: "rt-ws", TargetPath: "docs/runbook.md", BaseSHA: testSHA256(orig),
		Content: "# Doc\nv2\n", Summary: "remote applied change", Actor: "worker-a",
	})
	if err != nil || wA.Outcome != "applied" {
		t.Fatalf("Host A direct apply failed: resp=%+v err=%v", wA, err)
	}
	_ = engA.Close()

	// Verify store marker was written on the real store.
	if _, ok, merr := readProposalStoreMarker(mountPoint); merr != nil || !ok {
		t.Fatalf("expected .sidera-store.json marker on initialized store, ok=%v err=%v", ok, merr)
	}

	// 2. Host B starts with "rt-ws" registered and ZERO locally synced proposals.
	cfgB1 := config.Default()
	cfgB1.Database.Path = filepath.Join(tmp, "hostB.db")
	cfgB1.ProposalStore.Dir = mountPoint
	cfgB1.Governance.HumanActors = []string{"alice-op"}
	engB1, err := Open(ctx, cfgB1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engB1.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root", Actor: "guardian-agent",
		Root: &memory.RootSpec{
			RootID: "rt-ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = engB1.Close()

	// 3. Unmount the shared store, leaving an EMPTY directory at mountPoint!
	if err := os.Rename(mountPoint, realStore); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		t.Fatal(err)
	}

	// 4. Host B adopts "rt-ws" -> "canonical-ws" while mountPoint is empty!
	//    Host B has ZERO local proposals, yet MUST NOT acknowledge the adoption.
	cfgB2 := config.Default()
	cfgB2.Database.Path = filepath.Join(tmp, "hostB.db")
	cfgB2.ProposalStore.Dir = mountPoint
	cfgB2.Governance.HumanActors = []string{"alice-op"}
	cfgB2.Lifecycle.GuardianLiveApply = true
	cfgB2.WriteRoots = []config.RootConfig{{
		ID: "canonical-ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
		PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	engB2, err := Open(ctx, cfgB2)
	if err != nil {
		t.Fatalf("Host B open during empty mountpoint failed: %v", err)
	}
	if pending := engB2.listPendingRootAdoptions(ctx); len(pending) != 1 || pending[0].OldID != "rt-ws" || pending[0].NewID != "canonical-ws" {
		t.Fatalf("Arch P2 #3: host with empty local proposal index prematurely acknowledged adoption against unmounted store! pending=%+v", pending)
	}

	// 5. Remount the real store at mountPoint and run sync_proposals on Host B.
	if err := os.RemoveAll(mountPoint); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(realStore, mountPoint); err != nil {
		t.Fatal(err)
	}
	if _, err := engB2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatalf("Host B sync after remount failed: %v", err)
	}
	if pending := engB2.listPendingRootAdoptions(ctx); len(pending) != 0 {
		t.Fatalf("expected pending root adoptions cleared after remount + sync, got %+v", pending)
	}
	_ = engB2.Close()

	// 6. Fresh DB Host C syncs from remounted store and runs rollback preview & live revert!
	cfgC := config.Default()
	cfgC.Database.Path = filepath.Join(tmp, "hostC-fresh.db")
	cfgC.ProposalStore.Dir = mountPoint
	cfgC.Governance.HumanActors = []string{"alice-op"}
	cfgC.Lifecycle.GuardianLiveApply = true
	cfgC.WriteRoots = []config.RootConfig{{
		ID: "canonical-ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
		PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	engC, err := Open(ctx, cfgC)
	if err != nil {
		t.Fatal(err)
	}
	defer engC.Close()
	if _, err := engC.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	dryRev, err := engC.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wA.ProposalID, Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryRev.Meta["restore_sha"] != testSHA256(orig) {
		t.Fatalf("fresh DB rollback preview failed after remount: resp=%+v err=%v", dryRev, err)
	}
	liveRev, err := engC.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wA.ProposalID, Decision: "revert", Actor: "guardian-agent",
	})
	if err != nil || liveRev.Status != "reverted" {
		t.Fatalf("fresh DB live rollback failed after remount: resp=%+v err=%v", liveRev, err)
	}
	gotAfterRevert, _ := os.ReadFile(docPath)
	if string(gotAfterRevert) != orig {
		t.Fatalf("expected restored original bytes %q, got %q", orig, string(gotAfterRevert))
	}
}
