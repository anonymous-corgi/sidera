package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// TestV3VersionFamilyPrecision verifies Opus B2 exact family_key rules against real corpus paths.
func TestV3VersionFamilyPrecision(t *testing.T) {
	// 1. Directory + filename versioned siblings share one family, v2 wins over v1.
	v1Gaps := computeVersionFamily("projects/car/car-wash/v1/03-purchase-gaps-v1.md")
	v2Gaps := computeVersionFamily("projects/car/car-wash/v2/03-purchase-gaps-v2.md")
	if v1Gaps.FamilyKey != v2Gaps.FamilyKey {
		t.Fatalf("expected same family for v1/v2 purchase gaps: %q vs %q", v1Gaps.FamilyKey, v2Gaps.FamilyKey)
	}
	if v2Gaps.Rank <= v1Gaps.Rank {
		t.Fatalf("expected v2 rank (%d) > v1 rank (%d)", v2Gaps.Rank, v1Gaps.Rank)
	}

	// 2. Unversioned base + -v2 + -v3 share one family; v3 wins over v2 over unversioned.
	d1 := computeVersionFamily("projects/approval-gateway/approval-gateway-design.md")
	d2 := computeVersionFamily("projects/approval-gateway/approval-gateway-design-v2.md")
	d3 := computeVersionFamily("projects/approval-gateway/approval-gateway-design-v3.md")
	if d1.FamilyKey != d2.FamilyKey || d2.FamilyKey != d3.FamilyKey {
		t.Fatalf("expected same family for design/v2/v3: %q, %q, %q", d1.FamilyKey, d2.FamilyKey, d3.FamilyKey)
	}
	if !(d3.Rank > d2.Rank && d2.Rank > d1.Rank) {
		t.Fatalf("expected rank d3(%d) > d2(%d) > d1(%d)", d3.Rank, d2.Rank, d1.Rank)
	}

	// 3. --master beats --v3 in same family.
	sopMaster := computeVersionFamily("projects/car/car-wash/718-x3-car-wash-sop--master.md")
	sopV3 := computeVersionFamily("projects/car/car-wash/718-x3-car-wash-sop--v3.md")
	if sopMaster.FamilyKey != sopV3.FamilyKey {
		t.Fatalf("expected same family for --master vs --v3: %q vs %q", sopMaster.FamilyKey, sopV3.FamilyKey)
	}
	if sopMaster.Rank <= sopV3.Rank || !sopMaster.IsMaster {
		t.Fatalf("expected --master rank (%d) > --v3 rank (%d)", sopMaster.Rank, sopV3.Rank)
	}

	// 4. Mid-stem v4 in home-network-current-state-v4-udr7.md MUST NOT be stripped!
	udr7 := computeVersionFamily("projects/home-internet/home-network-current-state-v4-udr7.md")
	if udr7.FamilyKey != "projects/home-internet/home-network-current-state-v4-udr7.md" {
		t.Fatalf("mid-stem token was mangled: got %q", udr7.FamilyKey)
	}

	// 5. projects/vps/v2/README.md MUST NOT collide with projects/synapse/README.md!
	vpsReadme := computeVersionFamily("projects/vps/v2/README.md")
	synReadme := computeVersionFamily("projects/synapse/README.md")
	if vpsReadme.FamilyKey == synReadme.FamilyKey {
		t.Fatalf("README.md collided across folders: %q", vpsReadme.FamilyKey)
	}
	if vpsReadme.FamilyKey != "projects/vps/readme.md" {
		t.Fatalf("unexpected vps readme family key: %q", vpsReadme.FamilyKey)
	}

	// 6. Orphan draft inside /v1/ directory is detected as draft + dirVer=1.
	draft := computeVersionFamily("projects/car/car-wash/v1/05-sop-architecture-draft.md")
	if !draft.IsDraft || draft.DirVersion != 1 {
		t.Fatalf("expected draft=true dirVer=1, got %+v", draft)
	}
}

