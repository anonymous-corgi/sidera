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

// TestPhase4_215_FlagSuspectDryRunLiveParity verifies #215:
// - Document flag_suspect is refused at propose time pointing to feedback --signal misleading.
// - Memory flag_suspect with and without payload.archive agrees 100% between dry-run and live.
func TestPhase4_215_FlagSuspectDryRunLiveParity(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "a.md"), []byte("# A\nhello\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "local.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.WriteRoots = []config.RootConfig{{
		ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian",
	}}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. Document flag_suspect is refused at propose time with misleading feedback pointer.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "flag_suspect", Scope: "notes", TargetRef: "kb:notes/a.md", Summary: "wrong doc",
		},
	}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "misleading") {
		t.Fatalf("#215: expected document flag_suspect refusal pointing to misleading feedback, got %v", err)
	}

	// Create two memories for memory flag_suspect tests.
	rec1, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision: "ADD", Scope: "notes", Title: "Mem 1", Summary: "suspect without archive", Actor: "worker-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec2, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision: "ADD", Scope: "notes", Title: "Mem 2", Summary: "suspect with archive", Actor: "worker-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Memory flag_suspect WITHOUT payload.archive -> BOTH dry-run and live fail with ErrInvalidInput!
	pNoArch, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision: "ADD", ProposalID: "P-FS-NOARCH", Kind: "flag_suspect",
			Scope: "notes", TargetRef: rec1.MemoryID, Summary: "suspect no archive",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, dryErr := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pNoArch.Proposal.ProposalID, Decision: "approve", DryRun: true, Actor: "guardian-agent",
	})
	_, liveErr := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pNoArch.Proposal.ProposalID, Decision: "approve", Actor: "guardian-agent",
	})
	if !errors.Is(dryErr, memory.ErrInvalidInput) || !errors.Is(liveErr, memory.ErrInvalidInput) {
		t.Fatalf("#215: expected both dry-run and live ErrInvalidInput without archive=true, got dry=%v live=%v", dryErr, liveErr)
	}

	// 3. Memory flag_suspect WITH payload.archive=true -> BOTH dry-run and live succeed!
	pArch, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision: "ADD", ProposalID: "P-FS-ARCH", Kind: "flag_suspect",
			Scope: "notes", TargetRef: rec2.MemoryID, Summary: "suspect with archive",
			Payload: map[string]any{"archive": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dryOK, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pArch.Proposal.ProposalID, Decision: "approve", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryOK.Meta["would_status"] != "applied" {
		t.Fatalf("#215: expected dry-run would_status=applied with archive=true, err=%v res=%+v", err, dryOK)
	}
	liveOK, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pArch.Proposal.ProposalID, Decision: "approve", Actor: "guardian-agent",
	})
	if err != nil || liveOK.Status != "applied" {
		t.Fatalf("#215: expected live applied with archive=true, err=%v res=%+v", err, liveOK)
	}
}

