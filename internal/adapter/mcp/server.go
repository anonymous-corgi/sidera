package mcpadapter

import (
	"context"

	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = `Sidera is a host-agnostic agent memory and knowledge atlas.
Follow progressive disclosure:
1. Start a new context with sidera_catalog (L0 map) to see active scopes, scan_roots (read-only), write_roots (writable), indexed skills/knowledge, and registered external/task tables.
2. Call sidera_recall (L1/L2) to retrieve ranked memories, matching skills/docs, and external/task tables in one shot.
3. Call sidera_record to store lessons/facts using 4-way admission (ADD, REINFORCE, SUPERSEDE, NOOP), override feedback, pin/unpin, or archive/restore.
4. Call sidera_discover to presaturate workspaces, index new files, check drift, or register self-managed/external tables (e.g. task-specific SQLite/CSV files or n8n Data Tables) so future sessions remember them.
5. In a Maintenance Conversation Session, call sidera_reflect (read-only diagnose) to inspect stale memories, duplicates, override suspects, promotion clusters, dormant sources, and file drift; use mode="propose" for high-impact changes.
6. Only call sidera_resolve when the user explicitly approves or rejects a pending proposal.`

// Options configures the thin MCP server adapter.
type Options struct {
	Version        string
	DisableResolve bool
}

// NewServer constructs an MCP server exposing Sidera's 6 orthogonal Engine verbs
// with zero business logic inside the adapter.
func NewServer(eng memory.Engine, opts Options) *mcp.Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.1.0"
	}

	s := mcp.NewServer(
		&mcp.Implementation{
			Name:    "sidera",
			Version: ver,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions,
		},
	)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_catalog",
		Description: "Read Sidera's L0 knowledge atlas (scopes, scan/write roots, indexed targets, registered external/task tables, pending proposal count) or inspect views: roots, targets, sources, proposals, audit.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.CatalogRequest) (*mcp.CallToolResult, memory.CatalogResponse, error) {
		out, err := eng.Catalog(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_recall",
		Description: "Search and retrieve ranked memories (with FTS5/CJK trigram, decay, bi-temporal as_of, L2 payload fetch), matching indexed host skills/knowledge targets, and registered external/task sources.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecallRequest) (*mcp.CallToolResult, memory.RecallResponse, error) {
		out, err := eng.Recall(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_record",
		Description: "Store or evolve memories via 4-way admission (auto_check -> ADD/REINFORCE/SUPERSEDE/NOOP), record override feedback, pin/unpin, archive/restore, or batch writes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecordRequest) (*mcp.CallToolResult, memory.RecordResponse, error) {
		out, err := eng.Record(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_discover",
		Description: "Map the host environment: register scan/write roots, run blank-slate presaturate discovery, upsert indexed targets, check file drift, or register self-managed/external task tables (e.g. local SQLite/CSV or n8n Data Tables).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.DiscoverRequest) (*mcp.CallToolResult, memory.DiscoverResponse, error) {
		out, err := eng.Discover(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_reflect",
		Description: "Read-only diagnostic worklist for a Maintenance Conversation Session (stale memories, duplicate pairs, override suspects, promotion clusters, dormant sources, file drift), or queue a pending proposal via mode=propose.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ReflectRequest) (*mcp.CallToolResult, memory.ReflectResponse, error) {
		out, err := eng.Reflect(ctx, in)
		return nil, out, err
	})

	if !opts.DisableResolve {
		mcp.AddTool(s, &mcp.Tool{
			Name:        "sidera_resolve",
			Description: "Privileged human/admin approval gate to approve or reject a pending proposal (promoting into write_roots, merging memories, or retiring sources).",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ResolveRequest) (*mcp.CallToolResult, memory.ResolveResponse, error) {
			out, err := eng.Resolve(ctx, in)
			return nil, out, err
		})
	}

	return s
}

// RunStdio serves Sidera over standard input/output using MCP StdioTransport.
func RunStdio(ctx context.Context, eng memory.Engine, opts Options) error {
	s := NewServer(eng, opts)
	return s.Run(ctx, &mcp.StdioTransport{})
}