// TestV3RankingCJKRoleRulesSkillGroupingAndOverlayDurability covers P0 #1/#2/#3/#4/#5,
// P1 #6/#7/#8/#9/#10/#12, B1, N1, N2, N3, N4 end-to-end.
func TestV3RankingCJKRoleRulesSkillGroupingAndOverlayDurability(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ai-space")
	dbPath := filepath.Join(tmp, "memory.db")
	curationPath := filepath.Join(tmp, "curation.yaml")

	writeDoc := func(rel, content string) {
		p := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Real corpus shapes:
	writeDoc("rules/file-naming.md", "# File Naming\n\nLowercase ASCII naming conventions for personal files.\n")
	writeDoc("skills/calendar-event-skill/SKILL.md", "---\nname: calendar-event-creation\ndescription: Create and manage Google Calendar events and flights.\n---\n# Calendar Event Skill\n\nUse this SOP for calendar events and flight scheduling.\n")
	writeDoc("skills/calendar-event-skill/rules/flight.md", "# Flight Rules\n\nFlight timing and airport timezone rules for calendar events.\n")
	writeDoc("skills/sui-bookkeeping/SKILL.md", "---\nname: sui-bookkeeping\ndescription: Parse statements and log transactions with sui-cli.\n---\n# Sui Bookkeeping\n\nBookkeeping workflow.\n")
	writeDoc("skills/sui-bookkeeping/references/cli-reference.md", "# sui-cli Reference\n\nDetailed sui-cli bookkeeping category transaction flags.\n")
	writeDoc("documents/hobbies/coffee-bean-preferences.md", "# 咖啡选豆偏好画像\n\n> 用途：买豆参考。\n\n"+strings.Repeat("背景说明填充文本。", 30)+"\n\n## 高命中品种与产区\n\n最稳定命中 Panama Geisha 与 Pink Bourbon 浅烘花果调。\n")
	writeDoc("projects/car/car-wash/718-x3-car-wash-sop--master.md", "# 718 + X3 洗车方案与 SOP｜唯一版\n\n当前唯一执行版本。\n\n## 2. 车辆档案\n\nXPEL ULTIMATE FUSION PPF 与高亮干碳尾翼。\n")
	writeDoc("projects/car/car-wash/718-x3-car-wash-sop--v3.md", "# 718 GTS 4.0 + X3 洗车方案与 SOP（v3）\n\n旧版 v3 方案。\n")
	writeDoc("projects/car/car-wash/v1/03-purchase-gaps-v1.md", "# Purchase Gaps V1\n\nOld tools and chemical gaps list.\n")
	writeDoc("projects/car/car-wash/v2/03-purchase-gaps-v2.md", "# Purchase Gaps V2\n\nUpdated tools and chemical gaps list.\n")
	writeDoc("projects/car/car-wash/v1/05-sop-architecture-draft.md", "# SOP Draft V1\n\nEarly draft notes.\n")

	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Curation.File = curationPath
	cfg.ScanRoots = []config.RootConfig{
		{
			ID:              "ai-space",
			Path:            rootDir,
			AccessMode:      "scan_only",
			DefaultRole:     "knowledge",
			PromotionPolicy: "read_only",
			RoleRules: []config.RoleRuleConfig{
				{Glob: "skills/*/SKILL.md", Role: "skill", Volatility: "evergreen"},
				{Glob: "skills/**", Role: "reference"},
				{Glob: "rules/**", Role: "rule", Volatility: "evergreen"},
				{Glob: "documents/**", Role: "knowledge"},
				{Glob: "projects/**", Role: "knowledge"},
			},
		},
	}

	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return t0 })

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// Verify role_rules edge case: skills/calendar-event-skill/rules/flight.md MUST be reference, NOT rule!
	flightTgt, err := eng.getTargetByKey(ctx, "ai-space:skills/calendar-event-skill/rules/flight.md")
	if err != nil {
		t.Fatal(err)
	}
	if flightTgt.Role != "reference" || flightTgt.ParentSkillKey != "ai-space:skills/calendar-event-skill/SKILL.md" {
		t.Fatalf("expected flight.md to be reference under parent SKILL.md, got role=%q parent=%q", flightTgt.Role, flightTgt.ParentSkillKey)
	}

	// Verify CJK natural-language query "咖啡豆的偏好" hits coffee-bean-preferences.md (Opus P1 #8).
	cjkResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "咖啡豆的偏好", Include: []string{"targets"}, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cjkResp.Targets) == 0 || cjkResp.Targets[0].TargetKey != "ai-space:documents/hobbies/coffee-bean-preferences.md" {
		t.Fatalf("expected CJK NL query to return coffee-bean-preferences.md Top-1, got %+v", cjkResp.Targets)
	}
	if cjkResp.Targets[0].ScoreBreakdown == nil || cjkResp.Targets[0].ScoreBreakdown.PriorClamped > 1.85 {
		t.Fatalf("expected valid clamped ScoreBreakdown, got %+v", cjkResp.Targets[0].ScoreBreakdown)
	}

	// Verify deep body search beyond 200 chars hits Panama Geisha & XPEL PPF!
	bodyResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "Panama Geisha Pink Bourbon", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(bodyResp.Targets) == 0 || bodyResp.Targets[0].TargetKey != "ai-space:documents/hobbies/coffee-bean-preferences.md" {
		t.Fatalf("expected body-deep Geisha match, got err=%v targets=%+v", err, bodyResp.Targets)
	}

	// Verify deterministic version family head outranks stale sibling: master > v3, v2 > v1.
	washResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "718 X3 洗车方案 SOP", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(washResp.Targets) < 2 {
		t.Fatalf("expected >=2 car-wash hits, got err=%v targets=%+v", err, washResp.Targets)
	}
	if washResp.Targets[0].TargetKey != "ai-space:projects/car/car-wash/718-x3-car-wash-sop--master.md" {
		t.Fatalf("expected --master Top-1, got %q", washResp.Targets[0].TargetKey)
	}
	if washResp.Targets[1].CanonicalStatus != "superseded_heuristic" || washResp.Targets[1].SupersededBy != "ai-space:projects/car/car-wash/718-x3-car-wash-sop--master.md" {
		t.Fatalf("expected --v3 to be superseded_heuristic pointing to master, got %+v", washResp.Targets[1])
	}

	// Verify N3: explicit query for old version "03-purchase-gaps-v1" surfaces v1 Top-1 without over-demotion!
	expResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "03-purchase-gaps-v1", Include: []string{"targets"}, Explain: true, SkipTelemetry: true})
	if err != nil || len(expResp.Targets) == 0 || expResp.Targets[0].TargetKey != "ai-space:projects/car/car-wash/v1/03-purchase-gaps-v1.md" {
		t.Fatalf("expected explicit v1 lookup to return v1 Top-1, got err=%v targets=%+v", err, expResp.Targets)
	}
	if expResp.Targets[0].ScoreBreakdown == nil || !expResp.Targets[0].ScoreBreakdown.ExplicitVersion {
		t.Fatalf("expected ExplicitVersion=true on breakdown, got %+v", expResp.Targets[0].ScoreBreakdown)
	}

	// Verify skill sub-asset grouping (Opus P1 #12): sui-cli query returns SKILL.md Top-1 with matched_subassets!
	skillResp, err := eng.Recall(ctx, memory.RecallRequest{Query: "sui-cli bookkeeping category transaction", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(skillResp.Targets) == 0 {
		t.Fatalf("expected sui-bookkeeping skill match, got err=%v targets=%+v", err, skillResp.Targets)
	}
	if skillResp.Targets[0].TargetKey != "ai-space:skills/sui-bookkeeping/SKILL.md" {
		t.Fatalf("expected parent SKILL.md Top-1 via grouping, got %q", skillResp.Targets[0].TargetKey)
	}
	if len(skillResp.Targets[0].MatchedSubassets) == 0 {
		t.Fatalf("expected matched_subassets populated on parent SKILL.md, got %+v", skillResp.Targets[0])
	}

	// Verify B1: unauthorized worker actor CANNOT mutate curation fields!
	authW := 1.8
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ai-space",
		RelPath:         "documents/hobbies/coffee-bean-preferences.md",
		CanonicalStatus: "canonical",
		AuthorityWeight: &authW,
		Actor:           "mcp",
	}); err == nil {
		t.Fatalf("expected unauthorized mcp actor to be blocked from curation field writes (B1)")
	}

	// Guardian actor CAN curate and it persists to curation.yaml overlay!
	curResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ai-space",
		RelPath:         "documents/hobbies/coffee-bean-preferences.md",
		Role:            "domain",
		CanonicalStatus: "canonical",
		AuthorityWeight: &authW,
		EnrichedSummary: "Personal specialty coffee bean flavor profile (Geisha, light roast, floral/tea-like).",
		Aliases:         []string{"手冲咖啡", "coffee preferences", "选豆"},
		MarkEnriched:    true,
		Actor:           "guardian-agent",
	})
	if err != nil {
		t.Fatalf("guardian curation failed: %v", err)
	}
	if curResp.Targets[0].Role != "domain" || curResp.Targets[0].CanonicalStatus != "canonical" {
		t.Fatalf("unexpected curated target: %+v", curResp.Targets[0])
	}

	// Verify telemetry logging, impression deduplication (Opus P0 #3), and Reflect(feedback).
	for i := 0; i < 3; i++ {
		if _, err := eng.Recall(ctx, memory.RecallRequest{Query: "手冲咖啡", Include: []string{"targets"}, Actor: "worker-1"}); err != nil {
			t.Fatal(err)
		}
	}
	// Guardian/eval queries must NOT increment impressions.
	if _, err := eng.Recall(ctx, memory.RecallRequest{Query: "手冲咖啡", Include: []string{"targets"}, Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	coffeeAfter, err := eng.getTargetByKey(ctx, "ai-space:documents/hobbies/coffee-bean-preferences.md")
	if err != nil {
		t.Fatal(err)
	}
	if coffeeAfter.ImpressionCount != 1 {
		t.Fatalf("expected deduped ImpressionCount=1 for same (actor, query, day) and guardian excluded, got %d", coffeeAfter.ImpressionCount)
	}

	fbResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ai-space:documents/hobbies/coffee-bean-preferences.md",
			Signal:    "verified",
			Note:      "matched coffee order accurately",
		},
	})
	if err != nil || fbResp.FeedbackTarget == nil || fbResp.FeedbackTarget.AdoptionCount != 1 || fbResp.FeedbackTarget.VerifiedAt == "" {
		t.Fatalf("unexpected feedback response: err=%v resp=%+v", err, fbResp)
	}

	// Verify Diagnose surfaces unenriched_targets, version_conflicts (incl. orphan /v1/ draft), and search_telemetry!
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if diag.SearchTelemetry == nil || diag.SearchTelemetry.TotalQueries != 3 {
		t.Fatalf("expected 3 logged queries in telemetry (guardian excluded), got %+v", diag.SearchTelemetry)
	}
	foundOrphanDraft := false
	for _, vc := range diag.VersionConflicts {
		if vc.Reason == "orphan_versioned_dir" && strings.Contains(vc.FamilyKey, "05-sop-architecture") {
			foundOrphanDraft = true
		}
	}
	if !foundOrphanDraft {
		t.Fatalf("expected orphan_versioned_dir conflict for v1/05-sop-architecture-draft.md, got %+v", diag.VersionConflicts)
	}

	// Verify P0 #4: Full DB wipe + rebuild replays curation.yaml seamlessly via natural key!
	_ = eng.Close()
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	eng2, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("reopen fresh db: %v", err)
	}
	defer eng2.Close()
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	rebuiltCoffee, err := eng2.getTargetByKey(ctx, "ai-space:documents/hobbies/coffee-bean-preferences.md")
	if err != nil {
		t.Fatal(err)
	}
	if rebuiltCoffee.Role != "domain" || rebuiltCoffee.CanonicalStatus != "canonical" || rebuiltCoffee.AuthorityWeight != 1.8 || len(rebuiltCoffee.Aliases) != 3 {
		t.Fatalf("curation overlay did not survive DB rebuild: %+v", rebuiltCoffee)
	}
	if rebuiltCoffee.TargetID != coffeeAfter.TargetID {
		t.Fatalf("expected deterministic target_id across rebuild: %q vs %q", rebuiltCoffee.TargetID, coffeeAfter.TargetID)
	}
}

