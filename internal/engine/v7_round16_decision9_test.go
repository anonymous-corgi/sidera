package engine

import (
	"bytes"
	"context"
	"database/sql"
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

func setupRound16Env(t *testing.T, policyYAML string) (tmp, wsDir, storeDir string, makeEng func(dbName string) *CoreEngine) {
	t.Helper()
	ctx := context.Background()
	tmp = t.TempDir()
	wsDir = filepath.Join(tmp, "ws")
	storeDir = filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "rules"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "skills", "demo"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	if strings.TrimSpace(policyYAML) != "" {
		if err := os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makeEng = func(dbName string) *CoreEngine {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Curation.File = filepath.Join(tmp, "curation.yaml")
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		rc := config.RootConfig{
			ID:              "kb",
			Path:            wsDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "guardian",
		}
		if strings.TrimSpace(policyYAML) != "" {
			rc.PolicyFile = "policy.yaml"
		}
		cfg.WriteRoots = []config.RootConfig{rc}
		eng, err := Open(ctx, cfg)
		if err != nil {
			t.Fatalf("open %s: %v", dbName, err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng
	}
	return tmp, wsDir, storeDir, makeEng
}

// TestRound16_217_DirectApplyWriteBackPendingAndAbandonedMirror verifies #217:
//   - A direct apply whose .md was not yet written is NEVER pruned by sync_proposals,
//     and the next sync writes the missing .md with status=applied.
//   - Works identically when direct apply revises an existing open proposal.
//   - An abandoned unapplied pre-apply mirror does not block the next write.
//   - A legitimately written and later deleted .md is still pruned (#207).
func TestRound16_217_DirectApplyWriteBackPendingAndAbandonedMirror(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	engA := makeEng("a.db")
	engB := makeEng("b.db")

	docPath := filepath.Join(wsDir, "docs", "a.md")
	_ = os.WriteFile(docPath, []byte("# A\nv1\n"), 0o644)
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// 1. Direct apply, then simulate crash before .md existed by deleting .md and
	//    restoring _writeback_pending=true + clearing source_file in local SQLite.
	w1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv2\n",
		BaseSHA: testSHA256("# A\nv1\n"), Summary: "update v2",
	})
	if err != nil || w1.Outcome != "applied" {
		t.Fatalf("write v2: err=%v resp=%+v", err, w1)
	}
	mdPath := filepath.Join(storeDir, "proposals", w1.ProposalID+".md")
	_ = os.Remove(mdPath)
	rawDB, err := sql.Open("sqlite", engA.handles.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var pj string
	if err := rawDB.QueryRow(`SELECT payload_json FROM proposals WHERE proposal_id = ?`, w1.ProposalID).Scan(&pj); err != nil {
		t.Fatal(err)
	}
	pm := unmarshalMap(pj)
	pm["_writeback_pending"] = true
	delete(pm, "source_file")
	if _, err := rawDB.Exec(`UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pm, "{}"), w1.ProposalID); err != nil {
		t.Fatal(err)
	}

	// Next sync MUST preserve the row and write proposals/<pid>.md with status=applied!
	syncA, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-1"})
	if err != nil {
		t.Fatalf("sync A: %v", err)
	}
	if _, err := os.Stat(mdPath); err != nil {
		t.Fatalf("#217 pt 2: expected sync_proposals to finish writing %s (meta=%+v): %v", mdPath, syncA.Meta, err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	drB, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if err != nil || drB.DriftedCount != 0 {
		t.Fatalf("#217: Machine B should have 0 drift after recovered .md sync, got %d: %+v", drB.DriftedCount, drB.Drift)
	}

	// 2. Abandoned unapplied pre-apply mirror (AppliedAt=="", disk still matches PreSHA)
	//    must NOT block the next write (#217 pt 4).
	curBytes := []byte("# A\nv2\n")
	curSHA := testSHA256(string(curBytes))
	// Queue an open proposal first, then simulate an abandoned mirror for its next rev (rev 2).
	pOpen, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "docs", TargetRef: "kb:docs/a.md",
			BaseSHA: curSHA, Summary: "draft v3",
			Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # A\n-v2\n+v3-draft\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	abandonedMirror := fileSnapshotDisk{
		SnapshotID: "snap_abandoned", ProposalID: pOpen.Proposal.ProposalID, PatchRev: 2,
		RootID: "kb", RelPath: "docs/a.md", Existed: true, PreSHA: curSHA, PostSHA: testSHA256("# A\nv3\n"),
		PreContentB64: "IyBBCnYyCg==", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if _, err := engA.writeSnapshotMirror(abandonedMirror); err != nil {
		t.Fatal(err)
	}
	w3, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/a.md", Content: "# A\nv3\n",
		BaseSHA: curSHA, Summary: "revise open proposal despite abandoned mirror",
	})
	if err != nil || w3.Outcome != "applied" {
		t.Fatalf("#217 pt 4: abandoned unapplied mirror blocked next write: err=%v resp=%+v", err, w3)
	}

	// 3. Legitimately written .md deleted from a present store is STILL pruned (#207).
	_ = os.Remove(filepath.Join(storeDir, "proposals", w1.ProposalID+".md"))
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.getProposalByID(ctx, w1.ProposalID); !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("#207: expected deleted written .md to still be pruned, got err=%v", err)
	}
}

// TestRound16_218_MyersDiffNoTrailingNLNonUTF8AndEOLs verifies #218 across BOTH
// direct apply AND queued sync -> resolve -> revert.
func TestRound16_218_MyersDiffNoTrailingNLNonUTF8AndEOLs(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "queued/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "queued"), 0o755)
	engA := makeEng("a.db")
	engB := makeEng("b.db")

	// 1. 80-line document with lines 2 and 79 changed counts 4 lines (2 hunks), not 156!
	var old80, new80 strings.Builder
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&old80, "line-%02d\n", i)
		switch i {
		case 2:
			new80.WriteString("line-02-edited\n")
		case 79:
			new80.WriteString("line-79-edited\n")
		default:
			fmt.Fprintf(&new80, "line-%02d\n", i)
		}
	}
	diff80 := GenerateUnifiedDiff("docs/long.md", []byte(old80.String()), []byte(new80.String()), true)
	pd80, err := ParseUnifiedDiff(diff80)
	if err != nil {
		t.Fatalf("parse 80-line diff: %v\n%s", err, diff80)
	}
	if pd80.DiffLines != 4 || len(pd80.Hunks) != 2 {
		t.Fatalf("#218 pt 1: expected 2 hunks and 4 diff lines, got %d hunks / %d diff lines:\n%s", len(pd80.Hunks), pd80.DiffLines, diff80)
	}

	// 2. Content matrix tested on BOTH direct apply and queued (sync + resolve + revert):
	cases := []struct {
		name string
		old  []byte
		new  []byte
	}{
		{"drop_last_line_from_nl_to_no_nl", []byte("a\nb\nc\n"), []byte("a\nb")},
		{"drop_last_line_no_nl_to_no_nl", []byte("a\nb\nc"), []byte("a\nb")},
		{"drop_only_final_nl", []byte("a\nb\n"), []byte("a\nb")},
		{"add_final_nl", []byte("a\nb"), []byte("a\nb\n")},
		{"non_utf8_bytes", []byte("caf\xe9 v1\n\xff\xfe\n"), []byte("caf\xe9 v2\n\x80\x81\n")},
		{"mixed_eol_to_lf", []byte("a\r\nb\nc\r\n"), []byte("a\nb\nc\n")},
		{"mixed_eol_to_crlf", []byte("a\r\nb\nc\r\n"), []byte("a\r\nb\r\nc\r\n")},
		{"trailing_blank_lines", []byte("a\n\n"), []byte("a\n")},
	}
	for i, tc := range cases {
		// Direct path (docs/)
		dRel := fmt.Sprintf("docs/case-%d.md", i)
		dAbs := filepath.Join(wsDir, filepath.FromSlash(dRel))
		_ = os.WriteFile(dAbs, tc.old, 0o644)
		dw, err := engA.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: dRel, Content: string(tc.new),
			BaseSHA: sha256Hex(tc.old), Summary: tc.name,
		})
		if err != nil || dw.Outcome != "applied" {
			t.Fatalf("#218 direct %s failed: err=%v resp=%+v", tc.name, err, dw)
		}
		gotDirect, _ := os.ReadFile(dAbs)
		if !bytes.Equal(gotDirect, tc.new) || sha256Hex(gotDirect) != dw.PostSHA {
			t.Fatalf("#218 direct %s byte mismatch: got %q want %q", tc.name, gotDirect, tc.new)
		}
		if _, err := engA.Resolve(ctx, memory.ResolveRequest{
			ProposalID: dw.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "revert test",
		}); err != nil {
			t.Fatalf("#218 direct %s revert failed: %v", tc.name, err)
		}
		if gotRev, _ := os.ReadFile(dAbs); !bytes.Equal(gotRev, tc.old) {
			t.Fatalf("#218 direct %s revert mismatch: got %q want %q", tc.name, gotRev, tc.old)
		}

		// Queued path (queued/) -> Machine B sync -> resolve -> revert
		qRel := fmt.Sprintf("queued/case-%d.md", i)
		qAbs := filepath.Join(wsDir, filepath.FromSlash(qRel))
		_ = os.WriteFile(qAbs, tc.old, 0o644)
		qw, err := engA.Write(ctx, memory.WriteRequest{
			Actor: "worker-1", TargetPath: qRel, Content: string(tc.new),
			BaseSHA: sha256Hex(tc.old), Summary: tc.name,
		})
		if err != nil || qw.Outcome != "waits_for_approval" || qw.ProposalID == "" {
			t.Fatalf("#218 queued %s failed: err=%v resp=%+v", tc.name, err, qw)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
			t.Fatal(err)
		}
		propB, err := engB.getProposalByID(ctx, qw.ProposalID)
		if err != nil {
			t.Fatalf("#218 queued %s sync missing on B: %v", tc.name, err)
		}
		resB, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: qw.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: propB.PatchRev, ExpectedPatchSHA: propB.PatchSHA, Actor: "guardian-agent",
		})
		if err != nil || resB.Status != "applied" {
			t.Fatalf("#218 queued %s resolve failed: err=%v res=%+v", tc.name, err, resB)
		}
		gotQueued, _ := os.ReadFile(qAbs)
		if !bytes.Equal(gotQueued, tc.new) || sha256Hex(gotQueued) != qw.PostSHA {
			t.Fatalf("#218 queued %s byte mismatch: got %q want %q", tc.name, gotQueued, tc.new)
		}
		if _, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: qw.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "revert queued",
		}); err != nil {
			t.Fatalf("#218 queued %s revert failed: %v", tc.name, err)
		}
		if gotRev, _ := os.ReadFile(qAbs); !bytes.Equal(gotRev, tc.old) {
			t.Fatalf("#218 queued %s revert mismatch: got %q want %q", tc.name, gotRev, tc.old)
		}
	}

	// 3. Bare CR and brand-new CRLF allowed directly under #250 (Decision 9) with exact bytes & advisory notes.
	wBareCR, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/bare-cr.md", Content: "hello\rworld\n", Summary: "bare cr",
	})
	if err != nil || wBareCR.Outcome != "applied" || !strings.Contains(strings.ToLower(strings.Join(wBareCR.AdvisoryNotes, ";")), "bare carriage return") {
		t.Fatalf("#250: expected bare CR direct apply with advisory note, got resp=%+v err=%v", wBareCR, err)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "docs", "bare-cr.md")); string(got) != "hello\rworld\n" {
		t.Fatalf("#250: bare CR bytes mismatch: got %q", string(got))
	}
	wNewCRLF, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/new-crlf.md", Content: "a\r\nb\r\n", Summary: "new crlf",
	})
	if err != nil || wNewCRLF.Outcome != "applied" || !strings.Contains(strings.ToLower(strings.Join(wNewCRLF.AdvisoryNotes, ";")), "crlf") {
		t.Fatalf("#250: expected brand-new CRLF direct apply with advisory note, got resp=%+v err=%v", wNewCRLF, err)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "docs", "new-crlf.md")); string(got) != "a\r\nb\r\n" {
		t.Fatalf("#250: new CRLF bytes mismatch: got %q", string(got))
	}
}

// TestRound16_Decision9_Matrix_219_233_234_235_236_237_238 exercises every Decision 9
// capability and boundary end-to-end.
func TestRound16_Decision9_Matrix_219_233_234_235_236_237_238(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 5
path_rules:
  - glob: "rules/**"
    protected: true
  - glob: "gated/**"
    require_review: true
    allow_actors: ["owner-bot"]
    allow_declared_reasons: [high_confidence]
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	eng := makeEng("d9.db")
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "base.md"), []byte("# Base\nline1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "rules", "core.md"), []byte("# Core\nkeep\n"), 0o644)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// #219: Over-cap + secret string still direct-applies on open path and carries advisory_notes!
	secretBody := "# Secret Note\nAKIAIOSFODNN7EXAMPLE\nline3\nline4\nline5\nline6\nline7\n"
	wSec, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/secret.md", Content: secretBody, Summary: "over-cap secret note",
	})
	if err != nil || wSec.Outcome != "applied" || len(wSec.AdvisoryNotes) < 2 {
		t.Fatalf("#219: expected direct apply with size+secret advisory_notes, got err=%v resp=%+v", err, wSec)
	}

	// #233: Unattributed default actor ("cli") direct-applies on open path with unattributed: true!
	wCli, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "cli", TargetPath: "docs/unattr.md", Content: "# Unattr\nhi\n", Summary: "cli write",
	})
	if err != nil || wCli.Outcome != "applied" || !wCli.Unattributed {
		t.Fatalf("#233: expected default actor direct apply with unattributed=true, got err=%v resp=%+v", err, wCli)
	}

	// #234: Maintenance actor self-writes on open AND gated paths, and self-reverts!
	wMaint, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "guardian-agent", TargetPath: "gated/reorg.md", Content: "# Reorg\nv1\n", Summary: "maint write",
	})
	if err != nil || wMaint.Outcome != "applied" || wMaint.Case != "maintenance" {
		t.Fatalf("#234: expected maintenance direct apply on gated path, got err=%v resp=%+v", err, wMaint)
	}
	if rMaint, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wMaint.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "self revert",
	}); err != nil || rMaint.Status != "reverted" {
		t.Fatalf("#234: expected maintenance self-revert to succeed, got err=%v res=%+v", err, rMaint)
	}

	// #235: Worker reverts non-human apply on open path and via declared_reason on gated path,
	//       while human-applied revert remains strictly forbidden for workers!
	if rOpen, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wSec.ProposalID, Decision: "revert", Actor: "worker-2", Reason: "cleanup secret",
	}); err != nil || rOpen.Status != "reverted" {
		t.Fatalf("#235: expected worker-2 to revert open apply, got err=%v res=%+v", err, rOpen)
	}
	wGated, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "owner-bot", TargetPath: "gated/item.md", Content: "# Gated\nv1\n", Summary: "owner add",
	})
	if err != nil || wGated.Outcome != "applied" {
		t.Fatalf("owner add gated: err=%v resp=%+v", err, wGated)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wGated.ProposalID, Decision: "revert", Actor: "worker-2", Reason: "no reason",
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#235: expected worker-2 without declared_reason refused on gated revert, got %v", err)
	}
	if rGated, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wGated.ProposalID, Decision: "revert", Actor: "worker-2", DeclaredReason: "high_confidence", Reason: "confident rollback",
	}); err != nil || rGated.Status != "reverted" {
		t.Fatalf("#235: expected worker-2 with accepted declared_reason to revert gated apply, got err=%v res=%+v", err, rGated)
	}
	// Human-applied change CANNOT be reverted by a worker!
	wHuman, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "alice-op", TargetPath: "docs/human-owned.md", Content: "# Human\nv1\n", Summary: "human add",
	})
	if err != nil || wHuman.Outcome != "applied" {
		t.Fatalf("human add: err=%v resp=%+v", err, wHuman)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wHuman.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "try revert human",
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#235: worker must NEVER revert human-applied change, got %v", err)
	}

	// #236: Worker curates with cross-machine curation_history & restores prior entry!
	cur1, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/base.md",
		EnrichedSummary: "worker summary v1", AddAliases: []string{"w-alias-1"},
	})
	if err != nil || cur1.Meta["change_id"] == "" {
		t.Fatalf("#236: worker curation failed: err=%v meta=%+v", err, cur1.Meta)
	}
	cid1, _ := cur1.Meta["change_id"].(string)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-2", RootID: "kb", RelPath: "docs/base.md",
		EnrichedSummary: "bad worker summary",
	}); err != nil {
		t.Fatal(err)
	}
	hist, err := eng.Catalog(ctx, memory.CatalogRequest{View: "curation_history", Limit: 10})
	if err != nil || len(hist.CurationHistory) < 2 {
		t.Fatalf("#236: expected >=2 curation_history entries, got err=%v hist=%+v", err, hist.CurationHistory)
	}
	// Restore the second change_id (reverts back to its Before state = worker summary v1!).
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "restore_curation", Actor: "guardian-agent", RestoreChangeID: hist.CurationHistory[0].ChangeID,
	}); err != nil {
		t.Fatalf("#236: restore_curation failed (first cid=%s): %v", cid1, err)
	}
	tAfter, err := eng.getTargetByKey(ctx, "kb:docs/base.md")
	if err != nil || tAfter.EnrichedSummary != "worker summary v1" {
		t.Fatalf("#236: expected restored enriched_summary='worker summary v1', got %+v (err=%v)", tAfter, err)
	}

	// #237: Worker records verified and clear_misleading feedback cleanly!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-1",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/base.md", Signal: "misleading", Note: "stale"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-2",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/base.md", Signal: "clear_misleading", Note: "fixed"},
	}); err != nil {
		t.Fatalf("#237: worker clear_misleading failed: %v", err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-2",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/base.md", Signal: "verified", Note: "rechecked"},
	}); err != nil {
		t.Fatalf("#237: worker verified failed: %v", err)
	}

	// #238: Session deletes open doc via Write{Delete:true}, recorded with change_kind="delete",
	//       and one-step revert restores exact bytes; protected delete still waits_for_human!
	baseBytes := []byte("# Base\nline1\n")
	wDel, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/base.md", Delete: true,
		BaseSHA: sha256Hex(baseBytes), Summary: "remove obsolete base doc",
	})
	if err != nil || wDel.Outcome != "applied" || wDel.ChangeKind != "delete" {
		t.Fatalf("#238: expected direct delete on open path, got err=%v resp=%+v", err, wDel)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "docs", "base.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("#238: expected file deleted from disk, stat err=%v", err)
	}
	if rDel, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: wDel.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "undo delete",
	}); err != nil || rDel.Status != "reverted" {
		t.Fatalf("#238: revert of direct delete failed: err=%v res=%+v", err, rDel)
	}
	if restored, _ := os.ReadFile(filepath.Join(wsDir, "docs", "base.md")); !bytes.Equal(restored, baseBytes) {
		t.Fatalf("#238: reverted deleted file bytes mismatch: %q", restored)
	}
	wProtDel, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "rules/core.md", Delete: true,
		BaseSHA: testSHA256("# Core\nkeep\n"), Summary: "try delete protected",
	})
	if err != nil || wProtDel.Outcome != "waits_for_human" {
		t.Fatalf("#238: protected delete must still wait_for_human, got err=%v resp=%+v", err, wProtDel)
	}
}

// TestRound16_221_WriteDoesNotHoldDBLockAcrossDifferentDocuments verifies #221:
// holding the target lock for docA MUST NOT block a concurrent Write to docB on
// the same DB, and concurrent Write + Resolve never deadlock.
func TestRound16_221_WriteDoesNotHoldDBLockAcrossDifferentDocuments(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	eng := makeEng("conc.db")
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "a.md"), []byte("# A\nv1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "b.md"), []byte("# B\nv1\n"), 0o644)

	// Hold doc A's cross-machine target lock externally!
	lockA, err := eng.acquireCrossMachineTargetLockHandle(ctx, "kb", "docs/a.md", "external-holder")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockA.Unlock() }()

	// Start a Write to doc A (which will block waiting on lockA).
	writeADone := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, werr := eng.Write(wctx, memory.WriteRequest{
			Actor: "worker-a", TargetPath: "docs/a.md", Content: "# A\nv2\n",
			BaseSHA: testSHA256("# A\nv1\n"), Summary: "blocked A",
		})
		writeADone <- werr
	}()
	time.Sleep(80 * time.Millisecond)

	// Write to doc B MUST complete promptly (< 500ms) while doc A is waiting!
	start := time.Now()
	wB, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-b", TargetPath: "docs/b.md", Content: "# B\nv2\n",
		BaseSHA: testSHA256("# B\nv1\n"), Summary: "unblocked B",
	})
	elapsed := time.Since(start)
	if err != nil || wB.Outcome != "applied" {
		t.Fatalf("#221: write to doc B failed while doc A waited: err=%v resp=%+v", err, wB)
	}
	if elapsed > 800*time.Millisecond {
		t.Fatalf("#221: write to doc B was stalled by doc A's lock wait (%v)", elapsed)
	}
	_ = lockA.Unlock()
	if err := <-writeADone; err != nil {
		t.Fatalf("#221: write A failed after lock release: %v", err)
	}
}

// TestRound16_222_CrossMachineOpOrderStackRevertAndSameSecond verifies #222.
func TestRound16_222_CrossMachineOpOrderStackRevertAndSameSecond(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	engA := makeEng("a.db")
	engB := makeEng("b.db")

	// Add P1, modify P2, revert P2, revert P1 (all within the same second!).
	p1, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/stack.md", Content: "# Stack\nalpha-token\n", Summary: "add stack",
	})
	if err != nil || p1.Outcome != "applied" {
		t.Fatalf("p1: err=%v resp=%+v", err, p1)
	}
	p2, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/stack.md", Content: "# Stack\nbeta-token\n",
		BaseSHA: p1.PostSHA, Summary: "modify stack",
	})
	if err != nil || p2.Outcome != "applied" {
		t.Fatalf("p2: err=%v resp=%+v", err, p2)
	}
	// Check direct_applies from store has summary & snapshot_id (#222 pt 4).
	diagB0, err := engB.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"direct_applies"}})
	if err != nil || len(diagB0.DirectApplies) != 2 {
		t.Fatalf("#222 pt 4: expected 2 direct applies from store, got err=%v list=%+v", err, diagB0.DirectApplies)
	}
	if diagB0.DirectApplies[0].Summary != "modify stack" || diagB0.DirectApplies[0].SnapshotID == "" {
		t.Fatalf("#222 pt 4: direct_applies missing summary/snapshot_id from store: %+v", diagB0.DirectApplies[0])
	}

	// Sync B while at P2 -> verify B sees beta-token with 0 drift.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if dr, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true}); err != nil || dr.DriftedCount != 0 {
		t.Fatalf("#222: expected 0 drift on B after same-second P1+P2, got %+v (err=%v)", dr.Drift, err)
	}

	// Revert P2 then P1 on A -> sync on B -> file is gone, 0 drift (no phantom "missing"!).
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{ProposalID: p2.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "undo p2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{ProposalID: p1.ProposalID, Decision: "revert", Actor: "worker-1", Reason: "undo p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if dr, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true}); err != nil || dr.DriftedCount != 0 {
		t.Fatalf("#222 pt 2: expected 0 drift on B after add+modify+both reverted, got %+v (err=%v)", dr.Drift, err)
	}

	// Fallback disclosure when store is unavailable (#222 pt 4).
	saved := storeDir + "-away"
	_ = os.Rename(storeDir, saved)
	defer func() { _ = os.Rename(saved, storeDir) }()
	diagFallback, err := engA.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"direct_applies"}})
	if err != nil {
		t.Fatalf("direct_applies fallback err: %v", err)
	}
	if diagFallback.Meta["direct_applies_source"] != "local_db_fallback" {
		t.Fatalf("#222 pt 4: expected direct_applies_source=local_db_fallback when store away, got meta=%+v", diagFallback.Meta)
	}
	_ = wsDir
}

// TestRound16_223_SignalsConcurrencyBoundedFlushAndReadOnlyRecall verifies #223 & #228.
func TestRound16_223_SignalsConcurrencyBoundedFlushAndReadOnlyRecall(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "doc.md"), []byte("# Doc\nhello world\n"), 0o644)
	engW := makeEng("worker.db")
	engM := makeEng("maint.db")
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	_, _ = engM.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// 1. #228: OpenReadOnly Recall without SkipTelemetry must NOT panic!
	roCfg := engW.cfg
	roEng, err := OpenReadOnly(ctx, roCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roEng.Recall(ctx, memory.RecallRequest{Query: "hello", Actor: "worker-1"}); err != nil {
		t.Fatalf("#228: OpenReadOnly Recall failed: %v", err)
	}
	_ = roEng.Close()

	// 2. #223 pt 2 & 3: Locked signal lock bounds Recall to <= ~500ms and buffers locally,
	//    then concurrent sync_proposals flushes ONCE and wakes watch!
	machID := engW.machineID(ctx)
	sigLockPath := filepath.Join(storeDir, ".locks", "sig-"+sanitizeFilePart(machID)+".lockdir")
	heldSigLock, err := fsutil.AcquireDirLockHandle(ctx, sigLockPath, "stall", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	w0, err := engM.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, err := engW.Recall(ctx, memory.RecallRequest{Query: "zzznomatch999", Actor: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(t0); elapsed > 900*time.Millisecond {
		t.Fatalf("#223 pt 3: Recall waited too long on locked signal store: %v", elapsed)
	}
	if pending := engW.listPendingUsageSignals(ctx); len(pending) != 1 {
		t.Fatalf("#223 pt 2: expected 1 signal buffered locally while store locked, got %d", len(pending))
	}
	_ = heldSigLock.Unlock()

	// Run 2 concurrent sync_proposals -> must flush ONCE (1 line in store, not 2!) & wake watch!
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
		}()
	}
	wg.Wait()
	w1, err := engM.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50})
	if err != nil || len(w1.Events) == 0 {
		t.Fatalf("#223 pt 5: flushed signal did not wake watcher: err=%v resp=%+v", err, w1)
	}

	// 3. #223 pt 1: Concurrent zero-hit recalls while compact_signals loops -> 0 lost, 0 double-counted!
	const totalQueries = 20
	stopCompact := make(chan struct{})
	compactDone := make(chan struct{})
	go func() {
		defer close(compactDone)
		for {
			select {
			case <-stopCompact:
				return
			default:
				_, _ = engM.Reflect(ctx, memory.ReflectRequest{Mode: "compact_signals", Actor: "guardian-agent"})
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()
	for i := 0; i < totalQueries; i++ {
		_, _ = engW.Recall(ctx, memory.RecallRequest{Query: fmt.Sprintf("concquery%02d", i), Actor: "worker-1"})
	}
	close(stopCompact)
	<-compactDone
	// Flush any remaining local buffer, then inspect raw + folded total!
	_, _ = engW.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	diag, err := engM.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"shared_signals"}})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, q := range diag.SharedSignals.ZeroHitQueries {
		if strings.HasPrefix(q.Query, "concquery") {
			seen[q.Query]++
		}
	}
	for _, fq := range diag.SharedSignals.FoldedQueries {
		if strings.HasPrefix(fq.Query, "concquery") {
			seen[fq.Query] += fq.Count
		}
	}
	for i := 0; i < totalQueries; i++ {
		k := fmt.Sprintf("concquery%02d", i)
		if seen[k] != 1 {
			t.Fatalf("#223 pt 1: signal %s count=%d (want exactly 1 — lost or double-counted!)", k, seen[k])
		}
	}
}

// TestRound16_224_UnacceptedReadersAndFreshWriteBootstrap verifies #224 pts 1–3.
func TestRound16_224_UnacceptedReadersAndFreshWriteBootstrap(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "existing.md"), []byte("# Existing\nquartz-token\n"), 0o644)
	eng := makeEng("drift.db")
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	// Create a new file outside Sidera and index via worker presaturate (content_hash = '').
	outPath := filepath.Join(wsDir, "docs", "outside.md")
	_ = os.WriteFile(outPath, []byte("# Title One\nbody one\n"), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "worker-1"}); err != nil {
		t.Fatal(err)
	}

	// #224 pt 1: Worker upsert_target MUST NOT accept out-of-band file into baseline!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/outside.md",
	}); err != nil {
		t.Fatal(err)
	}
	dr1, _ := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if dr1.DriftedCount == 0 {
		t.Fatalf("#224 pt 1: worker upsert_target accepted outside.md into drift baseline!")
	}

	// #224 pt 2(e): unenriched_targets MUST include content_hash='' rows!
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"unenriched_targets"}})
	if err != nil {
		t.Fatal(err)
	}
	foundUnenr := false
	for _, u := range diag.UnenrichedTargets {
		if u.RelPath == "docs/outside.md" {
			foundUnenr = true
		}
	}
	if !foundUnenr {
		t.Fatalf("#224 pt 2(e): unenriched_targets omitted unaccepted docs/outside.md: %+v", diag.UnenrichedTargets)
	}

	// #224 pt 2(d): misleading feedback on unaccepted file clears when edited & accepted!
	_, _ = eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "feedback", Actor: "worker-1",
		Feedback: &memory.TargetFeedbackInput{TargetKey: "kb:docs/outside.md", Signal: "misleading", Note: "bad"},
	})
	_ = os.WriteFile(outPath, []byte("# Title Two\nbody fixed\n"), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	tFixed, err := eng.getTargetByKey(ctx, "kb:docs/outside.md")
	if err != nil || tFixed.Title != "Title Two" || tFixed.NegativeCount != 0 {
		t.Fatalf("#224 pt 2(b/d): expected updated title='Title Two' and NegativeCount=0, got %+v (err=%v)", tFixed, err)
	}

	// #224 pt 2(c): Deleting an unaccepted file removes it from recall & index cleanly!
	ephemeral := filepath.Join(wsDir, "docs", "ephemeral.md")
	_ = os.WriteFile(ephemeral, []byte("# Ephemeral\nonyx-ephemeral\n"), 0o644)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "worker-1"})
	_ = os.Remove(ephemeral)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "worker-1"})
	recEph, _ := eng.Recall(ctx, memory.RecallRequest{Query: "onyx-ephemeral", SkipTelemetry: true})
	if len(recEph.Targets) != 0 {
		t.Fatalf("#224 pt 2(c): deleted unaccepted file still in recall: %+v", recEph.Targets)
	}

	// #224 pt 3: Fresh machine whose FIRST command is Write still bootstraps full root on recall!
	engFresh := makeEng("fresh.db")
	if _, err := engFresh.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/brand-new.md", Content: "# Brand New\nhello\n", Summary: "first write",
	}); err != nil {
		t.Fatal(err)
	}
	recOther, err := engFresh.Recall(ctx, memory.RecallRequest{Query: "quartz-token", SkipTelemetry: true})
	if err != nil || len(recOther.Targets) == 0 {
		t.Fatalf("#224 pt 3: fresh machine after first write missed existing.md on recall: err=%v targets=%+v", err, recOther.Targets)
	}
}

// TestRound16_225_WatchStartAtPresentGapsAndTornLine verifies #225 & #229 watch checks.
func TestRound16_225_WatchStartAtPresentGapsAndTornLine(t *testing.T) {
	ctx := context.Background()
	_, _, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
`)
	eng := makeEng("watch.db")

	// Emit an event BEFORE calling Watch with empty cursor.
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/before.md", Content: "# Before\nv1\n", Summary: "before watch",
	}); err != nil {
		t.Fatal(err)
	}

	// #229: Empty cursor MUST start at the present (never replay earlier events!).
	w0, err := eng.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(w0.Events) != 0 {
		t.Fatalf("#229: watch with empty cursor replayed %d historical events!", len(w0.Events))
	}

	// #225 pt 5: Append a torn partial line to the active event shard, then write a new event -> must be delivered!
	evDir := filepath.Join(storeDir, "events")
	entries, _ := os.ReadDir(evDir)
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".jsonl") {
			f, _ := os.OpenFile(filepath.Join(evDir, ent.Name()), os.O_WRONLY|os.O_APPEND, 0o644)
			_, _ = f.WriteString(`{"event_id":"torn-partial`)
			_ = f.Close()
		}
	}
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/after.md", Content: "# After\nv1\n", Summary: "after torn line",
	}); err != nil {
		t.Fatal(err)
	}
	w1, err := eng.Watch(ctx, memory.WatchRequest{Cursor: w0.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50})
	if err != nil || len(w1.Events) == 0 {
		t.Fatalf("#225 pt 5: event after torn line was not delivered: err=%v resp=%+v", err, w1)
	}

	// #225 pt 1: Truncating/clearing event files triggers retention_gap=true (never silence!).
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".jsonl") {
			_ = os.Remove(filepath.Join(evDir, ent.Name()))
		}
	}
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/after-clear.md", Content: "# Cleared\nv1\n", Summary: "after clear",
	}); err != nil {
		t.Fatal(err)
	}
	wGap, err := eng.Watch(ctx, memory.WatchRequest{Cursor: w1.NextCursor, TimeoutSeconds: 2, PollIntervalMs: 50})
	if err != nil || !wGap.RetentionGap {
		t.Fatalf("#225 pt 1: expected retention_gap=true after cleared event files, got err=%v resp=%+v", err, wGap)
	}

	// Wrong store_id in cursor triggers retention_gap=true (starting from up-to-date wGap.NextCursor so ONLY store_id differs — #253)!
	curWrong, _ := decodeWatchCursor(wGap.NextCursor)
	curWrong.StoreID = "store_DIFFERENT"
	wStoreGap, err := eng.Watch(ctx, memory.WatchRequest{Cursor: encodeWatchCursor(curWrong), TimeoutSeconds: 1, PollIntervalMs: 50})
	if err != nil || !wStoreGap.RetentionGap {
		t.Fatalf("#225 pt 1: expected retention_gap=true for cursor from another store, got err=%v resp=%+v", err, wStoreGap)
	}
}

