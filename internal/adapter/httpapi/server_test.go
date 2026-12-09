package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/adapter/httpapi"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestValidateListenAuth(t *testing.T) {
	if err := httpapi.ValidateListenAuth("127.0.0.1:8765", ""); err != nil {
		t.Fatalf("loopback without token should be allowed: %v", err)
	}
	if err := httpapi.ValidateListenAuth("0.0.0.0:8765", ""); err == nil {
		t.Fatalf("non-loopback without token must be rejected")
	}
	if err := httpapi.ValidateListenAuth("0.0.0.0:8765", "secret"); err != nil {
		t.Fatalf("non-loopback with token should be allowed: %v", err)
	}
}

func TestHTTPAPIAllSixVerbsAndAdminGate(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "http.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	h := httpapi.NewHandler(eng, httpapi.Options{
		AuthToken:  "user-token",
		AdminToken: "admin-token",
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. /healthz is open without auth.
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	post := func(path, token string, body any) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return r
	}

	// 2. Missing auth rejected.
	rUnauth := post("/v1/catalog", "", memory.CatalogRequest{})
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rUnauth.StatusCode)
	}
	rUnauth.Body.Close()

	// 3. Discover (register_source) -> Record -> Recall -> Catalog -> Reflect(propose).
	rDisc := post("/v1/discover", "user-token", memory.DiscoverRequest{
		Mode: "register_source",
		Source: &memory.SourceSpec{
			SourceID:    "n8n_email_triage",
			Scope:       "domain:email",
			Kind:        "n8n_table",
			Provider:    "n8n",
			Location:    "email_triage_log",
			Description: "Gmail triage log",
			WhenToUse:   "Check email triage rules",
		},
	})
	if rDisc.StatusCode != http.StatusOK {
		t.Fatalf("discover status %d", rDisc.StatusCode)
	}
	rDisc.Body.Close()

	rRec := post("/v1/record", "user-token", memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Scope:   "domain:email",
			Title:   "Newsletter filter",
			Summary: "Archive marketing newsletters automatically.",
		},
	})
	if rRec.StatusCode != http.StatusOK {
		t.Fatalf("record status %d", rRec.StatusCode)
	}
	rRec.Body.Close()

	rRecall := post("/v1/recall", "user-token", memory.RecallRequest{Query: "email"})
	if rRecall.StatusCode != http.StatusOK {
		t.Fatalf("recall status %d", rRecall.StatusCode)
	}
	var recallOut memory.RecallResponse
	_ = json.NewDecoder(rRecall.Body).Decode(&recallOut)
	rRecall.Body.Close()
	if len(recallOut.Sources) != 1 || recallOut.Sources[0].SourceID != "n8n_email_triage" {
		t.Fatalf("expected n8n source over HTTP recall, got %+v", recallOut)
	}

	rProp := post("/v1/reflect", "user-token", memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Kind:      "retire_source",
			Scope:     "domain:email",
			TargetRef: "n8n_email_triage",
			Summary:   "Retire unused table",
			Rationale: "Test resolve auth gate",
		},
	})
	if rProp.StatusCode != http.StatusOK {
		t.Fatalf("reflect propose status %d", rProp.StatusCode)
	}
	var propOut memory.ReflectResponse
	_ = json.NewDecoder(rProp.Body).Decode(&propOut)
	rProp.Body.Close()

	// 4. /v1/resolve MUST reject normal user-token when AdminToken is configured!
	rResDenied := post("/v1/resolve", "user-token", memory.ResolveRequest{
		ProposalID: propOut.Proposal.ProposalID,
		Decision:   "approve",
	})
	if rResDenied.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for user-token on /v1/resolve, got %d", rResDenied.StatusCode)
	}
	rResDenied.Body.Close()

	// 5. /v1/resolve succeeds with admin-token.
	rResOK := post("/v1/resolve", "admin-token", memory.ResolveRequest{
		ProposalID: propOut.Proposal.ProposalID,
		Decision:   "approve",
	})
	if rResOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin-token on /v1/resolve, got %d", rResOK.StatusCode)
	}
	var resOut memory.ResolveResponse
	_ = json.NewDecoder(rResOK.Body).Decode(&resOut)
	rResOK.Body.Close()
	if resOut.Status != "applied" {
		t.Fatalf("expected applied resolve response, got %+v", resOut)
	}

	// 6. Unknown JSON fields (e.g. camelCase dryRun typo) MUST be rejected with 400.
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/resolve", bytes.NewBufferString(`{"mode":"single","dryRun":true}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer admin-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown JSON field dryRun, got %d", badResp.StatusCode)
	}

	// 7. #68: Semantic HTTP error codes: 404 for not found, 409 for conflict/already resolved.
	r404 := post("/v1/record", "user-token", memory.RecordRequest{
		RecordItem: memory.RecordItem{Decision: "REINFORCE", TargetID: "mem_does_not_exist"},
	})
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("#68: expected 404 for nonexistent memory, got %d", r404.StatusCode)
	}
	r404.Body.Close()

	r409 := post("/v1/resolve", "admin-token", memory.ResolveRequest{
		ProposalID: propOut.Proposal.ProposalID,
		Decision:   "approve", // already applied!
	})
	if r409.StatusCode != http.StatusConflict {
		t.Fatalf("#68: expected 409 for already-applied proposal, got %d", r409.StatusCode)
	}
	r409.Body.Close()

	// 8. #153: Validation errors containing the word "conflicts" in text MUST map to 400 (not 409),
	// and archive on unknown memory MUST map to 404.
	rArch404 := post("/v1/record", "user-token", memory.RecordRequest{
		RecordItem: memory.RecordItem{Op: "archive", TargetID: "mem_missing_999"},
	})
	if rArch404.StatusCode != http.StatusNotFound {
		t.Fatalf("#153: expected 404 for archive on unknown memory, got %d", rArch404.StatusCode)
	}
	rArch404.Body.Close()

	rEv400 := post("/v1/reflect", "user-token", memory.ReflectRequest{
		Mode: "evidence",
	})
	if rEv400.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for removed reflect mode=evidence, got %d", rEv400.StatusCode)
	}
	rEv400.Body.Close()

	rKind400 := post("/v1/reflect", "user-token", memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "add",
			Scope:      "global",
			TargetRef:  "n8n_email_triage",
			Summary:    "Mismatch test",
			Patch:      "--- a/foo.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-old\n",
		},
	})
	if rKind400.StatusCode != http.StatusBadRequest {
		t.Fatalf("#153: expected 400 for change_kind_mismatch, got %d", rKind400.StatusCode)
	}
	rKind400.Body.Close()
}

