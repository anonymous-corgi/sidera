package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/resolve", bytes.NewBufferString(`{"mode":"settle_quorum","dryRun":true}`))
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

	rObj400 := post("/v1/reflect", "user-token", memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID:    propOut.Proposal.ProposalID,
			Kind:          "objection",
			ObjectionType: "bogus_objection_type",
			RootConvID:    "conv-1",
			TaskID:        "task-1",
		},
	})
	if rObj400.StatusCode != http.StatusBadRequest {
		t.Fatalf("#153: expected 400 for invalid objection_type, got %d", rObj400.StatusCode)
	}
	rObj400.Body.Close()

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