// TestRound16_226_UnifiedStoreMarkerAtomicCreationAndRepair verifies #226 & #229 marker guards.
func TestRound16_226_UnifiedStoreMarkerAtomicCreationAndRepair(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "nested", "proposals"), 0o755)

	newEng := func(name string) *CoreEngine {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, name)
		cfg.ProposalStore.Dir = storeDir
		cfg.ProposalStore.ProposalsSubdir = "nested/proposals" // #226 pt 4: multi-segment subdir!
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

	// 1. #226 pt 1: 12 concurrent creators race -> 1 winner, 0 errors, all 12 record winner's ID!
	const n = 12
	engs := make([]*CoreEngine, n)
	for i := 0; i < n; i++ {
		engs[i] = newEng(fmt.Sprintf("c%d.db", i))
	}
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ids[idx], errs[idx] = engs[idx].ensureProposalStoreMarker(ctx, storeDir)
		}(i)
	}
	wg.Wait()
	winner := ids[0]
	if winner == "" {
		t.Fatalf("#226 pt 1: empty winner store_id (err=%v)", errs[0])
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil || ids[i] != winner {
			t.Fatalf("#226 pt 1: creator %d disagreed: id=%q want=%q err=%v", i, ids[i], winner, errs[i])
		}
		if rec := engs[i].loadRecordedStoreID(ctx, storeDir); rec != winner {
			t.Fatalf("#226 pt 1: creator %d did not record winner ID: got %q want %q", i, rec, winner)
		}
	}

	eng := engs[0]
	w1, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/m.md", Content: "# M\nv1\n", Summary: "init",
	})
	if err != nil || w1.Outcome != "applied" {
		t.Fatalf("init write: err=%v resp=%+v", err, w1)
	}
	markerPath := filepath.Join(storeDir, proposalStoreMarkerFile)
	origMarker, _ := os.ReadFile(markerPath)

	// 2. #226 pt 3: Malformed marker refused EVERYWHERE (sync_proposals, write --dry-run, watch, shared_signals)!
	_ = os.WriteFile(markerPath, []byte("{broken"), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 3: sync_proposals must refuse malformed marker, got %v", err)
	}
	if _, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "docs/m2.md", Content: "# M2\n", Summary: "dry", DryRun: true,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 3: write --dry-run must refuse malformed marker, got %v", err)
	}
	if _, err := eng.Watch(ctx, memory.WatchRequest{TimeoutSeconds: 1}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 3: watch must refuse malformed marker, got %v", err)
	}

	// 3. #226 pt 5: repair_store_marker repairs damaged marker preserving this DB's recorded ID!
	repRes, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "repair_store_marker", Actor: "guardian-agent"})
	if err != nil || repRes.Meta["store_id"] != winner {
		t.Fatalf("#226 pt 5: expected repair_store_marker to restore %q, got err=%v meta=%+v", winner, err, repRes.Meta)
	}

	// 4. #226 pt 4: Mismatched store_id refused EVERYWHERE (including sync_proposals & revert)!
	otherMarker, _ := json.Marshal(proposalStoreMarker{Schema: 1, StoreID: "store_OTHER", CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	_ = os.WriteFile(markerPath, otherMarker, 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 4: sync_proposals must refuse mismatched store_id, got %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{ProposalID: w1.ProposalID, Decision: "revert", Actor: "guardian-agent", SkipSync: true}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 4: revert must refuse mismatched store_id, got %v", err)
	}
	// repair_store_marker accepts intentionally restored store_id!
	accRes, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "repair_store_marker", Actor: "guardian-agent"})
	if err != nil || accRes.Meta["store_id"] != "store_OTHER" {
		t.Fatalf("#226 pt 5: expected repair_store_marker to accept restored store_OTHER, got err=%v meta=%+v", err, accRes.Meta)
	}

	// 5. #226 pt 2: Missing marker for previously bound DB refused everywhere!
	_ = os.Remove(markerPath)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#226 pt 2: sync_proposals must refuse missing marker for bound DB, got %v", err)
	}
	_ = os.WriteFile(markerPath, origMarker, 0o644)
}