func TestArchReview_HTTPPrivilegeBindingToAdminToken(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "http-priv.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "human_review",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	h := httpapi.NewHandler(eng, httpapi.Options{
		AuthToken:  "user-token",
		AdminToken: "admin-token",
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	post := func(path, token string, body any) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return r
	}

	wsSubDir := filepath.Join(wsDir, "sub")
	_ = os.MkdirAll(wsSubDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsSubDir, "a.md"), []byte("# A\nhello\n"), 0o644)

	// 1. Worker user-token CANNOT spoof guardian-agent on privileged /v1/discover mutations
	//    (including target promotion_policy and ad-hoc presaturate root_paths outside active roots),
	//    while check_drift(scope=...), presaturate(role=...), and presaturate(root_paths) inside an
	//    existing active root or subfolder remain allowed (#177, #186, Re-review P2b).
	for _, req := range []memory.DiscoverRequest{
		{Mode: "upsert_target", RootID: "ws", RelPath: "doc.md", Role: "rule", Actor: "guardian-agent"},
		{Mode: "upsert_target", RootID: "ws", RelPath: "doc.md", PromotionPolicy: "auto", Actor: "guardian-agent"},
		{Mode: "remove_curation", RootID: "ws", RelPath: "doc.md", Actor: "guardian-agent"},
		{Mode: "rename_curation", RootID: "ws", RelPath: "doc.md", RenameTo: "doc2.md", Actor: "guardian-agent"},
		{Mode: "mark_missing", RootID: "ws", RelPath: "doc.md", Actor: "guardian-agent"},
		{Mode: "retire_root", RootID: "ws", Actor: "guardian-agent"},
		{Mode: "register_root", Root: &memory.RootSpec{RootID: "rogue", Path: tmp, AccessMode: "read_write"}, Actor: "guardian-agent"},
		{Mode: "presaturate", RootPaths: []string{tmp}, Actor: "guardian-agent"},
	} {
		r := post("/v1/discover", "user-token", req)
		bodyBytes, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for worker token on privileged discover %q, got %d", req.Mode, r.StatusCode)
		}
		if req.Mode == "presaturate" && !strings.Contains(string(bodyBytes), "registering a new root") {
			t.Fatalf("#186: expected dedicated new-root message on unregistered HTTP presaturate path, got %q", string(bodyBytes))
		}
	}
	for _, req := range []memory.DiscoverRequest{
		{Mode: "check_drift", Scope: "root:ws", Actor: "worker-1"},
		{Mode: "presaturate", Role: "knowledge", Actor: "worker-1"},
		{Mode: "presaturate", RootPaths: []string{wsDir}, Actor: "worker-1"},
		{Mode: "presaturate", RootPaths: []string{wsSubDir}, Actor: "worker-1"},
	} {
		r := post("/v1/discover", "user-token", req)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("#177/#186: expected 200 for worker token on non-privileged discover %+v, got %d", req, r.StatusCode)
		}
	}

	// 2. Worker user-token CANNOT spoof guardian-agent on privileged /v1/reflect mutations
	// (dismiss, feedback verified/clear_misleading), while read-only dismiss.list and adopted remain allowed.
	for _, req := range []memory.ReflectRequest{
		{Mode: "dismiss", Actor: "guardian-agent", Dismiss: &memory.DismissInput{Kind: "zero_hit_query", Key: "foo"}},
		{Mode: "feedback", Actor: "guardian-agent", Feedback: &memory.TargetFeedbackInput{TargetKey: "ws:doc.md", Signal: "verified"}},
		{Mode: "feedback", Actor: "guardian-agent", Feedback: &memory.TargetFeedbackInput{TargetKey: "ws:doc.md", Signal: "clear_misleading"}},
	} {
		r := post("/v1/reflect", "user-token", req)
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for worker token on privileged reflect %+v, got %d", req, r.StatusCode)
		}
	}
	rList := post("/v1/reflect", "user-token", memory.ReflectRequest{
		Mode: "dismiss", Actor: "worker-1", Dismiss: &memory.DismissInput{List: true},
	})
	rList.Body.Close()
	if rList.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for read-only dismiss list with worker token, got %d", rList.StatusCode)
	}

	// 3. Worker user-token CANNOT impersonate human_actors or "human" on any verb (including record batch).
	for _, actor := range []string{"alice-op", "ALICE-OP", "human"} {
		for _, tc := range []struct {
			path string
			body any
		}{
			{"/v1/recall", memory.RecallRequest{Query: "test", Actor: actor}},
			{"/v1/record", memory.RecordRequest{RecordItem: memory.RecordItem{Scope: "docs", Title: "t", Summary: "s", Actor: actor}}},
			{"/v1/record", memory.RecordRequest{Batch: []memory.RecordItem{{Scope: "docs", Title: "t", Summary: "s", Actor: actor}}}},
			{"/v1/discover", memory.DiscoverRequest{Mode: "check_drift", Actor: actor}},
			{"/v1/reflect", memory.ReflectRequest{Mode: "diagnose", Actor: actor}},
		} {
			r := post(tc.path, "user-token", tc.body)
			r.Body.Close()
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for worker token spoofing actor=%q on %s, got %d", actor, tc.path, r.StatusCode)
			}
		}
	}

	// 4. AdminToken is accepted on ALL endpoints and unlocks privileged mutations & human actors.
	rAdminDismiss := post("/v1/reflect", "admin-token", memory.ReflectRequest{
		Mode: "dismiss", Actor: "alice-op", Dismiss: &memory.DismissInput{Kind: "zero_hit_query", Key: "expected-miss", Reason: "ok"},
	})
	rAdminDismiss.Body.Close()
	if rAdminDismiss.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin-token on privileged reflect dismiss, got %d", rAdminDismiss.StatusCode)
	}
	rAdminDisc := post("/v1/discover", "admin-token", memory.DiscoverRequest{
		Mode: "remove_curation", RootID: "ws", RelPath: "nonexistent.md", Actor: "guardian-agent",
	})
	rAdminDisc.Body.Close()
	if rAdminDisc.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin-token on privileged discover remove_curation, got %d", rAdminDisc.StatusCode)
	}
}

