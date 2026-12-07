package engine_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestIssue54And61_MixedEOLPreservationAndUUIDLuhnExclusion(t *testing.T) {
	// #54: Mixed-EOL file keeps untouched CRLF lines intact when patching an LF line.
	cur := []byte("a\nb\nc\r\nd\n")
	patch := "--- a/m.txt\n+++ b/m.txt\n@@ -1,2 +1,2 @@\n-a\n+A\n b\n"
	pd, err := engine.ParseUnifiedDiff(patch)
	if err != nil {
		t.Fatal(err)
	}
	out, _, _, err := engine.ApplyUnifiedDiff(cur, true, pd, sha256Str(cur))
	if err != nil {
		t.Fatalf("apply mixed-EOL diff: %v", err)
	}
	want := "A\nb\nc\r\nd\n"
	if string(out) != want {
		t.Fatalf("#54: mixed-EOL untouched line mutated!\ngot:  %q\nwant: %q", string(out), want)
	}

	// #61: All-zero UUID passes lint without false-positive payment card hit.
	uuidPatch := "--- a/u.md\n+++ b/u.md\n@@ -1,1 +1,2 @@\n id:\n+00000000-0000-0000-0000-000000000000\n"
	pdUUID, err := engine.ParseUnifiedDiff(uuidPatch)
	if err != nil {
		t.Fatal(err)
	}
	if issues := engine.LintPatch(pdUUID, uuidPatch, 200); len(issues) != 0 {
		t.Fatalf("#61: all-zero UUID triggered false lint issue: %v", issues)
	}
}

func TestIssue56_SnapshotMirrorReconciliation(t *testing.T) {
	ctx := context.Background()
	policy := `
max_diff_lines_default: 200
risk_classes:
  fact:
    max_diff_lines: 100
`
	eng, rootDir, storeDir, _ := setupRound2PolicyEnv(t, policy)
	snapDir := filepath.Join(storeDir, "snapshots")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Case A: Mirror exists and target already matches post_sha -> reconciled to applied!
	fA := filepath.Join(rootDir, "rec-a.md")
	preA := []byte("old-a\n")
	postA := []byte("new-a\n")
	if err := os.WriteFile(fA, postA, 0o644); err != nil {
		t.Fatal(err)
	}
	pA, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-rec-a",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:rec-a.md",
			BaseSHA:    sha256Str(preA),
			Summary:    "reconcile A",
			Patch:      "--- a/rec-a.md\n+++ b/rec-a.md\n@@ -1,1 +1,1 @@\n-old-a\n+new-a\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mirrorA, _ := json.Marshal(map[string]any{
		"snapshot_id":     "snap_rec_a",
		"proposal_id":     pA.Proposal.ProposalID,
		"root_id":         "kb",
		"rel_path":        "rec-a.md",
		"existed":         true,
		"pre_sha":         sha256Str(preA),
		"post_sha":        sha256Str(postA),
		"pre_content_b64": base64.StdEncoding.EncodeToString(preA),
		"created_at":      "2026-12-01T00:00:00Z",
	})
	if err := os.WriteFile(filepath.Join(snapDir, "P-rec-a.json"), mirrorA, 0o644); err != nil {
		t.Fatal(err)
	}

	// Case B: Mirror exists but target diverges from post_sha -> refused cleanly!
	fB := filepath.Join(rootDir, "rec-b.md")
	if err := os.WriteFile(fB, []byte("diverged-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pB, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-rec-b",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:rec-b.md",
			BaseSHA:    sha256Str(preA),
			Summary:    "reconcile B",
			Patch:      "--- a/rec-b.md\n+++ b/rec-b.md\n@@ -1,1 +1,1 @@\n-old-b\n+new-b\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mirrorB, _ := json.Marshal(map[string]any{
		"snapshot_id":     "snap_rec_b",
		"proposal_id":     pB.Proposal.ProposalID,
		"root_id":         "kb",
		"rel_path":        "rec-b.md",
		"existed":         true,
		"pre_sha":         sha256Str(preA),
		"post_sha":        sha256Str([]byte("new-b\n")),
		"pre_content_b64": base64.StdEncoding.EncodeToString(preA),
		"created_at":      "2026-12-01T00:00:00Z",
	})
	if err := os.WriteFile(filepath.Join(snapDir, "P-rec-b.json"), mirrorB, 0o644); err != nil {
		t.Fatal(err)
	}

	resA, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-rec-a",
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	})
	if err != nil || resA.Status != "applied" {
		t.Fatalf("#56: expected P-rec-a reconciled to applied, got err=%v res=%+v", err, resA)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-rec-b",
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil {
		t.Fatalf("#56: expected P-rec-b with diverged mirror to be refused")
	}
}

