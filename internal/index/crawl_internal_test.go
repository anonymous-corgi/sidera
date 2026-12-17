package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
)

// TestGraphInvalidationSurvivesPostCommitCancellation verifies gpt P1-09:
// links_computed is durably deleted inside the root target commit transaction,
// so canceling before recomputeLinksAndFamilies repairs the graph on the next
// scan even when all files hit the unchanged fast-path.
func TestGraphInvalidationSurvivesPostCommitCancellation(t *testing.T) {
	home := t.TempDir()
	docA := filepath.Join(home, "kb", "a.md")
	docB := filepath.Join(home, "kb", "b.md")
	_ = os.MkdirAll(filepath.Dir(docA), 0o755)
	_ = os.WriteFile(docA, []byte("# A\nno links yet\n"), 0o644)
	_ = os.WriteFile(docB, []byte("# B\ntarget doc\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "cancel.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

	ctx := context.Background()
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	res1, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res1.LinksIndexed != 0 {
		t.Fatalf("initial discover: res=%+v err=%v", res1, err)
	}

	// Edit a.md to link to b.md, then cancel ctx AFTER root commit and BEFORE graph recompute!
	if err := os.WriteFile(docA, []byte("# A\nnow links to [B](b.md)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	idx.beforeGraphHook = cancel
	_, derr := idx.Discover(cancelCtx, DiscoverOptions{})
	idx.beforeGraphHook = nil
	if derr == nil {
		t.Fatal("expected cancellation error before graph recompute")
	}

	// Verify links_computed marker is durably absent on disk!
	var marker string
	if err := idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaLinksKey).Scan(&marker); err == nil && marker != "" {
		t.Fatalf("expected links_computed invalidated after target commit, still got %q", marker)
	}

	// Next Discover (NO file edits!) must repair links and update b.md's inlink_count to 1!
	res2, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res2.LinksIndexed != 1 {
		t.Fatalf("recovery discover should recompute 1 link, got res=%+v err=%v", res2, err)
	}
	tgtB, err := idx.getTargetByKey(ctx, "kb:b.md")
	if err != nil || tgtB.InlinkCount != 1 {
		t.Fatalf("expected kb:b.md inlink_count=1 after recovery, got %+v err=%v", tgtB, err)
	}
}
