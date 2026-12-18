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
	Path string `json:"path" jsonschema:"Absolute filesystem path to the file under a configured root"`
	Show string `json:"show,omitempty" jsonschema:"Optional 1-based index, sha prefix, or 'previous' selector to return raw file contents"`
}

type RestoreRequest struct {
	Path    string `json:"path" jsonschema:"Absolute filesystem path to the file under a configured root"`
	Version string `json:"version,omitempty" jsonschema:"Optional 1-based index, sha prefix, or 'previous' (default = newest copy differing from current file)"`
}

func addTool[In, Out any](s *mcp.Server, name, desc string, fn func(context.Context, In) (Out, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, err := fn(ctx, in)
		return nil, out, err
	})
}

// NewServer builds an MCP server exposing Sidera's 5 index and backup tools.
func NewServer(idx *index.Index, opts Options) *mcp.Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.6.2"
	}
	if c := strings.TrimSpace(opts.Commit); c != "" && c != "unknown" {
		ver = fmt.Sprintf("%s (%s)", ver, c)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "sidera", Version: ver}, &mcp.ServerOptions{Instructions: serverInstructions})
	addTool(s, "sidera_discover", "Scan all configured roots, update the local SQLite FTS5 index, and capture plain-copy backups of changed files.", idx.Discover)
	addTool(s, "sidera_recall", "Search indexed files across roots with dual FTS5 (unicode61 + CJK trigram), short-term LIKE, filename/path matching, and ranking.", idx.RecallNonBlocking)
	addTool(s, "sidera_catalog", "Inspect read-only catalog views: l0 (default atlas), index (compact doc map), roots, or targets (with optional changed_since).", idx.CatalogNonBlocking)
	addTool(s, "sidera_history", "List content-addressed backup versions for an absolute file path, or pass show=<index|sha-prefix|previous> to read raw bytes.", func(ctx context.Context, in HistoryRequest) (index.HistoryResponse, error) {
		return idx.History(ctx, in.Path, in.Show)
	})
	addTool(s, "sidera_restore", "Capture the current file bytes and restore a previous (or selected) backup copy for an absolute file path via temp+rename.", func(ctx context.Context, in RestoreRequest) (backup.RestoreResult, error) {
		return idx.Restore(ctx, in.Path, in.Version)
	})
	return s
}

// Run serves Sidera over transport, running one non-blocking discover immediately at startup
// and then on the opts.AutoScan cadence when > 0.
func Run(ctx context.Context, idx *index.Index, transport mcp.Transport, opts Options) error {
	s := NewServer(idx, opts)
	scanCtx, cancelScan := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if opts.AutoScan > 0 {
		logOut, warnInterval, lastLogged := opts.LogWriter, opts.WarnInterval, make(map[string]time.Time)
		if logOut == nil {
			logOut = os.Stderr
		}
		if warnInterval <= 0 {
			warnInterval = defaultWarnInterval
		}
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
		logResult := func(res index.DiscoverResult, err error) {
			if err != nil {
				if scanCtx.Err() == nil {
					logRateLimited("err:"+err.Error(), fmt.Sprintf("sidera auto-scan error: %v", err))
				}
				return
			}
			if res.Status == "aborted" {
				logRateLimited("aborted", fmt.Sprintf("sidera auto-scan aborted after retry: %s", strings.Join(res.Warnings, "; ")))
			}
			if res.BackupFailures > 0 {
				logRateLimited("backup_failures", fmt.Sprintf("sidera auto-scan warning: %d backup failure(s) (status=%s)", res.BackupFailures, res.Status))
			}
			for _, w := range res.Warnings {
				logRateLimited("warn:"+w, fmt.Sprintf("sidera auto-scan warning: %s", w))
			}
		}
		startupRun, startupStarted, startupErr := idx.TryStartScan(scanCtx)
		if startupErr != nil {
			logResult(index.DiscoverResult{}, startupErr)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if startupStarted {
				logResult(startupRun())
			}
			ticker := time.NewTicker(opts.AutoScan)
			defer ticker.Stop()
			for {
				select {
				case <-scanCtx.Done():
					return
				case <-ticker.C:
					if res, ran, err := idx.AutoScanTick(scanCtx, opts.AutoScan); err != nil || ran {
						logResult(res, err)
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