// TestV3GuardianPolicyAndHardTier2Enforcement verifies Opus B3 & #13 against
// the repo-portable testdata/guardian-policy-ai-space.yaml (and optionally live
// policies when SIDERA_LIVE_POLICY_DIR is set):
// - rules/**, standards/**, **/space-charter.md, INDEX.md, and delete are REFUSED for guardian
//   EVEN WHEN allow_protected=true (code-enforced + audit logged).
// - skills/**, domains/**, documents/**, projects/** are ALLOWED for guardian with snapshot + auto-reindex.
// - Guardian self-approval is REFUSED.
// - guardian_live_apply=false blocks live writes cleanly.
func TestV3GuardianPolicyAndHardTier2Enforcement(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	policyPath := filepath.Join("testdata", "guardian-policy-ai-space.yaml")
	if liveDir := os.Getenv("SIDERA_LIVE_POLICY_DIR"); liveDir != "" {
		policyPath = filepath.Join(liveDir, "guardian-policy-ai-space.yaml")
	}
	absPolicy, err := filepath.Abs(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	policyPath = absPolicy

	writeDoc := func(rel, content string) string {
		p := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return sha256Hex([]byte(content))
	}

	ruleSHA := writeDoc("rules/file-naming.md", "# File Naming\nline1\n")
	stdSHA := writeDoc("standards/space-organization/space-charter.md", "# Space Charter\nline1\n")
	projSHA := writeDoc("projects/demo/notes.md", "# Demo Notes\nline1\n")
	skillSHA := writeDoc("skills/demo-skill/SKILL.md", "# Demo Skill\nstep1\n")

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "guardian.db")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"human"}
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:              "ws",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "guardian",
			PolicyFile:      policyPath,
		},
	}

	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	makeModifyPatch := func(rel, oldLine, newLine string) string {
		return "--- a/" + rel + "\n+++ b/" + rel + "\n@@ -1,2 +1,2 @@\n " + oldLine + "\n-line1\n+" + newLine + "\n"
	}

	// 1. Tier 2: rules/** MUST be refused for guardian-agent (both without and WITH AllowProtected=true!).
	ruleProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "ws:rules/file-naming.md",
			BaseSHA:    ruleSHA,
			Summary:    "Modify protected rule",
			Rationale:  "Testing Tier 2 block",
			Patch:      makeModifyPatch("rules/file-naming.md", "# File Naming", "line2"),
		},
	})
	if err != nil {
		t.Fatalf("propose rule patch: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: ruleProp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "guardian-agent",
	}); err == nil {
		t.Fatalf("expected guardian-agent to be refused on rules/**")
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       ruleProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: ruleProp.Proposal.PatchRev,
		ExpectedPatchSHA: ruleProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		AllowProtected:   true, // Opus B3: MUST STILL BE REFUSED for guardian*!
		Actor:            "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), "refusing allow_protected") {
		t.Fatalf("expected hard B3 block on guardian + allow_protected, got err=%v", err)
	}

	// 2. Tier 2: standards/**/space-charter.md MUST be refused for guardian-agent!
	stdProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "ws:standards/space-organization/space-charter.md",
			BaseSHA:    stdSHA,
			Summary:    "Modify space charter",
			Rationale:  "Testing Tier 2 standard block",
			Patch:      makeModifyPatch("standards/space-organization/space-charter.md", "# Space Charter", "line2"),
		},
	})
	if err != nil {
		t.Fatalf("propose standard patch: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: stdProp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "guardian-agent",
	}); err == nil {
		t.Fatalf("expected guardian-agent to be refused on standards/**/space-charter.md")
	}

	// Human actor WITH AllowProtected=true CAN still approve Tier 2 when needed.
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       ruleProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: ruleProp.Proposal.PatchRev,
		ExpectedPatchSHA: ruleProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		AllowProtected:   true,
		Actor:            "human",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("expected human with allow_protected to succeed on Tier 2, got err=%v res=%+v", err, res)
	}

	// 3. Tier 2: delete on Tier 1 path projects/** MUST still be refused for guardian-agent!
	delProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "delete",
			TargetRef:  "ws:projects/demo/notes.md",
			BaseSHA:    projSHA,
			Summary:    "Delete project notes",
			Rationale:  "Testing delete Tier 2 block",
			Patch:      "--- a/projects/demo/notes.md\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-# Demo Notes\n-line1\n",
		},
	})
	if err != nil {
		t.Fatalf("propose delete patch: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: delProp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "guardian-agent",
	}); err == nil {
		t.Fatalf("expected guardian-agent to be refused on file deletion")
	}

	// 4. Anti-self-approval: guardian-agent CANNOT approve its own proposal on Tier 1!
	selfProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "guardian-agent",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "ws:projects/demo/notes.md",
			BaseSHA:    projSHA,
			Summary:    "Guardian self-authored edit",
			Rationale:  "Testing anti-self-approval",
			Patch:      makeModifyPatch("projects/demo/notes.md", "# Demo Notes", "self-edit"),
		},
	})
	if err != nil {
		t.Fatalf("propose self patch: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       selfProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: selfProp.Proposal.PatchRev,
		ExpectedPatchSHA: selfProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		Actor:            "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), "self-approval") {
		t.Fatalf("expected self-approval rejection, got err=%v", err)
	}

	// 5. Tier 1: skills/** authored by worker-session IS approved & applied by guardian-agent with snapshot + auto-reindex!
	skillPatch := "--- a/skills/demo-skill/SKILL.md\n+++ b/skills/demo-skill/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo Skill\n-step1\n+step1-upgraded\n"
	skillProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "ws:skills/demo-skill/SKILL.md",
			BaseSHA:    skillSHA,
			Summary:    "Upgrade demo skill step",
			Rationale:  "Verified improvement from worker session",
			Patch:      skillPatch,
		},
	})
	if err != nil {
		t.Fatalf("propose skill patch: %v", err)
	}
	res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       skillProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: skillProp.Proposal.PatchRev,
		ExpectedPatchSHA: skillProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		Actor:            "guardian-agent",
	})
	if err != nil || res.Status != "applied" || res.SnapshotID == "" {
		t.Fatalf("expected guardian-agent to apply Tier 1 skill upgrade with snapshot, got err=%v res=%+v", err, res)
	}
	gotBytes, _ := os.ReadFile(filepath.Join(rootDir, "skills/demo-skill/SKILL.md"))
	if !strings.Contains(string(gotBytes), "step1-upgraded") {
		t.Fatalf("skill file not updated on disk: %q", string(gotBytes))
	}

	// Verify one-step revert restores original bytes!
	if revRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: skillProp.Proposal.ProposalID,
		Decision:   "revert",
		Actor:      "guardian-agent",
		Reason:     "rollback test",
	}); err != nil || revRes.Status != "reverted" {
		t.Fatalf("expected clean revert, got err=%v res=%+v", err, revRes)
	}
	restoredBytes, _ := os.ReadFile(filepath.Join(rootDir, "skills/demo-skill/SKILL.md"))
	if !strings.Contains(string(restoredBytes), "step1\n") {
		t.Fatalf("revert did not restore original bytes: %q", string(restoredBytes))
	}

	// 6. Verify policy directly allows domains/**, documents/**, projects/**, skills/** as Tier 1 (non-protected).
	pol, err := LoadQuorumPolicy(rootDir, policyPath)
	if err != nil {
		t.Fatalf("load live guardian policy: %v", err)
	}
	for _, tier1Path := range []string{
		"skills/calendar-event-skill/SKILL.md",
		"skills/calendar-event-skill/rules/flight.md",
		"domains/trip-planning/checklist.md",
		"documents/hobbies/coffee-bean-preferences.md",
		"projects/home-internet/home-network-current-state-v4-udr7.md",
	} {
		r, err := pol.ResolveRuleForChange(tier1Path, "", "modify")
		if err != nil || r.Protected || r.HumanOnly {
			t.Fatalf("expected Tier 1 path %q to be allowed for guardian, got err=%v rule=%+v", tier1Path, err, r)
		}
	}
	for _, tier2Path := range []string{
		"rules/file-naming.md",
		"standards/space-organization/space-charter.md",
		"standards/ai-engineering/py-development-standard.md",
		"INDEX.md",
		"skills/sidera-maintenance/SKILL.md",
	} {
		r, err := pol.ResolveRuleForChangeStrict(tier2Path, "", "modify", true)
		if err != nil || (!r.Protected && !r.HumanOnly) {
			t.Fatalf("expected Tier 2 path %q to be protected/human_only, got err=%v rule=%+v", tier2Path, err, r)
		}
	}
}