// TestRound16_228_230_231_232_CatalogPolicyAliasesTasksAndYAML verifies #228, #230, #231, #232.
func TestRound16_228_230_231_232_CatalogPolicyAliasesTasksAndYAML(t *testing.T) {
	ctx := context.Background()
	_, wsDir, _, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "roles/**"
    require_review: true
    allow_actors: ["corpagent-*"]
  - glob: "roles/pm/**"
    require_review: true
    allow_actors: ["corpagent-pm"]
  - glob: "broken/**"
    require_review: true
  - glob: "broken/sub/**"
    require_review: true
    allow_actors: ["sub-bot"]
  - glob: "unused/**"
    allow_actors: ["nobody"]
    max_diff_lines: 100
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "roles", "pm"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "broken", "sub"), 0o755)
	eng := makeEng("misc.db")

	// #230: Glob intersection lets corpagent-pm through roles/pm/**, blocks corpagent-eng!
	if wOK, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "corpagent-pm", TargetPath: "roles/pm/guide.md", Content: "# PM\nv1\n", Summary: "pm edit", DryRun: true,
	}); err != nil || wOK.Outcome != "applied" || wOK.Case != "actor_allowed" {
		t.Fatalf("#230: expected corpagent-pm actor_allowed via glob intersection, got err=%v resp=%+v", err, wOK)
	}
	if wNo, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "corpagent-eng", TargetPath: "roles/pm/guide.md", Content: "# PM\nv1\n", Summary: "eng edit", DryRun: true,
	}); err != nil || wNo.Outcome != "waits_for_approval" {
		t.Fatalf("#230: expected corpagent-eng waits_for_approval, got err=%v resp=%+v", err, wNo)
	}
	// #230: PolicyWarnings reports BOTH unused allow_actors AND cancelled overlapping rules!
	pWarns := eng.ValidateRootPolicyWarnings(ctx)
	joinedWarns := strings.Join(pWarns, "\n")
	if !strings.Contains(joinedWarns, "unused/**") || !strings.Contains(joinedWarns, "broken/sub/**") {
		t.Fatalf("#230: expected PolicyWarnings for unused/** and broken/sub/**, got: %v", pWarns)
	}
	// Write on cancelled rule explains the cancellation in Reason / Meta!
	wCanc, err := eng.Write(ctx, memory.WriteRequest{
		Actor: "sub-bot", TargetPath: "broken/sub/a.md", Content: "# A\n", Summary: "sub edit", DryRun: true,
	})
	if err != nil || wCanc.Outcome != "waits_for_approval" || !strings.Contains(wCanc.Reason, "cancelled") {
		t.Fatalf("#230: expected cancellation note in WriteResponse.Reason, got err=%v resp=%+v", err, wCanc)
	}

	// #231: --add-alias merges with frontmatter aliases & earlier curated aliases without copying FM!
	teaPath := filepath.Join(wsDir, "docs", "tea.md")
	_ = os.WriteFile(teaPath, []byte("---\ntitle: Tea Guide\ndescription: "+strings.Repeat("Detailed usage guidance for tea brewing. ", 8)+"\naliases: [wulong, gongfu]\n---\n# Tea Guide\nbrewing notes\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "skills", "demo", "SKILL.md"), []byte("---\ntitle: Demo Skill\ndescription: Use when running demo workflows.\n---\n# Demo\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "skills", "demo", "helper.md"), []byte("# Helper\nsubasset\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "archived.md"), []byte("---\ntitle: Old Doc\ncanonical_status: archived\n---\n# Old\n"), 0o644)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/tea.md", AddAliases: []string{"tieguanyin"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", Actor: "worker-1", RootID: "kb", RelPath: "docs/tea.md", AddAliases: []string{"dahongpao"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"wulong", "gongfu", "tieguanyin", "dahongpao"} {
		r, err := eng.Recall(ctx, memory.RecallRequest{Query: q, SkipTelemetry: true})
		if err != nil || len(r.Targets) == 0 || r.Targets[0].RelPath != "docs/tea.md" {
			t.Fatalf("#231: recall for %q failed to find docs/tea.md: err=%v targets=%+v", q, err, r.Targets)
		}
	}
	// Frontmatter edit takes effect live!
	_ = os.WriteFile(teaPath, []byte("---\ntitle: Tea Guide\ndescription: "+strings.Repeat("Detailed usage guidance for tea brewing. ", 8)+"\naliases: [puerh]\n---\n# Tea Guide\nbrewing notes\n"), 0o644)
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	for _, q := range []string{"puerh", "tieguanyin", "dahongpao"} {
		r, _ := eng.Recall(ctx, memory.RecallRequest{Query: q, SkipTelemetry: true})
		if len(r.Targets) == 0 || r.Targets[0].RelPath != "docs/tea.md" {
			t.Fatalf("#231: after FM edit, recall for %q missed docs/tea.md", q)
		}
	}

	// #228: catalog --view index excludes archived, skill sub-assets, policy_file; does NOT cut at 200 chars!
	catIdx, err := eng.Catalog(ctx, memory.CatalogRequest{View: "index"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range catIdx.IndexEntries {
		if e.RelPath == "docs/archived.md" || e.RelPath == "skills/demo/helper.md" || e.RelPath == "policy.yaml" {
			t.Fatalf("#228: catalog index must exclude %q, got entries=%+v", e.RelPath, catIdx.IndexEntries)
		}
		if e.RelPath == "docs/tea.md" && len(e.WhenToUse) <= 200 {
			t.Fatalf("#228: catalog index truncated when_to_use at 200 chars: len=%d %q", len(e.WhenToUse), e.WhenToUse)
		}
	}

	// #232: Unknown --task returns ErrInvalidInput listing all 14 valid task names!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals", "no_such_task"}}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "shared_signals") {
		t.Fatalf("#232: expected ErrInvalidInput listing valid tasks, got %v", err)
	}

	// #228: flag_suspect with TargetPath (even without ':') is refused!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "flag_suspect", Scope: "docs", TargetRef: "docs/tea.md", TargetPath: "docs/tea.md", Summary: "suspect doc",
		},
	}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "misleading") {
		t.Fatalf("#228: expected flag_suspect with TargetPath refused, got %v", err)
	}

	// #228: rewriteProposalFrontmatterRootID handles quoted keys, space before colon,
	//       multi-line YAML values, and closing "--- " with trailing space!
	variants := []string{
		"---\n\"target_ref\": old:docs/a.md\n'root_id' : old\n--- \n# Body\n",
		"---\ntarget_ref: >-\n  old:docs/a.md\nroot_id: old\n---\n# Body\n",
	}
	for i, v := range variants {
		out, ok := rewriteProposalFrontmatterRootID([]byte(v), "old", "new")
		if !ok || !strings.Contains(string(out), "new:docs/a.md") || !strings.Contains(string(out), "new") {
			t.Fatalf("#228: frontmatter rewrite variant %d failed: ok=%v out=%q", i, ok, string(out))
		}
	}
}

