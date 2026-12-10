package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// TestPhase3_SimplifiedPolicyAndWriteDecisionMatrix exercises Sidera's
// simplified blocklist-first policy and unified Write() across all outcomes
// (refused, waits_for_human, waits_for_approval, applied) plus dry-run parity.
func TestPhase3_SimplifiedPolicyAndWriteDecisionMatrix(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	for _, sub := range []string{"notes", "rules", "skills", "secrets"} {
		_ = os.MkdirAll(filepath.Join(wsDir, sub), 0o755)
	}
	_ = os.MkdirAll(storeDir, 0o755)

	policyYAML := `max_diff_lines_default: 20
max_removed_lines_default: 3
path_rules:
  - glob: "secrets/**"
    deny: true
  - glob: "rules/**"
    protected: true
  - glob: "skills/**"
    require_review: true
    allow_actors: ["skill-*"]
    allow_declared_reasons: [human_approved]
  - glob: "workflows/**"
    require_review: true
`
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)
	origNote := "# Note\nline 1\nline 2\nline 3\nline 4\nline 5\n"
	_ = os.WriteFile(filepath.Join(wsDir, "notes", "a.md"), []byte(origNote), 0o644)
	origSkill := "# Deploy Skill\nstep 1\n"
	_ = os.WriteFile(filepath.Join(wsDir, "skills", "deploy.md"), []byte(origSkill), 0o644)
	origRule := "# Global Rule\nkeep safe\n"
	_ = os.WriteFile(filepath.Join(wsDir, "rules", "core.md"), []byte(origRule), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "local.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "kb", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
		PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. Pre-check refusals: deny path, policy file, empty content, no-op, bad base_sha, bad reason.
	refusalCases := []struct {
		name string
		req  memory.WriteRequest
	}{
		{"denied_path", memory.WriteRequest{Actor: "worker-1", TargetPath: "secrets/api.md", Content: "x\n", Summary: "denied"}},
		{"policy_file", memory.WriteRequest{Actor: "worker-1", TargetPath: "policy.yaml", Content: "x\n", BaseSHA: testSHA256(policyYAML), Summary: "edit policy"}},
		{"empty_content", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/a.md", Content: "", BaseSHA: testSHA256(origNote), Summary: "empty"}},
		{"noop_same_bytes", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/a.md", Content: origNote, BaseSHA: testSHA256(origNote), Summary: "noop"}},
		{"missing_base_sha", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/a.md", Content: "# Note\nchanged\n", Summary: "no sha"}},
		{"stale_base_sha", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/a.md", Content: "# Note\nchanged\n", BaseSHA: "deadbeef", Summary: "bad sha"}},
		{"base_sha_on_new_file", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/brand-new.md", Content: "# New\nhi\n", BaseSHA: "deadbeef", Summary: "sha on new"}},
		{"unknown_reason", memory.WriteRequest{Actor: "worker-1", TargetPath: "notes/brand-new.md", Content: "# New\nhi\n", Summary: "bad reason", Reason: "trust_me"}},
	}
	for _, tc := range refusalCases {
		for _, dry := range []bool{true, false} {
			r := tc.req
			r.DryRun = dry
			resp, err := eng.Write(ctx, r)
			if err == nil || resp.Outcome != "refused" || resp.ProposalID != "" {
				t.Fatalf("%s (dry=%v): expected refused with err and no proposal_id, got err=%v resp=%+v", tc.name, dry, err, resp)
			}
		}
	}

	// 2. Protected path -> waits_for_human (dry-run & live agree).
	ruleReq := memory.WriteRequest{
		Actor: "worker-1", TargetPath: "rules/core.md",
		Content: "# Global Rule\nkeep very safe\n", BaseSHA: testSHA256(origRule), Summary: "tighten rule",
	}
	dryRule, err := eng.Write(ctx, withDry(ruleReq))
	if err != nil || dryRule.Outcome != "waits_for_human" {
		t.Fatalf("protected dry-run: err=%v resp=%+v", err, dryRule)
	}
	liveRule, err := eng.Write(ctx, ruleReq)
	if err != nil || liveRule.Outcome != "waits_for_human" || liveRule.ProposalID == "" {
		t.Fatalf("protected live: err=%v resp=%+v", err, liveRule)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "rules", "core.md")); string(got) != origRule {
		t.Fatalf("protected file must not be modified on disk")
	}

	// 3. Decision 9 (#233, #234): Both maintenance actors and default/unattributed
	//    actors direct-apply on open paths (default actors carry unattributed: true).
	respMaint, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "guardian-agent", TargetPath: "notes/open-by-maint.md", Content: "# Maint\nhi\n", Summary: "maint add", DryRun: true,
	})
	if err != nil || respMaint.Outcome != "applied" || respMaint.Unattributed {
		t.Fatalf("guardian-agent expected direct apply, got err=%v resp=%+v", err, respMaint)
	}
	respDefault, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "cli", TargetPath: "notes/open-by-cli.md", Content: "# CLI\nhi\n", Summary: "cli add", DryRun: true,
	})
	if err != nil || respDefault.Outcome != "applied" || !respDefault.Unattributed {
		t.Fatalf("default actor expected direct apply with unattributed=true, got err=%v resp=%+v", err, respDefault)
	}

	// 4. Open unmatched path (blocklist-first!) -> direct apply immediately!
	addOpen := memory.WriteRequest{
		Actor: "worker-1", TargetPath: "runbooks/new-folder/tip.md",
		Content: "# Tip\nalways check logs\n", Summary: "add runbook tip",
	}
	dryOpen, err := eng.Write(ctx, withDry(addOpen))
	if err != nil || dryOpen.Outcome != "applied" || dryOpen.Case != "direct" {
		t.Fatalf("open dry-run: err=%v resp=%+v", err, dryOpen)
	}
	liveOpen, err := eng.Write(ctx, addOpen)
	if err != nil || liveOpen.Outcome != "applied" || liveOpen.Case != "direct" || liveOpen.ProposalID == "" || liveOpen.SnapshotID == "" {
		t.Fatalf("open live: err=%v resp=%+v", err, liveOpen)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "runbooks", "new-folder", "tip.md")); string(got) != addOpen.Content {
		t.Fatalf("open file not written to disk: %q", string(got))
	}

	// 5. Over max_removed_lines_default (truncating 5 lines > cap 3): under
	//    Decision 9 (#219), size caps emit advisory_notes without gating direct apply!
	truncReq := memory.WriteRequest{
		Actor: "worker-1", TargetPath: "notes/a.md",
		Content: "# Note\nonly one line left\n", BaseSHA: testSHA256(origNote), Summary: "truncate note",
	}
	if d, err := eng.Write(ctx, withDry(truncReq)); err != nil || d.Outcome != "applied" || len(d.AdvisoryNotes) == 0 {
		t.Fatalf("#219: over-cap dry-run must apply with advisory_notes: err=%v resp=%+v", err, d)
	}
	if l, err := eng.Write(ctx, truncReq); err != nil || l.Outcome != "applied" || l.ProposalID == "" || len(l.AdvisoryNotes) == 0 {
		t.Fatalf("#219: over-cap live write must apply with advisory_notes: err=%v resp=%+v", err, l)
	}

	// 6. require_review path (skills/**):
	//    - worker-1 without accepted reason -> waits_for_approval (high_confidence ignored with message)
	//    - skill-maintainer (matches allow_actors: ["skill-*"]) -> applied (actor_allowed)
	//    - worker-1 with human_approved -> applied (human_approved)
	skReq := memory.WriteRequest{
		Actor: "worker-1", TargetPath: "skills/deploy.md",
		Content: "# Deploy Skill\nstep 1\nstep 2\n", BaseSHA: testSHA256(origSkill),
		Summary: "add step 2", Reason: "high_confidence",
	}
	skWait, err := eng.Write(ctx, skReq)
	if err != nil || skWait.Outcome != "waits_for_approval" || skWait.IgnoredReason == "" {
		t.Fatalf("expected waits_for_approval with ignored_reason for unaccepted high_confidence, got err=%v resp=%+v", err, skWait)
	}
	// Same actor revising same target in-place reuses skWait.ProposalID!
	skRevise := skReq
	skRevise.Reason = "human_approved"
	skApplied, err := eng.Write(ctx, skRevise)
	if err != nil || skApplied.Outcome != "applied" || skApplied.Case != "human_approved" || skApplied.ProposalID != skWait.ProposalID {
		t.Fatalf("expected in-place supersede + direct apply (human_approved) reusing %s, got err=%v resp=%+v", skWait.ProposalID, err, skApplied)
	}
	// Allowed actor via glob ("skill-bot" matches "skill-*") applies directly without reason!
	skActorReq := memory.WriteRequest{
		Actor: "skill-bot", TargetPath: "skills/deploy.md",
		Content: "# Deploy Skill\nstep 1\nstep 2\nstep 3\n", BaseSHA: skApplied.PostSHA, Summary: "add step 3",
	}
	skActorRes, err := eng.Write(ctx, skActorReq)
	if err != nil || skActorRes.Outcome != "applied" || skActorRes.Case != "actor_allowed" {
		t.Fatalf("expected actor_allowed direct apply for skill-bot, got err=%v resp=%+v", err, skActorRes)
	}

	// 7. Maintenance direct_applies audit list shows all direct applies & stacked has_later_update!
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "diagnose", Tasks: []string{"direct_applies"}, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.DirectApplies) != 4 {
		t.Fatalf("expected 4 direct applies in audit list (incl. advisory over-cap write), got %d: %+v", len(diag.DirectApplies), diag.DirectApplies)
	}
	byID := map[string]memory.DirectApplyEntry{}
	for _, da := range diag.DirectApplies {
		byID[da.ProposalID] = da
	}
	if !byID[skApplied.ProposalID].HasLaterUpdate {
		t.Fatalf("expected earlier deploy.md update %s to report has_later_update=true, got %+v", skApplied.ProposalID, byID[skApplied.ProposalID])
	}
	if byID[skActorRes.ProposalID].HasLaterUpdate {
		t.Fatalf("expected newest deploy.md update %s to report has_later_update=false, got %+v", skActorRes.ProposalID, byID[skActorRes.ProposalID])
	}

	// 8. Stacked LIFO revert: reverting older update first is refused; newest then older succeeds!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: skApplied.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict reverting older stacked direct apply first, got %v", err)
	}
	if r2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: skActorRes.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); err != nil || r2.Status != "reverted" {
		t.Fatalf("revert newest stacked update failed: err=%v res=%+v", err, r2)
	}
	if r1, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: skApplied.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); err != nil || r1.Status != "reverted" {
		t.Fatalf("revert older stacked update after newest failed: err=%v res=%+v", err, r1)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "skills", "deploy.md")); string(got) != origSkill {
		t.Fatalf("expected origSkill restored after LIFO revert, got %q", string(got))
	}
}

