package index_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/internal/index"
)

type parityQuery struct {
	ID    string `json:"id"`
	Query string `json:"query"`
	Scope string `json:"scope"`
	Role  string `json:"role"`
	Note  string `json:"note"`
}

func runParitySuite(t *testing.T, dir string, roots []config.RootConfig) {
	t.Helper()
	qRaw, err := os.ReadFile(filepath.Join(dir, "queries.json"))
	if err != nil {
		t.Fatalf("read queries.json: %v", err)
	}
	var queries []parityQuery
	if err := json.Unmarshal(qRaw, &queries); err != nil {
		t.Fatalf("parse queries.json: %v", err)
	}
	if len(queries) == 0 {
		t.Fatal("queries.json is empty")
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
	cfg.Backup = config.BackupConfig{Dir: filepath.Join(tmp, "backup"), Keep: 0, Disabled: true}
	cfg.Roots = roots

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

	rootAbsByID := make(map[string]string, len(roots))
	for _, r := range roots {
		p := r.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(corpusDir, p)
		}
		if rp, rerr := fsutil.ResolveRootPath(p); rerr == nil && rp != "" {
			p = rp
		}
		rootAbsByID[r.ID] = filepath.Clean(p)
	}

	seenIDs := make(map[string]bool, len(queries))
	mismatches := 0
	for _, q := range queries {
		if q.ID == "" {
			t.Fatalf("query %q has empty ID", q.Query)
		}
		if seenIDs[q.ID] {
			t.Fatalf("duplicate query ID %q", q.ID)
		}
		seenIDs[q.ID] = true

		wantRaw, ok := golden[q.ID]
		if !ok {
			t.Fatalf("missing golden entry for query %q (%q)", q.ID, q.Query)
		}
		want := make([]string, 0, len(wantRaw))
		for _, entry := range wantRaw {
			rid, rel, ok := strings.Cut(entry, ":")
			if !ok {
				t.Fatalf("golden entry %q for %s missing root_id:rel_path", entry, q.ID)
			}
			rAbs, found := rootAbsByID[rid]
			if !found {
				t.Fatalf("golden entry %q for %s references unknown root %q", entry, q.ID, rid)
			}
			want = append(want, filepath.Join(rAbs, filepath.FromSlash(rel)))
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
			got = append(got, tgt.Path)
		}
		if !reflect.DeepEqual(got, want) {
			mismatches++
			t.Errorf("%s (%q, scope=%q, role=%q) mismatch:\n  got:  %v\n  want: %v", q.ID, q.Query, q.Scope, q.Role, got, want)
		}
	}
	t.Logf("parity summary: %d/%d queries matched exactly", len(queries)-mismatches, len(queries))
}

func TestParity(t *testing.T) {
	t.Run("synthetic", func(t *testing.T) {
		dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "parity"))
		if err != nil {
			t.Fatal(err)
		}
		runParitySuite(t, dir, []config.RootConfig{
			{ID: "skills", Path: "skills", DefaultRole: "skill"},
			{
				ID: "docs", Path: "docs", DefaultRole: "reference",
				RoleRules: []config.RoleRuleConfig{
					{Glob: "runbooks/**", Role: "rule"},
					{Glob: "facts/**", Role: "knowledge", KnowledgeKind: "fact_sheet", Volatility: "stateful"},
				},
			},
			{ID: "notes", Path: "notes", DefaultRole: "reference"},
		})
	})

	t.Run("external", func(t *testing.T) {
		dir := os.Getenv("SIDERA_PARITY_DIR")
		if dir == "" {
			t.Skip("SIDERA_PARITY_DIR not set; skipping external golden parity suite")
		}
		runParitySuite(t, dir, []config.RootConfig{
			{ID: "llm-context", Path: "llm-context", DefaultRole: "skill", Exclude: []string{"evolution/**"}},
			{ID: "korgi-workflow", Path: "chatski-setting", DefaultRole: "reference"},
			{ID: "korgi-projects", Path: "memory/projects", DefaultRole: "reference"},
		})
	})
}