// TestPhase4_213_CompactCatalogIndex verifies #213:
// - Compact catalog --view index returns path, title, and when_to_use (frontmatter description preferred).
// - Cross-machine doc added on A appears in B's index after sync_proposals.
// - Size bound truncates cleanly and reports targets_total and truncated.
func TestPhase4_213_CompactCatalogIndex(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "alpha.md"), []byte("---\ntitle: Alpha Guide\ndescription: Use when debugging alpha pipelines.\nsummary: Longer summary fallback.\n---\n\n# Alpha\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "beta.md"), []byte("# Beta Guide\nFallback summary from body.\n"), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	engA, err := Open(ctx, makeCfg("a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := Open(ctx, makeCfg("b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	// Machine B bootstraps via sync_proposals.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-b"}); err != nil {
		t.Fatal(err)
	}

	// Machine A adds gamma.md via direct Write.
	if resp, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-a", TargetPath: "notes/gamma.md",
		Content: "---\ntitle: Gamma SOP\ndescription: Use for gamma rollouts.\n---\n\n# Gamma\nsteps\n",
		Summary: "add gamma",
	}); err != nil || resp.Outcome != "applied" {
		t.Fatalf("write gamma: err=%v resp=%+v", err, resp)
	}

	// Machine B syncs and calls catalog --view index!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-b"}); err != nil {
		t.Fatal(err)
	}
	catAll, err := engB.Catalog(ctx, memory.CatalogRequest{View: "index"})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]memory.IndexEntry{}
	for _, e := range catAll.IndexEntries {
		found[e.RelPath] = e
	}
	if found["notes/alpha.md"].WhenToUse != "Use when debugging alpha pipelines." {
		t.Fatalf("#213: expected frontmatter description for alpha.md, got %+v", found["notes/alpha.md"])
	}
	if found["notes/gamma.md"].WhenToUse != "Use for gamma rollouts." {
		t.Fatalf("#213: expected newly written gamma.md in Machine B index, got %+v", found)
	}

	// Bound check: Limit=2 with >=4 active docs (policy.yaml + alpha + beta + gamma).
	catCut, err := engB.Catalog(ctx, memory.CatalogRequest{View: "index", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(catCut.IndexEntries) != 2 || catCut.TargetsTotal < 3 || !catCut.TargetsTruncated || !catCut.Truncated {
		t.Fatalf("#213: expected truncated index with total >= 3, got len=%d total=%d trunc=%v",
			len(catCut.IndexEntries), catCut.TargetsTotal, catCut.Truncated)
	}
}

// TestPhase4_212_CrossMachineSignalsAndCompaction verifies #212:
// - Zero-hit recall query and misleading feedback travel from worker machine to maintenance machine via store.
// - 12 concurrent sessions lose zero signals and stay within MaxSignalFilesPerMachine.
// - Offline store buffers locally without failing recall/feedback and flushes on sync_proposals.
// - Maintenance compact_signals folds JSONL into summary.json and deletes old JSONL files.
func TestPhase4_212_CrossMachineSignalsAndCompaction(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "doc.md"), []byte("# Doc\nknown topic\n"), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.ProposalStore.MaxSignalFilesPerMachine = 3
		cfg.WriteRoots = []config.RootConfig{{
			ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian",
		}}
		return cfg
	}

	engWorker, err := Open(ctx, makeCfg("worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engWorker.Close()
	engMaint, err := Open(ctx, makeCfg("maint.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engMaint.Close()

	_, _ = engWorker.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// Worker records a zero-hit query and a misleading feedback.
	if _, err := engWorker.Recall(ctx, memory.RecallRequest{
		Query: "nonexistent_zephyr_token_212", Actor: "worker-w1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engWorker.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-w1",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "kb:notes/doc.md", Signal: "misleading", Note: "outdated flag name",
		},
	}); err != nil {
		t.Fatal(err)
	}
	// #256 pt 1: Signals are buffered locally (0 store calls) and flushed on sync_proposals.
	if _, err := engWorker.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}

	// Maintenance machine lists shared_signals (read-only) and sees both with actor & timestamp!
	diag, err := engMaint.Reflect(ctx, memory.ReflectRequest{
		Mode: "diagnose", Tasks: []string{"shared_signals"}, Actor: "guardian-agent",
	})
	if err != nil || diag.SharedSignals == nil {
		t.Fatalf("#212: shared_signals failed: err=%v resp=%+v", err, diag)
	}
	if len(diag.SharedSignals.ZeroHitQueries) != 1 || diag.SharedSignals.ZeroHitQueries[0].Actor != "worker-w1" || diag.SharedSignals.ZeroHitQueries[0].Query != "nonexistent_zephyr_token_212" {
		t.Fatalf("#212: expected zero-hit query from worker-w1, got %+v", diag.SharedSignals.ZeroHitQueries)
	}
	if len(diag.SharedSignals.MisleadingFeedback) != 1 || diag.SharedSignals.MisleadingFeedback[0].Actor != "worker-w1" || diag.SharedSignals.MisleadingFeedback[0].Note != "outdated flag name" {
		t.Fatalf("#212: expected misleading feedback from worker-w1, got %+v", diag.SharedSignals.MisleadingFeedback)
	}

	// 12 concurrent sessions emitting zero-hit queries lose zero signals and respect file cap!
	const nConc = 12
	var wg sync.WaitGroup
	for i := 0; i < nConc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = engWorker.Recall(ctx, memory.RecallRequest{
				Query: fmt.Sprintf("missing_concurrent_term_%02d", idx),
				Actor: fmt.Sprintf("worker-%02d", idx),
			})
		}(i)
	}
	wg.Wait()
	// #256 pt 1 & #265: Flush worker's local signal buffer to the shared store.
	if _, err := engWorker.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}

	diag2, err := engMaint.Reflect(ctx, memory.ReflectRequest{
		Mode: "diagnose", Tasks: []string{"shared_signals"}, Actor: "guardian-agent",
	})
	if err != nil || diag2.SharedSignals == nil {
		t.Fatal(err)
	}
	if len(diag2.SharedSignals.ZeroHitQueries) != 1+nConc {
		t.Fatalf("#212: expected %d zero-hit signals after 12 concurrent sessions, got %d", 1+nConc, len(diag2.SharedSignals.ZeroHitQueries))
	}
	if diag2.SharedSignals.SignalFileCount > 3 {
		t.Fatalf("#212: expected signal files <= cap 3, got %d", diag2.SharedSignals.SignalFileCount)
	}

	// Worker actor CANNOT compact; maintenance actor compacts cleanly into summary.json!
	if _, err := engMaint.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "worker-w1"}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#212: expected worker compact_signals ErrForbidden, got %v", err)
	}
	compResp, err := engMaint.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"})
	if err != nil || compResp.Status != "ok" {
		t.Fatalf("#212: compact_signals failed: err=%v resp=%+v", err, compResp)
	}
	diag3, err := engMaint.Reflect(ctx, memory.ReflectRequest{
		Mode: "diagnose", Tasks: []string{"shared_signals"}, Actor: "guardian-agent",
	})
	if err != nil || diag3.SharedSignals == nil {
		t.Fatal(err)
	}
	if diag3.SharedSignals.SignalFileCount != 0 || len(diag3.SharedSignals.FoldedQueries) != 1+nConc {
		t.Fatalf("#212: expected 0 raw signal files and %d folded queries after compact, got %+v", 1+nConc, diag3.SharedSignals)
	}
}