func TestIssue57To60And65_FloorsRiskValidationRevertMsg(t *testing.T) {
	ctx := context.Background()
	policy := `
max_diff_lines_default: 200
risk_classes:
  fact:
    max_diff_lines: 100
  add_strict:
    max_diff_lines: 10
change_kind_floors:
  Add: add_strict
`
	eng, rootDir, _, _ := setupRound2PolicyEnv(t, policy)

	// #58: Unknown risk_class rejected at propose time!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "nonexistent_class",
			TargetRef: "kb:new.md",
			Summary:   "typo risk class",
			Patch:     "--- /dev/null\n+++ b/new.md\n@@ -0,0 +1,1 @@\n+hi\n",
		},
	}); err == nil || !strings.Contains(err.Error(), "unknown risk_class") {
		t.Fatalf("#58: expected unknown risk_class error at propose, got %v", err)
	}

	// #57: Uppercase "Add:" change_kind_floor applies add_strict (max_diff_lines=10)!
	pol, err := engine.LoadQuorumPolicy(rootDir, "policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	eff, err := pol.ResolveRuleForChange("new.md", "fact", "add")
	if err != nil || eff.MaxDiffLines != 10 {
		t.Fatalf("#57: expected uppercase Add: floor to enforce max_diff_lines=10, got eff=%+v err=%v", eff, err)
	}

	pAdd, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:new.md",
			Summary:   "new doc",
			Patch:     "--- /dev/null\n+++ b/new.md\n@@ -0,0 +1,1 @@\n+v1\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pAdd.Proposal.ProposalID

	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply new.md: err=%v res=%+v", err, res)
	}

	// #65: Edit target after apply, then revert without force -> error MUST NOT nudge "pass force"!
	if err := os.WriteFile(filepath.Join(rootDir, "new.md"), []byte("manual edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, revErr := eng.Resolve(ctx, memory.ResolveRequest{ProposalID: pid, Decision: "revert", Actor: "alice-op"})
	if revErr == nil {
		t.Fatalf("expected revert refusal after manual edit")
	}
	if strings.Contains(strings.ToLower(revErr.Error()), "pass force") {
		t.Fatalf("#65: revert error must not nudge agents to pass force, got %q", revErr.Error())
	}
	if !strings.Contains(revErr.Error(), "human review required") {
		t.Fatalf("#65: expected 'human review required' in revert refusal, got %q", revErr.Error())
	}
}

func TestIssue63And70To73_SymlinkDBAsOfTZSymbolQueryDecayZeroAndBatchSources(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// #63 & #72: Symlinked DB path + explicit decay_lambda: 0 + candidate_promote_hits: 3 via YAML!
	realDB := filepath.Join(tmp, "real.db")
	linkDB := filepath.Join(tmp, "link.db")
	if err := os.Symlink(realDB, linkDB); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(tmp, "memory.yaml")
	cfgYAML := "version: 1\ndatabase:\n  path: " + linkDB + "\nlifecycle:\n  decay_lambda: 0\n  candidate_promote_hits: 3\n"
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Lifecycle.DecayLambda != 0 {
		t.Fatalf("#72: expected explicit decay_lambda: 0 to be preserved, got %v", cfg.Lifecycle.DecayLambda)
	}
	if cfg.Lifecycle.CandidatePromoteHits != 3 {
		t.Fatalf("#72: expected candidate_promote_hits=3, got %d", cfg.Lifecycle.CandidatePromoteHits)
	}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("#63: open symlinked DB: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// #72: Verify candidate stays candidate at hit 2 and promotes to active at hit 3!
	t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC) // 12:00 PST (-08:00)
	eng.SetClock(func() time.Time { return t0 })
	cand, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:dec", Title: "Cand item", Summary: "Needs 3 hits", Status: "candidate",
	}})
	if err != nil {
		t.Fatal(err)
	}
	rHit2, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Decision: "REINFORCE", TargetID: cand.MemoryID}})
	if err != nil || rHit2.Memory.Status != "candidate" {
		t.Fatalf("#72: expected candidate at hit 2 (threshold=3), got %+v (err=%v)", rHit2.Memory, err)
	}
	rHit3, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{Decision: "REINFORCE", TargetID: cand.MemoryID}})
	if err != nil || rHit3.Memory.Status != "active" {
		t.Fatalf("#72: expected active at hit 3 (threshold=3), got %+v (err=%v)", rHit3.Memory, err)
	}

	// #70: Supersede at 20:00Z + 1h (= 21:00Z = 13:00-08:00); query as_of 12:30-08:00 (= 20:30Z) MUST return original v1!
	eng.SetClock(func() time.Time { return t0.Add(time.Hour) })
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "SUPERSEDE", TargetID: cand.MemoryID, Summary: "Updated at 21:00Z",
	}}); err != nil {
		t.Fatal(err)
	}
	asOfResp, err := eng.Recall(ctx, memory.RecallRequest{
		Scope: "proj:dec",
		AsOf:  "2026-12-01T12:30:00-08:00", // 20:30:00Z
	})
	if err != nil {
		t.Fatalf("#70: as_of with -08:00 failed: %v", err)
	}
	if len(asOfResp.Memories) != 1 || asOfResp.Memories[0].ID != cand.MemoryID {
		t.Fatalf("#70: expected original memory at 12:30-08:00 (20:30Z), got %+v", asOfResp.Memories)
	}

	// #71: Symbol/emoji-only query returns empty results + meta.query_ignored (NOT whole DB!).
	symResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "🔥✨!!!"})
	if err != nil {
		t.Fatal(err)
	}
	if symResp.Total != 0 || symResp.Meta == nil || symResp.Meta["query_ignored"] == nil {
		t.Fatalf("#71: expected empty results with meta.query_ignored, got %+v", symResp)
	}

	// #73: Register 2 external sources, Recall them, verify both got last_referenced_at updated via batched UPDATE!
	for _, sid := range []string{"src_alpha", "src_beta"} {
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{
			Mode: "register_source",
			Source: &memory.SourceSpec{
				SourceID: sid, Scope: "proj:src", Kind: "sqlite", Location: "/tmp/" + sid,
				Description: "sharedbatch keyword table", WhenToUse: "sharedbatch lookup",
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	eng.SetClock(func() time.Time { return t0.Add(2 * time.Hour) })
	srcRec, err := eng.Recall(ctx, memory.RecallRequest{Query: "sharedbatch", Include: []string{"sources"}})
	if err != nil || len(srcRec.Sources) != 2 {
		t.Fatalf("#73: expected 2 sources, got %+v (err=%v)", srcRec.Sources, err)
	}
	catSrc, err := eng.Catalog(ctx, memory.CatalogRequest{View: "sources", ScopePrefix: "proj:src"})
	if err != nil || len(catSrc.Sources) != 2 {
		t.Fatal(err)
	}
	wantTS := t0.Add(2 * time.Hour).Format(time.RFC3339)
	for _, s := range catSrc.Sources {
		if s.LastReferencedAt != wantTS {
			t.Fatalf("#73: expected source %q last_referenced_at=%q, got %q", s.SourceID, wantTS, s.LastReferencedAt)
		}
	}
}