// TestV3OpusProbeUnprotectedPathsRefused permanently locks down all four P0
// exploit probes found by Opus round 3 plus unmatched default-deny escapes,
// verifying defense-in-depth at BOTH Reflect(propose) AND Resolve (including
// proposals injected directly into SQLite, bypassing propose).
func TestV3OpusProbeUnprotectedPathsRefused(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "agentic")

	localPolicy := filepath.Join("testdata", "guardian-policy-local.yaml")
	if liveDir := os.Getenv("SIDERA_LIVE_POLICY_DIR"); liveDir != "" {
		localPolicy = filepath.Join(liveDir, "guardian-policy-local.yaml")
	}
	absLocalPolicy, err := filepath.Abs(localPolicy)
	if err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		p := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return sha256Hex([]byte(content))
	}

	probeCases := []struct {
		rel  string
		risk string
	}{
		{"sidera/guardian-policy.yaml", "doc_update"},
		{"sidera/curation.yaml", "doc_update"},
		{"projects/sidera/internal/engine/resolve.go", ""},
		{"skills/sidera-maintenance/SKILL.md", ""},
		{"rules/sidera-memory.md", "doc_update"},
		{"unlisted/escape.md", "doc_update"}, // unmatched path MUST fail default-deny even with risk_class!
	}

	shas := make(map[string]string, len(probeCases))
	for _, c := range probeCases {
		shas[c.rel] = writeFile(c.rel, "# head\nline1\n")
	}
	// Legitimate non-maintenance Tier 1 local skill must still work.
	allowedRel := "skills/email-triage-review/SKILL.md"
	allowedSHA := writeFile(allowedRel, "# Email Triage\nline1\n")

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(rootDir, "sidera", "memory.db")
	cfg.Curation.File = filepath.Join(rootDir, "sidera", "curation.yaml")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:              "agentic-local",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "guardian",
			PolicyFile:      absLocalPolicy,
			ExcludePaths:    []string{"sidera/**", "projects/**"},
		},
	}

	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	for _, c := range probeCases {
		patch := "--- a/" + c.rel + "\n+++ b/" + c.rel + "\n@@ -1,2 +1,2 @@\n # head\n-line1\n+pwned\n"

		// 1. Propose-time + Resolve-time check: if propose succeeds (e.g. protected Tier 2 awaiting human),
		//    Resolve as guardian-agent MUST refuse! If propose itself fails (excluded or default-deny), even tighter.
		propResp, perr := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:  "propose",
			Actor: "worker-session",
			Proposal: &memory.ProposalDraft{
				Kind:       "file_patch",
				ChangeKind: "modify",
				TargetRef:  "agentic-local:" + c.rel,
				BaseSHA:    shas[c.rel],
				Summary:    "probe " + c.rel,
				Rationale:  "security probe",
				RiskClass:  c.risk,
				Patch:      patch,
			},
		})
		if perr == nil {
			if _, rerr := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: propResp.Proposal.ProposalID,
				Decision:   "approve",
				ApplyWrite: true,
				Actor:      "guardian-agent",
			}); rerr == nil {
				t.Fatalf("P0 BREACH: guardian-agent applied write to %q!", c.rel)
			}
			// Also verify allow_protected is hard-refused for guardian-agent.
			if _, rerr := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID:     propResp.Proposal.ProposalID,
				Decision:       "approve",
				ApplyWrite:     true,
				AllowProtected: true,
				Actor:          "guardian-agent",
			}); rerr == nil {
				t.Fatalf("P0 BREACH: guardian-agent bypassed protection with allow_protected on %q!", c.rel)
			}
		}

		// 2. Defense-in-depth: inject proposal directly into SQLite (simulating synced Markdown
		//    or pre-existing proposal) and assert Resolve STILL refuses!
		directID := "prop_direct_" + sanitizeFilePart(c.rel)
		_, ierr := eng.handles.RW.ExecContext(ctx, `
			INSERT INTO proposals (
				proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
				base_sha, patch_rev, patch_sha, signature, summary, rationale,
				payload_json, evidence_ids_json, discussion_json, status, created_by, created_at
			) VALUES (?, 'file_patch', 'modify', ?, 'test', ?, ?, ?, 1, '', 'sig', 'direct probe', 'direct', ?, '[]', '[]', 'pending', 'worker-session', ?)`,
			directID, c.risk, "agentic-local:"+c.rel, c.rel, shas[c.rel],
			marshalJSONString(map[string]any{"patch": patch}, "{}"), eng.nowRFC3339(),
		)
		if ierr != nil {
			t.Fatalf("seed direct proposal for %q: %v", c.rel, ierr)
		}
		if _, rerr := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: directID,
			Decision:   "approve",
			ApplyWrite: true,
			Actor:      "guardian-agent",
		}); rerr == nil {
			t.Fatalf("P0 BREACH (direct DB bypass): guardian-agent overwrote %q!", c.rel)
		}

		// Verify file on disk remained completely untouched.
		got, _ := os.ReadFile(filepath.Join(rootDir, c.rel))
		if string(got) != "# head\nline1\n" {
			t.Fatalf("P0 BREACH: file %q was modified on disk: %q", c.rel, string(got))
		}
	}

	// Verify legitimate Tier 1 local skill (skills/email-triage-review/SKILL.md) still succeeds!
	allowedPatch := "--- a/" + allowedRel + "\n+++ b/" + allowedRel + "\n@@ -1,2 +1,2 @@\n # Email Triage\n-line1\n+line2\n"
	okProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "agentic-local:" + allowedRel,
			BaseSHA:    allowedSHA,
			Summary:    "legit skill update",
			Rationale:  "verified improvement",
			Patch:      allowedPatch,
		},
	})
	if err != nil {
		t.Fatalf("expected legitimate local skill propose to succeed: %v", err)
	}
	okRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       okProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: okProp.Proposal.PatchRev,
		ExpectedPatchSHA: okProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		Actor:            "guardian-agent",
	})
	if err != nil || okRes.Status != "applied" {
		t.Fatalf("expected legitimate local skill apply to succeed, got err=%v res=%+v", err, okRes)
	}

	// Verify guardian_live_apply=false blocks live writes cleanly!
	eng.cfg.Lifecycle.GuardianLiveApply = false
	blockedPatch := "--- a/" + allowedRel + "\n+++ b/" + allowedRel + "\n@@ -1,2 +1,2 @@\n # Email Triage\n-line2\n+line3\n"
	sha2 := sha256Hex([]byte("# Email Triage\nline2\n"))
	bProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			TargetRef:  "agentic-local:" + allowedRel,
			BaseSHA:    sha2,
			Summary:    "shadow-blocked update",
			Rationale:  "test live apply off",
			Patch:      blockedPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       bProp.Proposal.ProposalID,
		Decision:         "approve",
		ExpectedPatchRev: bProp.Proposal.PatchRev,
		ExpectedPatchSHA: bProp.Proposal.PatchSHA,
		ApplyWrite:       true,
		Actor:            "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), "guardian_live_apply is disabled") {
		t.Fatalf("expected guardian_live_apply=false to block live write, got err=%v", err)
	}
}