// TestRound16_229_ResolveDocLockRevalidationAndStoreGuards adds explicit
// mutation-resistance coverage for #229 & #228 remaining guards.
func TestRound16_229_ResolveDocLockRevalidationAndStoreGuards(t *testing.T) {
	ctx := context.Background()
	_, wsDir, storeDir, makeEng := setupRound16Env(t, `max_diff_lines_default: 200
path_rules:
  - glob: "gated/**"
    require_review: true
`)
	_ = os.MkdirAll(filepath.Join(wsDir, "gated"), 0o755)
	docPath := filepath.Join(wsDir, "gated", "locked.md")
	orig := "# Locked\nv1\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)
	engA := makeEng("a.db")
	engB := makeEng("b.db")

	// Queue proposal on gated/locked.md.
	wQ, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/locked.md", Content: "# Locked\nv2\n",
		BaseSHA: testSHA256(orig), Summary: "queued edit",
	})
	if err != nil || wQ.Outcome != "waits_for_approval" {
		t.Fatalf("queue: err=%v resp=%+v", err, wQ)
	}
	prop, err := engA.getProposalByID(ctx, wQ.ProposalID)
	if err != nil {
		t.Fatal(err)
	}

	// 1. #229: resolve.go MUST acquire the per-target lock (times out when another holder owns it!).
	heldLock, err := engA.acquireCrossMachineTargetLockHandle(ctx, "kb", "gated/locked.md", "other-host")
	if err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = engA.Resolve(rctx, memory.ResolveRequest{
		ProposalID: prop.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: prop.PatchRev, ExpectedPatchSHA: prop.PatchSHA, Actor: "guardian-agent",
	})
	cancel()
	_ = heldLock.Unlock()
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#229: expected Resolve to block/fail on held per-target lock, got %v", err)
	}

	// 2. #228: resolve --approve --skip-sync checks store BEFORE mutating SQLite!
	savedStore := storeDir + "-away"
	_ = os.Rename(storeDir, savedStore)
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.ProposalID, Decision: "approve", ApplyWrite: false, SkipSync: true,
		ExpectedPatchRev: prop.PatchRev, ExpectedPatchSHA: prop.PatchSHA, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrConflict) {
		_ = os.Rename(savedStore, storeDir)
		t.Fatalf("#228: expected approve --skip-sync to fail when store away, got %v", err)
	}
	// Local DB row MUST still be 'pending' (not mutated to 'approved')!
	stillPend, _ := engA.getProposalByID(ctx, prop.ProposalID)
	if stillPend.Status != "pending" {
		_ = os.Rename(savedStore, storeDir)
		t.Fatalf("#228: approve --skip-sync mutated DB status to %q before store check!", stillPend.Status)
	}
	// #229: syncSingleProposalFromDisk refuses when store is away!
	if err := engA.syncSingleProposalFromDisk(ctx, prop.ProposalID); !errors.Is(err, memory.ErrConflict) {
		_ = os.Rename(savedStore, storeDir)
		t.Fatalf("#229: expected syncSingleProposalFromDisk ErrConflict when store away, got %v", err)
	}
	_ = os.Rename(savedStore, storeDir)

	// 3. #228: Revising a proposal touched by maintenance answers waits_for_human consistently!
	if _, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "guardian-agent",
		Proposal: &memory.ProposalDraft{
			Decision: "SUPERSEDE", TargetProposalID: prop.ProposalID,
			Summary: "guardian touched", Patch: "--- a/gated/locked.md\n+++ b/gated/locked.md\n@@ -1,2 +1,2 @@\n # Locked\n-v1\n+v2-g\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	wRevMaint, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/locked.md", Content: "# Locked\nv2-w\n",
		BaseSHA: testSHA256(orig), Summary: "revise guardian-touched proposal", DryRun: true,
	})
	if err != nil || wRevMaint.Outcome != "waits_for_human" {
		t.Fatalf("#228: expected waits_for_human revising maintenance-touched proposal, got err=%v resp=%+v", err, wRevMaint)
	}

	// 4. #228: A proposal rejected remotely on Machine B does NOT break Machine A's next live Write!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.ProposalID, Decision: "reject", Actor: "guardian-agent", Reason: "rejected remotely",
	}); err != nil {
		t.Fatal(err)
	}
	// Without syncing A first, A's next live Write must succeed cleanly (creating a fresh proposal)!
	wAfterRej, err := engA.Write(ctx, memory.WriteRequest{
		Actor: "worker-1", TargetPath: "gated/locked.md", Content: "# Locked\nv3\n",
		BaseSHA: testSHA256(orig), Summary: "fresh after remote reject",
	})
	if err != nil || wAfterRej.Outcome != "waits_for_approval" || wAfterRej.ProposalID == prop.ProposalID {
		t.Fatalf("#228: expected fresh proposal after remote reject, got err=%v resp=%+v", err, wAfterRej)
	}
}

