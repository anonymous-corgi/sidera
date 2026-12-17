package mcpadapter

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/index"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = `Sidera is a local file index with plain-copy safety backups (5 tools): sidera_discover, sidera_recall, sidera_catalog, sidera_history, sidera_restore.`

const defaultWarnInterval = 10 * time.Minute

type Options struct {
	Version      string
	Commit       string
	AutoScan     time.Duration
	WarnInterval time.Duration
	LogWriter    io.Writer
}

type HistoryRequest struct {
	Target string `json:"target" jsonschema:"Target key in <root>:<path> format"`
	Show   string `json:"show,omitempty" jsonschema:"Optional 1-based index, sha prefix, or 'previous' selector to return raw file contents"`
}

type RestoreRequest struct {
	Target  string `json:"target" jsonschema:"Target key in <root>:<path> format"`
	Version string `json:"version,omitempty" jsonschema:"Optional 1-based index, sha prefix, or 'previous' (default = newest copy differing from current file)"`
}

// NewServer builds an MCP server exposing Sidera's 5 index and backup tools.
func NewServer(idx *index.Index, opts Options) *mcp.Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.6.0"
	}
	if c := strings.TrimSpace(opts.Commit); c != "" && c != "unknown" {
		ver = fmt.Sprintf("%s (%s)", ver, c)
	}
	s := mcp.NewServer(
		&mcp.Implementation{Name: "sidera", Version: ver},
		&mcp.ServerOptions{Instructions: serverInstructions},
	)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_discover",
		Description: "Scan all configured roots, update the local SQLite FTS5 index, and capture plain-copy backups of changed files.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in index.DiscoverOptions) (*mcp.CallToolResult, index.DiscoverResult, error) {
		out, err := idx.Discover(ctx, in)
		return nil, out, err
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_recall",
		Description: "Search indexed files across roots with dual FTS5 (unicode61 + CJK trigram), short-term LIKE, filename/root:path matching, and ranking.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in index.RecallRequest) (*mcp.CallToolResult, index.RecallResponse, error) {
		out, err := idx.Recall(ctx, in)
		return nil, out, err
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_catalog",
		Description: "Inspect read-only catalog views: l0 (default atlas), index (compact doc map), roots, or targets (with optional changed_since).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in index.CatalogRequest) (*mcp.CallToolResult, index.CatalogResponse, error) {
		out, err := idx.Catalog(ctx, in)
		return nil, out, err
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_history",
		Description: "List plain-copy backup versions for <root>:<path>, or pass show=<ts|sha8> to read a version's contents.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in HistoryRequest) (*mcp.CallToolResult, index.HistoryResponse, error) {
		out, err := idx.History(ctx, in.Target, in.Show)
		return nil, out, err
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_restore",
		Description: "Capture the current file bytes and restore a previous (or selected) backup copy for <root>:<path> via temp+rename.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RestoreRequest) (*mcp.CallToolResult, backup.RestoreResult, error) {
		out, err := idx.Restore(ctx, in.Target, in.Version)
		return nil, out, err
	})
	return s
}

// Run serves Sidera over transport and runs background discover every opts.AutoScan when > 0.
func Run(ctx context.Context, idx *index.Index, transport mcp.Transport, opts Options) error {
	s := NewServer(idx, opts)
	scanCtx, cancelScan := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if opts.AutoScan > 0 {
		logOut := opts.LogWriter
		if logOut == nil {
			logOut = os.Stderr
		}
		warnInterval := opts.WarnInterval
		if warnInterval <= 0 {
			warnInterval = defaultWarnInterval
		}
		lastLogged := make(map[string]time.Time)
		logRateLimited := func(key, msg string) {
			now := time.Now()
			if prev, ok := lastLogged[key]; ok && now.Sub(prev) < warnInterval {
				return
			}
			if len(lastLogged) >= 256 {
				for k, ts := range lastLogged {
					if now.Sub(ts) >= warnInterval {
						delete(lastLogged, k)
					}
				}
			}
			lastLogged[key] = now
			fmt.Fprintln(logOut, msg)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(opts.AutoScan)
			defer ticker.Stop()
			for {
				select {
				case <-scanCtx.Done():
					return
				case <-ticker.C:
					res, err := idx.Discover(scanCtx, index.DiscoverOptions{})
					if err != nil {
						if scanCtx.Err() == nil {
							logRateLimited("err:"+err.Error(), fmt.Sprintf("sidera auto-scan error: %v", err))
						}
						continue
					}
					if res.BackupFailures > 0 {
						logRateLimited("backup_failures", fmt.Sprintf("sidera auto-scan warning: %d backup failure(s) (status=%s)", res.BackupFailures, res.Status))
					}
					for _, w := range res.Warnings {
						logRateLimited("warn:"+w, fmt.Sprintf("sidera auto-scan warning: %s", w))
					}
				}
			}
		}()
	}
	err := s.Run(ctx, transport)
	cancelScan()
	wg.Wait()
	return err
}

// RunStdio serves Sidera over stdio with optional background auto-scan.
func RunStdio(ctx context.Context, idx *index.Index, opts Options) error {
	return Run(ctx, idx, &mcp.StdioTransport{}, opts)
}