// TestPhase4_BlockingWatchWakesMaintenanceOnWriteAndSignal verifies the blocking
// event-driven Watch API for continuous background maintenance sessions.
func TestPhase4_BlockingWatchWakesMaintenanceOnWriteAndSignal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "kb", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	engMaint, err := Open(ctx, makeCfg("maint.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engMaint.Close()
	engWorker, err := Open(ctx, makeCfg("worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engWorker.Close()

	// Start blocking watch in background; should block until worker writes!
	type watchOut struct {
		resp memory.WatchResponse
		err  error
	}
	ch := make(chan watchOut, 1)
	startTime := time.Now()
	go func() {
		r, e := engMaint.Watch(ctx, memory.WatchRequest{
			TimeoutSeconds: 5,
			PollIntervalMs: 50,
		})
		ch <- watchOut{resp: r, err: e}
	}()

	time.Sleep(150 * time.Millisecond)
	wr, err := engWorker.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "notes/live.md",
		Content: "# Live\ninstant wakeup\n", Summary: "add live doc",
	})
	if err != nil || wr.Outcome != "applied" {
		t.Fatalf("worker write failed: err=%v resp=%+v", err, wr)
	}

	out := <-ch
	elapsed := time.Since(startTime)
	if out.err != nil || out.resp.Status != "events" || len(out.resp.Events) != 1 {
		t.Fatalf("watch did not wake on direct_apply: err=%v resp=%+v", out.err, out.resp)
	}
	ev := out.resp.Events[0]
	if ev.Kind != "direct_apply" || ev.ProposalID != wr.ProposalID || ev.Actor != "worker-1" {
		t.Fatalf("unexpected watch event: %+v", ev)
	}
	if elapsed < 120*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("expected watch to block until write (~150ms) and wake promptly, elapsed=%v", elapsed)
	}

	// Re-blocking with NextCursor times out cleanly with 0 duplicate events!
	idleResp, err := engMaint.Watch(ctx, memory.WatchRequest{
		Cursor:         out.resp.NextCursor,
		TimeoutSeconds: 1,
		PollIntervalMs: 50,
	})
	if err != nil || !idleResp.TimedOut || idleResp.Status != "timed_out" || len(idleResp.Events) != 0 {
		t.Fatalf("expected clean idle timeout with 0 duplicate events, got err=%v resp=%+v", err, idleResp)
	}
}
