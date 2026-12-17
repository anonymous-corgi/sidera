package index_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/index"
)

type parityQuery struct {
	ID    string `json:"id"`
	Query string `json:"query"`
	Scope string `json:"scope"`
	Role  string `json:"role"`
	Note  string `json:"note"`
}

func TestParity(t *testing.T) {
	dir := os.Getenv("SIDERA_PARITY_DIR")
	if dir == "" {
		t.Skip("SIDERA_PARITY_DIR not set; skipping legacy golden parity test")
	}

	qRaw, err := os.ReadFile(filepath.Join(dir, "queries.json"))
	if err != nil {
		t.Fatalf("read queries.json: %v", err)
	}
	var queries []parityQuery
	if err := json.Unmarshal(qRaw, &queries); err != nil {
		t.Fatalf("parse queries.json: %v", err)
	}

	gRaw, err := os.ReadFile(filepath.Join(dir, "golden.json"))
	if err != nil {
		t.Fatalf("read golden.json: %v", err)
	}
	var golden map[string][]string
	if err := json.Unmarshal(gRaw, &golden); err != nil {
		t.Fatalf("parse golden.json: %v", err)
	}

	corpusDir := filepath.Join(dir, "corpus")
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Home = corpusDir
	cfg.Database = filepath.Join(tmp, "parity.db")
	cfg.Backup = config.BackupConfig{Dir: filepath.Join(tmp, "backup"), Keep: 0}
	cfg.Roots = []config.RootConfig{
		{ID: "llm-context", Path: "llm-context", DefaultRole: "skill", Exclude: []string{"evolution/**"}},
		{ID: "korgi-workflow", Path: "chatski-setting", DefaultRole: "reference"},
		{ID: "korgi-projects", Path: "memory/projects", DefaultRole: "reference"},
	}

	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer idx.Close()

	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	t.Logf("discover: indexed=%d links=%d skipped=%d warnings=%v", res.IndexedCount, res.LinksIndexed, res.SkippedFiles, res.Warnings)

	mismatches := 0
	for _, q := range queries {
		want := golden[q.ID]
		if want == nil {
			want = []string{}
		}
		resp, err := idx.Recall(ctx, index.RecallRequest{
			Query: q.Query,
			Scope: q.Scope,
			Role:  q.Role,
			Limit: 10,
		})
		if err != nil {
			t.Errorf("%s (%q): recall error: %v", q.ID, q.Query, err)
			mismatches++
			continue
		}
		got := make([]string, 0, len(resp.Targets))
		for _, tgt := range resp.Targets {
			got = append(got, tgt.RootID+":"+tgt.RelPath)
		}
		if !reflect.DeepEqual(got, want) {
			mismatches++
			t.Errorf("%s (%q, scope=%q, role=%q) mismatch:\n  got:  %v\n  want: %v", q.ID, q.Query, q.Scope, q.Role, got, want)
		}
	}
	t.Logf("parity summary: %d/%d queries matched exactly", len(queries)-mismatches, len(queries))
}