func TestArchRereview_P1_3_HTTPWriteCredentialBinding(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "skills"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "rules"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`max_diff_lines_default: 200
path_rules:
  - glob: "docs/**"
    require_review: true
    allow_actors: ["docs-bot"]
    allow_declared_reasons: ["human_approved"]
  - glob: "rules/**"
    protected: true
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "http-write-auth.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
		PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	h := httpapi.NewHandler(eng, httpapi.Options{
		AuthToken:   "shared-worker-token",
		WorkerActor: "shared-worker",
		AdminToken:  "admin-token",
		AdminActor:  "guardian-agent",
		Principals: map[string]httpapi.Principal{
			"docs-bot-token": {Actor: "docs-bot", IsAdmin: false, IsHuman: false},
			"alice-token":    {Actor: "alice-op", IsAdmin: true, IsHuman: true},
		},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	post := func(path, token string, body any) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return r
	}

	// 1. Shared worker token CANNOT spoof a permitted actor ("docs-bot") on /v1/write.
	rSpoof := post("/v1/write", "shared-worker-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/spoof.md", Content: "# Spoof\n", Summary: "spoof", Actor: "docs-bot",
	})
	rSpoof.Body.Close()
	if rSpoof.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when shared worker spoofs docs-bot, got %d", rSpoof.StatusCode)
	}

	// 2. Shared worker token CANNOT self-declare reason="human_approved" to bypass review.
	rHumanClaim := post("/v1/write", "shared-worker-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/claim.md", Content: "# Claim\n", Summary: "claim", Reason: "human_approved",
	})
	rHumanClaim.Body.Close()
	if rHumanClaim.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when non-human credential claims human_approved, got %d", rHumanClaim.StatusCode)
	}

	// 3. Shared worker token with no actor is bound to "shared-worker" -> waits_for_approval on docs/**!
	rWorkerQueue := post("/v1/write", "shared-worker-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/worker.md", Content: "# Worker\n", Summary: "worker doc",
	})
	var workerResp memory.WriteResponse
	_ = json.NewDecoder(rWorkerQueue.Body).Decode(&workerResp)
	rWorkerQueue.Body.Close()
	if rWorkerQueue.StatusCode != http.StatusOK || workerResp.Outcome != "waits_for_approval" {
		t.Fatalf("expected shared worker to queue docs/** write, got status=%d resp=%+v", rWorkerQueue.StatusCode, workerResp)
	}
	// Verify attribution is bound to "shared-worker".
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil || len(cat.Proposals) != 1 || cat.Proposals[0].CreatedBy != "shared-worker" {
		t.Fatalf("expected proposal attributed to shared-worker, got err=%v props=%+v", err, cat.Proposals)
	}

	// 4. Permitted-actor credential ("docs-bot-token") direct-applies docs/** via allow_actors!
	rBotApply := post("/v1/write", "docs-bot-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/bot.md", Content: "# Bot\nhello\n", Summary: "bot direct apply",
	})
	var botResp memory.WriteResponse
	_ = json.NewDecoder(rBotApply.Body).Decode(&botResp)
	rBotApply.Body.Close()
	if rBotApply.StatusCode != http.StatusOK || botResp.Outcome != "applied" || botResp.Case != "actor_allowed" {
		t.Fatalf("expected docs-bot credential to direct-apply via allow_actors, got status=%d resp=%+v", rBotApply.StatusCode, botResp)
	}
	// Permitted-actor credential STILL cannot claim human_approved or spoof another actor.
	rBotHuman := post("/v1/write", "docs-bot-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/bot2.md", Content: "# Bot2\n", Summary: "bad claim", Reason: "human_approved",
	})
	rBotHuman.Body.Close()
	if rBotHuman.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when non-human docs-bot claims human_approved, got %d", rBotHuman.StatusCode)
	}

	// 5. Authenticated human credential ("alice-token") IS permitted to use reason="human_approved"
	//    on docs/** (direct apply attributed to alice-op), while protected rules/** still queues
	//    for explicit human /v1/resolve --allow-protected.
	rHumanDirect := post("/v1/write", "alice-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "docs/human-approved.md", Content: "# Human\napproved\n",
		Summary: "human approved doc", Reason: "human_approved",
	})
	var humanDirectResp memory.WriteResponse
	_ = json.NewDecoder(rHumanDirect.Body).Decode(&humanDirectResp)
	rHumanDirect.Body.Close()
	if rHumanDirect.StatusCode != http.StatusOK || humanDirectResp.Outcome != "applied" || humanDirectResp.Case != "human_approved" {
		t.Fatalf("expected human credential to direct-apply with human_approved, got status=%d resp=%+v", rHumanDirect.StatusCode, humanDirectResp)
	}

	// Protected path queues waits_for_human; non-human guardian admin token CANNOT approve allow_protected,
	// while human alice-token CAN approve allow_protected on /v1/resolve!
	rProtQueue := post("/v1/write", "shared-worker-token", memory.WriteRequest{
		RootID: "ws", TargetPath: "rules/core.md", Content: "# Core Rule\nbe safe\n", Summary: "add core rule",
	})
	var protResp memory.WriteResponse
	_ = json.NewDecoder(rProtQueue.Body).Decode(&protResp)
	rProtQueue.Body.Close()
	if rProtQueue.StatusCode != http.StatusOK || protResp.Outcome != "waits_for_human" {
		t.Fatalf("expected protected rule to wait for human, got status=%d resp=%+v", rProtQueue.StatusCode, protResp)
	}
	catProt, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals", Status: "pending"})
	var protProp memory.Proposal
	for _, p := range catProt.Proposals {
		if p.ProposalID == protResp.ProposalID {
			protProp = p
		}
	}
	// Non-human admin token (bound to guardian-agent) cannot spoof alice-op or approve protected.
	rAdminSpoof := post("/v1/resolve", "admin-token", memory.ResolveRequest{
		ProposalID: protProp.ProposalID, Decision: "approve", ApplyWrite: true, AllowProtected: true,
		ExpectedPatchRev: protProp.PatchRev, ExpectedPatchSHA: protProp.PatchSHA, Actor: "alice-op",
	})
	rAdminSpoof.Body.Close()
	if rAdminSpoof.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when guardian-agent admin token spoofs alice-op on /v1/resolve, got %d", rAdminSpoof.StatusCode)
	}
	// Human credential (alice-token) approves protected path cleanly.
	rHumanResolve := post("/v1/resolve", "alice-token", memory.ResolveRequest{
		ProposalID: protProp.ProposalID, Decision: "approve", ApplyWrite: true, AllowProtected: true,
		ExpectedPatchRev: protProp.PatchRev, ExpectedPatchSHA: protProp.PatchSHA,
	})
	var resOut memory.ResolveResponse
	_ = json.NewDecoder(rHumanResolve.Body).Decode(&resOut)
	rHumanResolve.Body.Close()
	if rHumanResolve.StatusCode != http.StatusOK || resOut.Status != "applied" {
		t.Fatalf("expected human credential to approve protected rule, got status=%d resp=%+v", rHumanResolve.StatusCode, resOut)
	}
}