func withDry(r memory.WriteRequest) memory.WriteRequest {
	r.DryRun = true
	return r
}

// TestPhase3_CrossMachineAtomicLockAnd12ConcurrentWriters verifies:
// 1. Two machines writing the same file simultaneously with the same base_sha
//    do not both succeed (exactly 1 succeeds, 1 gets ErrConflict base_sha mismatch).
// 2. Machine B syncs Machine A's direct apply and can revert it cleanly.
// 3. Twelve concurrent sessions writing distinct files lose zero updates and a
//    rebuilt DB matches the store 100%.
func TestPhase3_CrossMachineAtomicLockAnd12ConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "notes"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	orig := "# Shared\nv0\n"
	sharedPath := filepath.Join(wsDir, "notes", "shared.md")
	_ = os.WriteFile(sharedPath, []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte("max_diff_lines_default: 200\n"), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "kb", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	engA, err := Open(ctx, makeCfg("mA.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := Open(ctx, makeCfg("mB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	// Race two machines on the exact same file with the exact same base_sha!
	var wins int32
	var conflicts int32
	var winningPID string
	var mu sync.Mutex
	start := make(chan struct{})
	var wg sync.WaitGroup
	for idx, eng := range []*CoreEngine{engA, engB} {
		wg.Add(1)
		go func(i int, e *CoreEngine) {
			defer wg.Done()
			<-start
			resp, err := e.Write(ctx, memory.WriteRequest{
				Actor:      fmt.Sprintf("worker-%d", i),
				TargetPath: "notes/shared.md",
				Content:    fmt.Sprintf("# Shared\nwritten-by-%d\n", i),
				BaseSHA:    testSHA256(orig),
				Summary:    fmt.Sprintf("update from %d", i),
			})
			if err == nil && resp.Outcome == "applied" {
				atomic.AddInt32(&wins, 1)
				mu.Lock()
				winningPID = resp.ProposalID
				mu.Unlock()
			} else if errors.Is(err, memory.ErrConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected race error (host %d): err=%v resp=%+v", i, err, resp)
			}
		}(idx, eng)
	}
	close(start)
	wg.Wait()

	if wins != 1 || conflicts != 1 {
		t.Fatalf("cross-machine race: expected exactly 1 win + 1 conflict, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Machine B syncs and reverts the winning update from a fresh DB!
	engFresh, err := Open(ctx, makeCfg("fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engFresh.Close()
	if _, err := engFresh.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if rev, err := engFresh.Resolve(ctx, memory.ResolveRequest{
		ProposalID: winningPID, Decision: "revert", Actor: "guardian-agent", Reason: "cross-machine revert",
	}); err != nil || rev.Status != "reverted" {
		t.Fatalf("cross-machine revert of direct apply failed: err=%v res=%+v", err, rev)
	}
	if got, _ := os.ReadFile(sharedPath); string(got) != orig {
		t.Fatalf("expected orig bytes restored by fresh machine revert, got %q", string(got))
	}

	// 12 concurrent sessions on one machine writing 12 distinct files!
	const writers = 12
	errCh := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			eW, oerr := Open(ctx, makeCfg("mA.db"))
			if oerr != nil {
				errCh <- oerr
				return
			}
			defer eW.Close()
			resp, werr := eW.Write(ctx, memory.WriteRequest{
				Actor:      fmt.Sprintf("worker-%02d", idx),
				TargetPath: fmt.Sprintf("notes/concurrent-%02d.md", idx),
				Content:    fmt.Sprintf("# Concurrent %02d\nfact %02d\n", idx, idx),
				Summary:    fmt.Sprintf("add concurrent %02d", idx),
			})
			if werr != nil || resp.Outcome != "applied" {
				errCh <- fmt.Errorf("writer %d failed: err=%v resp=%+v", idx, werr, resp)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Rebuild a brand-new DB from store and confirm all 13 proposals (1 reverted + 12 applied) match!
	engRebuild, err := Open(ctx, makeCfg("rebuild.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engRebuild.Close()
	if _, err := engRebuild.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	cat, err := engRebuild.Catalog(ctx, memory.CatalogRequest{View: "proposals", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Proposals) != 13 {
		t.Fatalf("expected 13 proposals in rebuilt DB (1 reverted + 12 concurrent applied), got %d", len(cat.Proposals))
	}
	for i := 0; i < writers; i++ {
		p := filepath.Join(wsDir, "notes", fmt.Sprintf("concurrent-%02d.md", i))
		b, rerr := os.ReadFile(p)
		if rerr != nil || !strings.Contains(string(b), fmt.Sprintf("fact %02d", i)) {
			t.Fatalf("missing or corrupted concurrent file %s: err=%v content=%q", p, rerr, string(b))
		}
	}
}