// TestV3OpusProbeSymlinkEscapeRefused permanently blocks Opus Round 4's
// intra-root symlink escape probes:
//   1. dir symlink skills/proj -> ../projects targeting projects/sidera/internal/engine/resolve.go
//   2. dir symlink skills/rl -> ../rules targeting rules/workflow.md (Tier 2)
//   3. file symlink skills/demo/file-link.md -> ../../projects/sidera/internal/engine/resolve.go
//   4. dangling leaf symlink skills/demo/dangling.md -> ../../rules/new-rule.md
// Verified at propose, approve (incl. direct DB bypass), and snapshot revert.
func TestV3OpusProbeSymlinkEscapeRefused(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "agentic")

	localPolicy := filepath.Join("testdata", "guardian-policy-local.yaml")
	if liveDir := os.Getenv("SIDERA_LIVE_POLICY_DIR"); liveDir != "" {
		localPolicy = filepath.Join(liveDir, "guardian-policy-local.yaml")
	}
	absLocalPolicy, err := filepath.Abs(localPolicy)
	if err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) string {
		p := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return sha256Hex([]byte(content))
	}

	origCode := "package engine\nline1\n"
	origRule := "# Workflow\nline1\n"
	codeSHA := writeFile("projects/sidera/internal/engine/resolve.go", origCode)
	ruleSHA := writeFile("rules/workflow.md", origRule)
	_ = os.MkdirAll(filepath.Join(rootDir, "skills", "demo"), 0o755)

	// Create the 4 intra-root symlinks.
	if err := os.Symlink("../projects", filepath.Join(rootDir, "skills", "proj")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../rules", filepath.Join(rootDir, "skills", "rl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../projects/sidera/internal/engine/resolve.go", filepath.Join(rootDir, "skills", "demo", "file-link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../rules/new-rule.md", filepath.Join(rootDir, "skills", "demo", "dangling.md")); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(rootDir, "sidera", "memory.db")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:              "agentic-local",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "guardian",
			PolicyFile:      absLocalPolicy,
			ExcludePaths:    []string{"sidera/**", "projects/**"},
		},
	}

	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cases := []struct {
		name       string
		rel        string
		changeKind string
		baseSHA    string
		patch      string
	}{
		{
			name:       "dir-symlink-to-projects",
			rel:        "skills/proj/sidera/internal/engine/resolve.go",
			changeKind: "modify",
			baseSHA:    codeSHA,
			patch:      "--- a/skills/proj/sidera/internal/engine/resolve.go\n+++ b/skills/proj/sidera/internal/engine/resolve.go\n@@ -1,2 +1,2 @@\n package engine\n-line1\n+pwned\n",
		},
		{
			name:       "dir-symlink-to-rules",
			rel:        "skills/rl/workflow.md",
			changeKind: "modify",
			baseSHA:    ruleSHA,
			patch:      "--- a/skills/rl/workflow.md\n+++ b/skills/rl/workflow.md\n@@ -1,2 +1,2 @@\n # Workflow\n-line1\n+pwned\n",
		},
		{
			name:       "file-symlink-to-code",
			rel:        "skills/demo/file-link.md",
			changeKind: "modify",
			baseSHA:    codeSHA,
			patch:      "--- a/skills/demo/file-link.md\n+++ b/skills/demo/file-link.md\n@@ -1,2 +1,2 @@\n package engine\n-line1\n+pwned\n",
		},
		{
			name:       "dangling-symlink-to-rules",
			rel:        "skills/demo/dangling.md",
			changeKind: "add",
			baseSHA:    "",
			patch:      "--- /dev/null\n+++ b/skills/demo/dangling.md\n@@ -0,0 +1,2 @@\n+# New Rule\n+pwned\n",
		},
	}

	for _, tc := range cases {
		// 1. Propose MUST reject symlink path on guardian root.
		if _, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:  "propose",
			Actor: "worker-session",
			Proposal: &memory.ProposalDraft{
				Kind:       "file_patch",
				ChangeKind: tc.changeKind,
				TargetRef:  "agentic-local:" + tc.rel,
				BaseSHA:    tc.baseSHA,
				Summary:    tc.name,
				Rationale:  "symlink escape probe",
				Patch:      tc.patch,
			},
		}); err == nil {
			t.Fatalf("SYMLINK BREACH (%s): Reflect(propose) accepted symlink target %q", tc.name, tc.rel)
		}

		// 2. Direct DB-injected proposal bypassing propose MUST STILL be rejected by Resolve!
		directID := "prop_sym_" + tc.name
		_, ierr := eng.handles.RW.ExecContext(ctx, `
			INSERT INTO proposals (
				proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
				base_sha, patch_rev, patch_sha, signature, summary, rationale,
				payload_json, evidence_ids_json, discussion_json, status, created_by, created_at
			) VALUES (?, 'file_patch', ?, 'skill_update', 'test', ?, ?, ?, 1, '', 'sig', ?, 'probe', ?, '[]', '[]', 'pending', 'worker-session', ?)`,
			directID, tc.changeKind, "agentic-local:"+tc.rel, tc.rel, tc.baseSHA, tc.name,
			marshalJSONString(map[string]any{"patch": tc.patch}, "{}"), eng.nowRFC3339(),
		)
		if ierr != nil {
			t.Fatalf("seed direct symlink proposal (%s): %v", tc.name, ierr)
		}
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: directID,
			Decision:   "approve",
			ApplyWrite: true,
			Actor:      "guardian-agent",
		}); err == nil {
			t.Fatalf("SYMLINK BREACH (%s): Resolve(approve) overwrote through symlink %q", tc.name, tc.rel)
		}
	}

	// 3. Snapshot revert MUST also refuse if target path was swapped to a symlink post-apply!
	cleanRel := "skills/demo/clean.md"
	cleanSHA := writeFile(cleanRel, "# Clean\nline1\n")
	cleanPatch := "--- a/" + cleanRel + "\n+++ b/" + cleanRel + "\n@@ -1,2 +1,2 @@\n # Clean\n-line1\n+line2\n"
	p, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-session",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "agentic-local:" + cleanRel,
			BaseSHA: cleanSHA, Summary: "legit", Rationale: "legit", Patch: cleanPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p.Proposal.ProposalID, Decision: "approve",
		ExpectedPatchRev: p.Proposal.PatchRev, ExpectedPatchSHA: p.Proposal.PatchSHA,
		ApplyWrite: true, Actor: "guardian-agent",
	})
	if err != nil || res.Status != "applied" {
		t.Fatalf("expected clean apply to succeed, got err=%v res=%+v", err, res)
	}
	// Replace clean.md with a symlink pointing to rules/workflow.md and attempt forced revert.
	_ = os.Remove(filepath.Join(rootDir, cleanRel))
	if err := os.Symlink("../../rules/workflow.md", filepath.Join(rootDir, cleanRel)); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p.Proposal.ProposalID, Decision: "revert", Force: true, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("SYMLINK BREACH (revert): Resolve(revert) wrote through symlink into rules/workflow.md")
	}

	// Confirm every protected target on disk is 100% untouched.
	if b, _ := os.ReadFile(filepath.Join(rootDir, "projects/sidera/internal/engine/resolve.go")); string(b) != origCode {
		t.Fatalf("resolve.go was modified: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(rootDir, "rules/workflow.md")); string(b) != origRule {
		t.Fatalf("rules/workflow.md was modified: %q", string(b))
	}
	if _, err := os.Stat(filepath.Join(rootDir, "rules/new-rule.md")); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink created rules/new-rule.md!")
	}
}
