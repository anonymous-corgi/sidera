package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/anonymous-corgi/sidera/basekit"
	"github.com/anonymous-corgi/sidera/internal/adapter/httpapi"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/adapter/mcp"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/spf13/cobra"
)

const Version = "0.5.0"

// Commit may be injected via -ldflags "-X github.com/anonymous-corgi/sidera/internal/adapter/cli.Commit=<sha>".
// When unset, BuildCommit() falls back automatically to Go's embedded VCS revision.
var Commit = ""

// BuildCommit returns the short git commit hash embedded in the binary.
func BuildCommit() string {
	if c := strings.TrimSpace(Commit); c != "" {
		return c
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi != nil {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				if len(s.Value) > 12 {
					return s.Value[:12]
				}
				return s.Value
			}
		}
	}
	return "dev"
}

// NewRootCmd constructs the Sidera Cobra CLI tree (thin wrappers over pkg/memory.Engine).
func NewRootCmd() *cobra.Command {
	var cfgPath string
	var dbOverride string
	var allowNetworkFS bool
	var rootCmd *cobra.Command

	loadConfigForCLI := func() (config.Config, error) {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return cfg, err
		}
		if dbOverride != "" {
			cfg.Database.Path = dbOverride
		}
		if allowNetworkFS {
			cfg.Database.AllowNetworkFS = true
		}
		if cfg.LoadedFrom == "" && dbOverride == "" && os.Getenv("SIDERA_DB") == "" {
			fmt.Fprintf(rootCmd.ErrOrStderr(), "sidera: notice: no memory.yaml loaded; using default DB %s (pass -c / set SIDERA_CONFIG, or set SIDERA_REQUIRE_CONFIG=1 to fail closed)\n", cfg.Database.Path)
		}
		return cfg, nil
	}

	openEngine := func(ctx context.Context) (*engine.CoreEngine, config.Config, error) {
		cfg, err := loadConfigForCLI()
		if err != nil {
			return nil, cfg, err
		}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			return nil, cfg, err
		}
		return eng, cfg, nil
	}

	openEngineReadOnly := func(ctx context.Context) (*engine.CoreEngine, config.Config, error) {
		cfg, err := loadConfigForCLI()
		if err != nil {
			return nil, cfg, err
		}
		eng, err := engine.OpenReadOnly(ctx, cfg)
		if err != nil {
			return nil, cfg, err
		}
		return eng, cfg, nil
	}

	openEngineForRetireRoot := func(ctx context.Context) (*engine.CoreEngine, config.Config, error) {
		cfg, err := loadConfigForCLI()
		if err != nil {
			return nil, cfg, err
		}
		eng, err := engine.OpenForRetireRoot(ctx, cfg)
		if err != nil {
			return nil, cfg, err
		}
		return eng, cfg, nil
	}

	rootCmd = &cobra.Command{
		Use:           "sidera",
		Short:         "Sidera — Host-agnostic, federated agent memory & knowledge atlas",
		Version:       fmt.Sprintf("%s (%s)", Version, BuildCommit()),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	rootCmd.PersistentFlags().StringVarP(&cfgPath, "config", "c", "", "Path to memory.yaml (defaults to SIDERA_CONFIG or ./memory.yaml)")
	rootCmd.PersistentFlags().StringVar(&dbOverride, "db", "", "Override SQLite database path (or set SIDERA_DB)")
	rootCmd.PersistentFlags().BoolVar(&allowNetworkFS, "allow-network-fs", false, "Override local-disk safety guard for SQLite WAL (not recommended)")

	// -----------------------------------------------------------------------
	// init
	// -----------------------------------------------------------------------
	var initConfigOut string
	var initForce bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create a blank-slate memory.yaml and initialize the SQLite database",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetCfg := initConfigOut
			if targetCfg == "" {
				if cfgPath != "" {
					targetCfg = cfgPath
				} else if envCfg := strings.TrimSpace(os.Getenv("SIDERA_CONFIG")); envCfg != "" {
					targetCfg = envCfg
				} else {
					targetCfg = "memory.yaml"
				}
			}
			expandedTarget, err := config.ExpandPath(targetCfg)
			if err != nil {
				return fmt.Errorf("expand config path %q: %w", targetCfg, err)
			}
			cfg := config.Default()
			if dbOverride != "" {
				cfg.Database.Path = dbOverride
			}
			if allowNetworkFS {
				cfg.Database.AllowNetworkFS = true
			}
			if _, err := os.Stat(expandedTarget); err == nil && !initForce {
				fmt.Fprintf(cmd.OutOrStdout(), "Config %s already exists (use --force to overwrite); initializing database...\n", expandedTarget)
				loaded, lerr := config.Load(expandedTarget)
				if lerr != nil {
					return lerr
				}
				cfg = loaded
				if dbOverride != "" {
					cfg.Database.Path = dbOverride
				}
				if allowNetworkFS {
					cfg.Database.AllowNetworkFS = true
				}
			} else {
				if err := config.WriteYAML(expandedTarget, cfg); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Wrote blank-slate config: %s\n", expandedTarget)
			}

			eng, err := engine.Open(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer eng.Close()

			dbAbs, _ := config.ExpandPath(cfg.Database.Path)
			fmt.Fprintf(cmd.OutOrStdout(), "Initialized Sidera SQLite database: %s\n", dbAbs)
			return nil
		},
	}
	initCmd.Flags().StringVar(&initConfigOut, "out", "", "Output path for memory.yaml")
	initCmd.Flags().BoolVar(&initForce, "force", false, "Overwrite existing config file")
	rootCmd.AddCommand(initCmd)

	// -----------------------------------------------------------------------
	// mcp
	// -----------------------------------------------------------------------
	var enableResolve, disableResolve bool
	var mcpActor string
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run Sidera MCP server over stdio (sidera_resolve is opt-in via --enable-resolve)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			eng, cfg, err := openEngine(ctx)
			if err != nil {
				return err
			}
			defer eng.Close()

			// #134 + #136: Support session-wide worker identity via --actor or $SIDERA_ACTOR,
			// while still refusing any human_actors identity (even via flag on MCP).
			defaultActor, err := resolveCLIActorChecked(cfg, mcpActor, "mcp", false)
			if err != nil {
				return err
			}
			if cfg.IsHumanActor(defaultActor) || strings.EqualFold(defaultActor, "human") {
				return fmt.Errorf("%w: refusing to start MCP server with human identity %q (pass an agent/worker identity such as --actor worker-1)", memory.ErrForbidden, defaultActor)
			}
			for _, w := range eng.ConfigWarnings(ctx) {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
			}

			return mcpadapter.RunStdio(ctx, eng, mcpadapter.Options{
				Version:        Version,
				Commit:         BuildCommit(),
				EnableResolve:  enableResolve && !disableResolve,
				DisableResolve: !enableResolve || disableResolve,
				DefaultActor:   defaultActor,
				IsHumanActor:   cfg.IsHumanActor,
			})
		},
	}
	mcpCmd.Flags().BoolVar(&enableResolve, "enable-resolve", false, "Opt into exposing sidera_resolve, sidera_watch, and maintenance-only operations over MCP (off by default for worker safety)")
	mcpCmd.Flags().BoolVar(&disableResolve, "disable-resolve", false, "Explicitly disable sidera_resolve over MCP (default behavior; kept for backwards compatibility)")
	mcpCmd.Flags().StringVar(&mcpActor, "actor", "", "Default session caller identity for MCP requests omitting actor (e.g. worker-1; defaults to $SIDERA_ACTOR or mcp)")
	rootCmd.AddCommand(mcpCmd)

	// -----------------------------------------------------------------------
	// serve
	// -----------------------------------------------------------------------
	var listenOverride, serveWorkerActor, serveAdminActor string
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run Sidera HTTP REST API daemon (for n8n, webhooks, and external tools)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			eng, cfg, err := openEngine(ctx)
			if err != nil {
				return err
			}
			defer eng.Close()

			listen := cfg.Server.HTTPListen
			if listenOverride != "" {
				listen = listenOverride
			}
			authToken := os.Getenv(cfg.Server.AuthTokenEnv)
			adminToken := os.Getenv(cfg.Server.AdminTokenEnv)
			workerActor := strings.TrimSpace(serveWorkerActor)
			if workerActor == "" {
				workerActor = strings.TrimSpace(os.Getenv("SIDERA_HTTP_WORKER_ACTOR"))
			}
			adminActor := strings.TrimSpace(serveAdminActor)
			if adminActor == "" {
				adminActor = strings.TrimSpace(os.Getenv("SIDERA_HTTP_ADMIN_ACTOR"))
			}

			fmt.Fprintf(cmd.ErrOrStderr(), "Sidera HTTP server listening on %s\n", listen)
			return httpapi.Serve(ctx, eng, httpapi.Options{
				ListenAddr:   listen,
				AuthToken:    authToken,
				WorkerActor:  workerActor,
				AdminToken:   adminToken,
				AdminActor:   adminActor,
				Version:      Version,
				Commit:       BuildCommit(),
				IsHumanActor: cfg.IsHumanActor,
			})
		},
	}
	serveCmd.Flags().StringVar(&listenOverride, "listen", "", "Override HTTP listen address (e.g. 127.0.0.1:8765)")
	serveCmd.Flags().StringVar(&serveWorkerActor, "worker-actor", "", "Bind AuthToken requests on /v1/write to this actor principal (defaults to $SIDERA_HTTP_WORKER_ACTOR or http)")
	serveCmd.Flags().StringVar(&serveAdminActor, "admin-actor", "", "Bind AdminToken requests to this actor principal (defaults to $SIDERA_HTTP_ADMIN_ACTOR)")
	rootCmd.AddCommand(serveCmd)

	// -----------------------------------------------------------------------
	// catalog
	// -----------------------------------------------------------------------
	var catView, catScope, catStatus, catEntity string
	var catDormant bool
	var catLimit, catMaxTokens int
	catalogCmd := &cobra.Command{
		Use:   "catalog",
		Short: "Inspect Sidera's L0 atlas, index, roots, targets, sources, proposals, curation history, or audit log",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			resp, err := eng.Catalog(cmd.Context(), memory.CatalogRequest{
				View:           catView,
				ScopePrefix:    catScope,
				Status:         catStatus,
				EntityID:       catEntity,
				IncludeDormant: catDormant,
				Limit:          catLimit,
				MaxTokens:      catMaxTokens,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	catalogCmd.Flags().StringVar(&catView, "view", "l0", "View: l0, index, roots, targets, sources, proposals, curation_history, audit")
	catalogCmd.Flags().StringVar(&catScope, "scope", "", "Filter by scope prefix")
	catalogCmd.Flags().StringVar(&catStatus, "status", "", "Filter by status")
	catalogCmd.Flags().StringVar(&catEntity, "entity-id", "", "Filter audit log by entity_id")
	catalogCmd.Flags().BoolVar(&catDormant, "include-dormant", false, "Include dormant sources/disabled roots")
	catalogCmd.Flags().IntVar(&catLimit, "limit", 0, "Maximum items to return")
	catalogCmd.Flags().IntVar(&catMaxTokens, "max-tokens", 0, "Optional approximate token budget for l0/index views")
	rootCmd.AddCommand(catalogCmd)

	// -----------------------------------------------------------------------
	// recall
	// -----------------------------------------------------------------------
	var recScope, recSourceID, recAsOf, recActor string
	var recIDs, recInclude, recTypes, recTags []string
	var recPayload, recArchived, recSuperseded, recExplain, recSkipTelemetry bool
	var recLimit int
	recallCmd := &cobra.Command{
		Use:   "recall [query]",
		Short: "Search memories, indexed skills/knowledge targets, and registered external sources",
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, recActor, "cli", false)
			if err != nil {
				return err
			}
			resp, err := eng.Recall(cmd.Context(), memory.RecallRequest{
				Scope:             recScope,
				SourceID:          recSourceID,
				Query:             strings.Join(args, " "),
				IDs:               recIDs,
				Include:           recInclude,
				MemoryTypes:       recTypes,
				Tags:              recTags,
				IncludePayload:    recPayload,
				IncludeArchived:   recArchived,
				IncludeSuperseded: recSuperseded,
				Explain:           recExplain,
				SkipTelemetry:     recSkipTelemetry,
				Actor:             actor,
				AsOf:              recAsOf,
				Limit:             recLimit,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	recallCmd.Flags().StringVar(&recScope, "scope", "", "Scope filter")
	recallCmd.Flags().StringVar(&recSourceID, "source-id", "", "Filter memories by source_id")
	recallCmd.Flags().StringSliceVar(&recIDs, "id", nil, "Direct L2 fetch by memory ID")
	recallCmd.Flags().StringSliceVar(&recInclude, "include", nil, "Layers: memories, targets, sources")
	recallCmd.Flags().StringSliceVar(&recTypes, "type", nil, "Memory types: episodic, semantic, procedural_candidate")
	recallCmd.Flags().StringSliceVar(&recTags, "tag", nil, "Filter by tag")
	recallCmd.Flags().BoolVar(&recPayload, "payload", false, "Include full payload_jsonb")
	recallCmd.Flags().BoolVar(&recArchived, "archived", false, "Include archived memories and targets")
	recallCmd.Flags().BoolVar(&recSuperseded, "include-superseded", false, "Include superseded targets without hiding them")
	recallCmd.Flags().BoolVar(&recExplain, "explain", false, "Attach deterministic score_breakdown to returned results")
	recallCmd.Flags().BoolVar(&recSkipTelemetry, "skip-telemetry", false, "Skip recording recall_logs and impression stats")
	recallCmd.Flags().StringVar(&recActor, "actor", "", "Caller identity for recall telemetry (defaults to $SIDERA_ACTOR or cli)")
	recallCmd.Flags().StringVar(&recAsOf, "as-of", "", "RFC3339 bi-temporal timestamp")
	recallCmd.Flags().IntVar(&recLimit, "limit", 0, "Result limit per layer")
	rootCmd.AddCommand(recallCmd)

	// -----------------------------------------------------------------------
	// record
	// -----------------------------------------------------------------------
	var wrScope, wrType, wrTitle, wrSummary, wrDecision, wrTargetID, wrOverrideID, wrOp, wrMode, wrSourceRef, wrPayloadJSON, wrReason, wrActor string
	var wrTags, wrEntities, wrSupersedeIDs []string
	var wrPin bool
	recordCmd := &cobra.Command{
		Use:   "record",
		Short: "Store or update a memory using 4-way admission or state ops",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, wrActor, "cli", false)
			if err != nil {
				return err
			}
			var payload map[string]any
			if wrPayloadJSON != "" {
				if err := json.Unmarshal([]byte(wrPayloadJSON), &payload); err != nil {
					return fmt.Errorf("%w: parse --payload JSON: %v", memory.ErrInvalidInput, err)
				}
			}
			var pinPtr *bool
			if cmd.Flags().Changed("pin") {
				pinPtr = &wrPin
			}

			resp, err := eng.Record(cmd.Context(), memory.RecordRequest{
				RecordItem: memory.RecordItem{
					Mode:             wrMode,
					Op:               wrOp,
					Decision:         wrDecision,
					TargetID:         wrTargetID,
					SupersedeIDs:     wrSupersedeIDs,
					OverrideTargetID: wrOverrideID,
					Scope:            wrScope,
					MemoryType:       wrType,
					Title:            wrTitle,
					Summary:          wrSummary,
					Tags:             wrTags,
					Entities:         wrEntities,
					Payload:          payload,
					Pinned:           pinPtr,
					SourceRef:        wrSourceRef,
					Reason:           wrReason,
					Actor:            actor,
				},
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	recordCmd.Flags().StringVar(&wrScope, "scope", "", "Logical scope")
	recordCmd.Flags().StringVar(&wrType, "type", "episodic", "Memory type: episodic, semantic, procedural_candidate")
	recordCmd.Flags().StringVar(&wrTitle, "title", "", "Memory title")
	recordCmd.Flags().StringVar(&wrSummary, "summary", "", "Memory summary")
	recordCmd.Flags().StringVar(&wrDecision, "decision", "", "Explicit decision: ADD, REINFORCE, SUPERSEDE, NOOP")
	recordCmd.Flags().StringVar(&wrTargetID, "target-id", "", "Target memory ID")
	recordCmd.Flags().StringSliceVar(&wrSupersedeIDs, "supersede-id", nil, "Additional memory IDs to supersede atomically in the same SUPERSEDE tx (repeatable)")
	recordCmd.Flags().StringVar(&wrOverrideID, "override-id", "", "Memory ID to increment override_count")
	recordCmd.Flags().StringVar(&wrOp, "op", "", "State op: override, pin, unpin, archive, restore")
	recordCmd.Flags().StringVar(&wrMode, "mode", "auto_check", "auto_check or force")
	recordCmd.Flags().StringSliceVar(&wrTags, "tag", nil, "Tags")
	recordCmd.Flags().StringSliceVar(&wrEntities, "entity", nil, "Entities")
	recordCmd.Flags().StringVar(&wrPayloadJSON, "payload", "", "JSON object payload")
	recordCmd.Flags().StringVar(&wrSourceRef, "source-ref", "", "Provenance reference")
	recordCmd.Flags().StringVar(&wrReason, "reason", "", "Reason")
	recordCmd.Flags().BoolVar(&wrPin, "pin", false, "Pin memory")
	recordCmd.Flags().StringVar(&wrActor, "actor", "", "Caller identity for audit trail (defaults to $SIDERA_ACTOR or cli)")
	rootCmd.AddCommand(recordCmd)

	// -----------------------------------------------------------------------
	// discover
	// -----------------------------------------------------------------------
	var discPresat, discExcludes, discIgnores []string
	var discAccessMode, discRole, discRootID, discScope, discManifest, discPropDir, discRegRootPath, discRetireRootID, discPromoPolicy, discPolicyFile, discActor string
	var discCheckDrift, discUntracked, discSyncProposals, discRecomputeRanks, discRepairStoreMarker, discForce bool
	var discMaxDepth int
	discoverCmd := &cobra.Command{
		Use:   "discover",
		Short: "Presaturate roots, recompute links/families, check filesystem drift, sync Markdown proposals, retire runtime roots, or curate targets",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// #67 + #89: Reject mutually exclusive modes and no-op flag combinations;
			// combine separate --exclude and --ignore slices without clobbering.
			allExcludes := append(append([]string{}, discExcludes...), discIgnores...)
			modeCount := 0
			if discSyncProposals {
				modeCount++
			}
			if discRegRootPath != "" {
				modeCount++
			}
			if discRetireRootID != "" {
				modeCount++
			}
			if discCheckDrift {
				modeCount++
			}
			if discRecomputeRanks {
				modeCount++
			}
			if discRepairStoreMarker {
				modeCount++
			}
			if len(discPresat) > 0 {
				modeCount++
			}
			if modeCount > 1 {
				return fmt.Errorf("%w: specify at most one of --sync-proposals, --register-root, --retire-root, --check-drift, --recompute-ranks, --repair-store-marker, or --presaturate", memory.ErrInvalidInput)
			}
			if !discCheckDrift && (discUntracked || discManifest != "") {
				return fmt.Errorf("%w: --untracked and --manifest are only valid with --check-drift", memory.ErrInvalidInput)
			}
			if !discSyncProposals && !discRepairStoreMarker && discPropDir != "" {
				return fmt.Errorf("%w: --proposal-store-dir is only valid with --sync-proposals or --repair-store-marker", memory.ErrInvalidInput)
			}
			if len(allExcludes) > 0 && (discSyncProposals || discRecomputeRanks || discRepairStoreMarker || discRetireRootID != "") {
				return fmt.Errorf("%w: --exclude/--ignore is only valid with presaturate, --check-drift, or --register-root", memory.ErrInvalidInput)
			}

			var eng *engine.CoreEngine
			var cfg config.Config
			var err error
			if discRetireRootID != "" {
				eng, cfg, err = openEngineForRetireRoot(cmd.Context())
			} else {
				eng, cfg, err = openEngine(cmd.Context())
			}
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, discActor, "cli", false)
			if err != nil {
				return err
			}
			var req memory.DiscoverRequest
			req.Actor = actor
			switch {
			case discRecomputeRanks:
				req.Mode = "recompute_ranks"
			case discSyncProposals:
				req.Mode = "sync_proposals"
				req.ProposalStoreDir = discPropDir
			case discRepairStoreMarker:
				req.Mode = "repair_store_marker"
				req.ProposalStoreDir = discPropDir
				req.Force = discForce
			case discRetireRootID != "":
				req.Mode = "retire_root"
				req.RootID = discRetireRootID
			case discRegRootPath != "":
				req.Mode = "register_root"
				req.Root = &memory.RootSpec{
					RootID:          discRootID,
					Path:            discRegRootPath,
					AccessMode:      discAccessMode,
					DefaultRole:     discRole,
					PromotionPolicy: discPromoPolicy,
					PolicyFile:      discPolicyFile,
					ExcludePaths:    allExcludes,
				}
			case discCheckDrift:
				req.Mode = "check_drift"
				req.RootID = discRootID
				req.Scope = discScope
				req.IncludeUntracked = discUntracked
				req.ManifestPath = discManifest
				req.MaxDepth = discMaxDepth
				req.IgnoreGlobs = allExcludes
			default:
				req.Mode = "presaturate"
				req.RootPaths = discPresat
				req.AccessMode = discAccessMode
				req.Role = discRole
				req.MaxDepth = discMaxDepth
				req.IgnoreGlobs = allExcludes
				req.Force = discForce
			}

			resp, err := eng.Discover(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	discoverCmd.Flags().StringSliceVar(&discPresat, "presaturate", nil, "Directory path(s) to presaturate (empty scans all registered roots)")
	discoverCmd.Flags().StringVar(&discRegRootPath, "register-root", "", "Register a directory root without scanning")
	discoverCmd.Flags().StringVar(&discRetireRootID, "retire-root", "", "Disable a non-config root_id (and mark its targets missing; requires authorized --actor)")
	discoverCmd.Flags().StringVar(&discAccessMode, "access-mode", "scan_only", "Access mode: scan_only, write_target, read_write")
	discoverCmd.Flags().StringVar(&discRole, "role", "reference", "Default role for newly registered roots")
	discoverCmd.Flags().StringVar(&discPromoPolicy, "promotion-policy", "", "Promotion policy: human_review, pr_only, auto, read_only, guardian")
	discoverCmd.Flags().StringVar(&discPolicyFile, "policy-file", "", "Declarative policy file path (YAML or Markdown frontmatter) for guardian roots")
	discoverCmd.Flags().BoolVar(&discRecomputeRanks, "recompute-ranks", false, "Rebuild internal link graph, version families, and replay curation overlay")
	discoverCmd.Flags().BoolVar(&discCheckDrift, "check-drift", false, "Check SHA-256 drift on indexed targets")
	discoverCmd.Flags().BoolVar(&discUntracked, "untracked", false, "Include untracked files during --check-drift")
	discoverCmd.Flags().StringVar(&discManifest, "manifest", "", "Optional manifest.json output path during --check-drift")
	discoverCmd.Flags().BoolVar(&discSyncProposals, "sync-proposals", false, "Rebuild local SQLite proposals & snapshots from proposal_store Markdown files")
	discoverCmd.Flags().BoolVar(&discRepairStoreMarker, "repair-store-marker", false, "Repair a missing/damaged .sidera-store.json marker or bind this DB to a restored store's store_id (requires authorized --actor)")
	discoverCmd.Flags().StringVar(&discPropDir, "proposal-store-dir", "", "Override proposal_store directory for --sync-proposals or --repair-store-marker")
	discoverCmd.Flags().StringVar(&discRootID, "root-id", "", "Root ID for --register-root or --check-drift")
	discoverCmd.Flags().StringVar(&discScope, "scope", "", "Filter drift check by scope")
	discoverCmd.Flags().StringSliceVar(&discExcludes, "exclude", nil, "Relative path prefixes or /** globs to exclude (for presaturate, check-drift, or register-root)")
	discoverCmd.Flags().StringSliceVar(&discIgnores, "ignore", nil, "Alias for --exclude (combines with --exclude)")
	discoverCmd.Flags().IntVar(&discMaxDepth, "max-depth", 5, "Max recursion depth")
	discoverCmd.Flags().BoolVar(&discForce, "force", false, "Allow bulk mark-missing during presaturate even when a root is empty or >50% of targets disappear")
	discoverCmd.Flags().StringVar(&discActor, "actor", "", "Caller identity for audit trail (defaults to $SIDERA_ACTOR or cli)")

	// discover curate — Tier-0 curation overlay mutation for Guardian/admin/human sessions
	var curateRootID, curateRelPath, curateRole, curateScope, curateTitle, curateSummary, curateEnrichedSummary string
	var curateKind, curateVol, curateCanonical, curateSupersededBy, curateVerifiedAt, curateActor, curateRenameTo, curateRestoreID string
	var curateTags, curateAliases, curateAddAliases []string
	var curateAuthWeight float64
	var curateMarkEnriched, curateRemove, curateMerge, curateForce bool
	var curateClearAliases, curateClearTags, curateClearEnriched, curateClearSuperseded bool
	var curateClearVerified, curateClearCanonical, curateClearRole, curateClearTitle, curateClearSummary, curateClearScope bool
	discoverCurateCmd := &cobra.Command{
		Use:   "curate",
		Short: "Enrich, clear, remove, or rename a target's Tier-0 metadata in curation.yaml and SQLite (requires --actor or SIDERA_ACTOR)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// #97c + #134: Require explicit actor (or non-human $SIDERA_ACTOR) on discover curate.
			if strings.TrimSpace(curateActor) == "" && strings.TrimSpace(os.Getenv("SIDERA_ACTOR")) == "" {
				return fmt.Errorf("%w: --actor or SIDERA_ACTOR is required for discover curate", memory.ErrInvalidInput)
			}
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, curateActor, "", true)
			if err != nil {
				return err
			}

			mode := "upsert_target"
			if strings.TrimSpace(curateRestoreID) != "" {
				mode = "restore_curation"
			} else if curateRemove {
				mode = "remove_curation"
			} else if strings.TrimSpace(curateRenameTo) != "" {
				mode = "rename_curation"
			}
			var authPtr *float64
			if cmd.Flags().Changed("authority-weight") {
				authPtr = &curateAuthWeight
			}
			resp, err := eng.Discover(cmd.Context(), memory.DiscoverRequest{
				Mode:                 mode,
				RootID:               curateRootID,
				RelPath:              curateRelPath,
				Role:                 curateRole,
				Scope:                curateScope,
				Title:                curateTitle,
				Summary:              curateSummary,
				Tags:                 curateTags,
				KnowledgeKind:        curateKind,
				Volatility:           curateVol,
				CanonicalStatus:      curateCanonical,
				SupersededBy:         curateSupersededBy,
				AuthorityWeight:      authPtr,
				EnrichedSummary:      curateEnrichedSummary,
				Aliases:              curateAliases,
				AddAliases:           curateAddAliases,
				VerifiedAt:           curateVerifiedAt,
				MarkEnriched:         curateMarkEnriched,
				ClearAliases:         curateClearAliases,
				ClearTags:            curateClearTags,
				ClearEnrichedSummary: curateClearEnriched,
				ClearSupersededBy:    curateClearSuperseded,
				ClearVerifiedAt:      curateClearVerified,
				ClearCanonicalStatus: curateClearCanonical,
				ClearRole:            curateClearRole,
				ClearTitle:           curateClearTitle,
				ClearSummary:         curateClearSummary,
				ClearScope:           curateClearScope,
				RemoveCuration:       curateRemove,
				RenameTo:             curateRenameTo,
				MergeCuration:        curateMerge,
				RestoreChangeID:      curateRestoreID,
				Force:                curateForce,
				Actor:                actor,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	discoverCurateCmd.Flags().StringVar(&curateRootID, "root-id", "", "Root ID (required)")
	discoverCurateCmd.Flags().StringVar(&curateRelPath, "rel-path", "", "Relative file path inside root (required)")
	discoverCurateCmd.Flags().StringVar(&curateRole, "role", "", "Override role: rule, domain, skill, knowledge, memory, reference, custom")
	discoverCurateCmd.Flags().StringVar(&curateScope, "scope", "", "Override scope")
	discoverCurateCmd.Flags().StringVar(&curateTitle, "title", "", "Override title")
	discoverCurateCmd.Flags().StringVar(&curateSummary, "summary", "", "Override crawled summary")
	discoverCurateCmd.Flags().StringVar(&curateEnrichedSummary, "enriched-summary", "", "Guardian-curated crisp summary")
	discoverCurateCmd.Flags().StringSliceVar(&curateTags, "tag", nil, "Tags")
	discoverCurateCmd.Flags().StringSliceVar(&curateAliases, "alias", nil, "Replace curated aliases list (frontmatter aliases still merge at search time)")
	discoverCurateCmd.Flags().StringSliceVar(&curateAddAliases, "add-alias", nil, "Incrementally add search alias(es) without replacing existing curated or frontmatter aliases (#231)")
	discoverCurateCmd.Flags().StringVar(&curateKind, "knowledge-kind", "", "L2 knowledge_kind: fact_sheet, ledger, design, note")
	discoverCurateCmd.Flags().StringVar(&curateVol, "volatility", "", "Volatility: evergreen, stateful")
	discoverCurateCmd.Flags().StringVar(&curateCanonical, "canonical-status", "", "Canonical status: canonical, active, draft, superseded, archived")
	discoverCurateCmd.Flags().StringVar(&curateSupersededBy, "superseded-by", "", "Natural key 'root_id:rel_path' of superseding doc")
	discoverCurateCmd.Flags().Float64Var(&curateAuthWeight, "authority-weight", 1.0, "Authority multiplier clamped to [0.5, 2.0]")
	discoverCurateCmd.Flags().StringVar(&curateVerifiedAt, "verified-at", "", "RFC3339 accuracy verification timestamp")
	discoverCurateCmd.Flags().BoolVar(&curateMarkEnriched, "mark-enriched", false, "Stamp enriched_hash = current content_hash")
	discoverCurateCmd.Flags().BoolVar(&curateClearAliases, "clear-aliases", false, "Clear curated aliases")
	discoverCurateCmd.Flags().BoolVar(&curateClearTags, "clear-tags", false, "Clear curated tags")
	discoverCurateCmd.Flags().BoolVar(&curateClearEnriched, "clear-enriched-summary", false, "Clear enriched_summary")
	discoverCurateCmd.Flags().BoolVar(&curateClearSuperseded, "clear-superseded-by", false, "Clear superseded_by")
	discoverCurateCmd.Flags().BoolVar(&curateClearVerified, "clear-verified-at", false, "Clear verified_at")
	discoverCurateCmd.Flags().BoolVar(&curateClearCanonical, "clear-canonical-status", false, "Clear canonical_status override")
	discoverCurateCmd.Flags().BoolVar(&curateClearRole, "clear-role", false, "Clear role override")
	discoverCurateCmd.Flags().BoolVar(&curateClearTitle, "clear-title", false, "Clear title override")
	discoverCurateCmd.Flags().BoolVar(&curateClearSummary, "clear-summary", false, "Clear summary override")
	discoverCurateCmd.Flags().BoolVar(&curateClearScope, "clear-scope", false, "Clear scope override")
	discoverCurateCmd.Flags().BoolVar(&curateRemove, "remove", false, "Remove target entry from curation.yaml (works even if file is deleted)")
	discoverCurateCmd.Flags().StringVar(&curateRenameTo, "rename-to", "", "Rename curation.yaml entry to new rel_path or root_id:rel_path")
	discoverCurateCmd.Flags().BoolVar(&curateMerge, "merge", false, "Merge into an existing destination entry on --rename-to (keeps existing destination fields, unions aliases/tags)")
	discoverCurateCmd.Flags().BoolVar(&curateForce, "force", false, "Overwrite an existing destination entry on --rename-to")
	discoverCurateCmd.Flags().StringVar(&curateRestoreID, "restore", "", "Restore earlier curation entry from a curation_history change_id (#236)")
	discoverCurateCmd.Flags().StringVar(&curateActor, "actor", "", "Curation actor (required unless $SIDERA_ACTOR is set; e.g. guardian-agent or a configured human_actors identity)")
	discoverCmd.AddCommand(discoverCurateCmd)
	rootCmd.AddCommand(discoverCmd)

	// -----------------------------------------------------------------------
	// reflect (+ subcommands: propose, feedback, dismiss)
	// -----------------------------------------------------------------------
	var refScope, refSince, refActor string
	var refTasks []string
	reflectCmd := &cobra.Command{
		Use:   "reflect",
		Short: "Run read-only diagnostic worklist, submit proposals, or record target feedback",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, refActor, "cli", false)
			if err != nil {
				return err
			}
			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "diagnose",
				Scope: refScope,
				Since: refSince,
				Tasks: refTasks,
				Actor: actor,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectCmd.Flags().StringVar(&refScope, "scope", "", "Scope prefix filter")
	reflectCmd.Flags().StringVar(&refSince, "since", "", "Optional RFC3339 lower-bound timestamp for direct_applies / shared_signals")
	reflectCmd.Flags().StringSliceVar(&refTasks, "task", nil, "Tasks: stale, duplicates, suspects, promotions, dormant_sources, drift, pending_proposals, unenriched_targets, version_conflicts, stale_stateful, search_telemetry, curation_anomalies, direct_applies, shared_signals")
	reflectCmd.Flags().StringVar(&refActor, "actor", "", "Caller identity (defaults to $SIDERA_ACTOR or cli)")

	var propID, propKind, propChangeKind, propRisk, propScope, propTargetRef, propTargetPath, propBaseSHA, propSig, propSummary, propRationale, propPatchFile, propDecision, propTargetPropID, propMode, propActor string
	var propEvidenceIDs []string
	reflectProposeCmd := &cobra.Command{
		Use:   "propose",
		Short: "Create, reinforce, or supersede a proposal via 4-way admission",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			// #134: Refuse SIDERA_ACTOR matching governance.human_actors on reflect propose too.
			actor, err := resolveCLIActorChecked(cfg, propActor, "cli", false)
			if err != nil {
				return err
			}
			var patchText string
			if propPatchFile != "" {
				b, err := os.ReadFile(propPatchFile)
				if err != nil {
					return fmt.Errorf("read --patch-file: %w", err)
				}
				patchText = string(b)
			}

			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "propose",
				Actor: actor,
				Proposal: &memory.ProposalDraft{
					ProposalID:       propID,
					Mode:             propMode,
					Decision:         propDecision,
					TargetProposalID: propTargetPropID,
					Kind:             propKind,
					ChangeKind:       propChangeKind,
					RiskClass:        propRisk,
					Scope:            propScope,
					TargetRef:        propTargetRef,
					TargetPath:       propTargetPath,
					BaseSHA:          propBaseSHA,
					Signature:        propSig,
					Summary:          propSummary,
					Rationale:        propRationale,
					Patch:            patchText,
					EvidenceIDs:      propEvidenceIDs,
				},
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectProposeCmd.Flags().StringVar(&propID, "id", "", "Optional caller-chosen proposal ID")
	reflectProposeCmd.Flags().StringVar(&propMode, "mode", "auto_check", "auto_check or force")
	reflectProposeCmd.Flags().StringVar(&propDecision, "decision", "", "Explicit decision: ADD, REINFORCE, SUPERSEDE, NOOP")
	reflectProposeCmd.Flags().StringVar(&propTargetPropID, "target-proposal-id", "", "Existing proposal ID for REINFORCE/SUPERSEDE")
	reflectProposeCmd.Flags().StringVar(&propKind, "kind", "", "Proposal kind: file_patch, promote_to_target, merge_memories, retire_source, flag_suspect, custom")
	reflectProposeCmd.Flags().StringVar(&propChangeKind, "change-kind", "", "File change kind: add, modify, delete")
	reflectProposeCmd.Flags().StringVar(&propRisk, "risk-class", "", "Policy risk class (from policy_file)")
	reflectProposeCmd.Flags().StringVar(&propScope, "scope", "", "Logical scope")
	reflectProposeCmd.Flags().StringVar(&propTargetRef, "target-ref", "", "Target ref (<root_id>:<rel_path> or entity ID)")
	reflectProposeCmd.Flags().StringVar(&propTargetPath, "target-path", "", "Relative target file path")
	reflectProposeCmd.Flags().StringVar(&propBaseSHA, "base-sha", "", "Target file SHA-256 at patch creation")
	reflectProposeCmd.Flags().StringVar(&propSig, "signature", "", "Dedup signature")
	reflectProposeCmd.Flags().StringVar(&propSummary, "summary", "", "One-line proposal summary")
	reflectProposeCmd.Flags().StringVar(&propRationale, "rationale", "", "Problem statement and rationale")
	reflectProposeCmd.Flags().StringVar(&propPatchFile, "patch-file", "", "Path to unified diff file")
	reflectProposeCmd.Flags().StringSliceVar(&propEvidenceIDs, "evidence-id", nil, "Supporting memory IDs")
	reflectProposeCmd.Flags().StringVar(&propActor, "actor", "", "Proposal author/reviser identity (defaults to $SIDERA_ACTOR or cli)")
	reflectCmd.AddCommand(reflectProposeCmd)

	var fbTargetKey, fbTargetID, fbSignal, fbNote, fbActor string
	reflectFeedbackCmd := &cobra.Command{
		Use:   "feedback",
		Short: "Record target usage/accuracy feedback (adopted, verified, misleading)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, fbActor, "cli", false)
			if err != nil {
				return err
			}
			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "feedback",
				Actor: actor,
				Feedback: &memory.TargetFeedbackInput{
					TargetKey: fbTargetKey,
					TargetID:  fbTargetID,
					Signal:    fbSignal,
					Note:      fbNote,
				},
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectFeedbackCmd.Flags().StringVar(&fbTargetKey, "target-key", "", "Natural target key 'root_id:rel_path'")
	reflectFeedbackCmd.Flags().StringVar(&fbTargetID, "target-id", "", "Target ID fallback")
	reflectFeedbackCmd.Flags().StringVar(&fbSignal, "signal", "", "Signal: adopted, verified, misleading, or clear_misleading")
	reflectFeedbackCmd.Flags().StringVar(&fbNote, "note", "", "Optional feedback note")
	reflectFeedbackCmd.Flags().StringVar(&fbActor, "actor", "", "Actor identity (defaults to $SIDERA_ACTOR or cli)")
	reflectCmd.AddCommand(reflectFeedbackCmd)

	var disKind, disKey, disReason, disActor string
	var disUndo, disList bool
	reflectDismissCmd := &cobra.Command{
		Use:   "dismiss",
		Short: "Dismiss, undo, or list reviewed diagnose findings (duplicate_pair, override_suspect, missing_target, or zero_hit_query)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !disList && strings.TrimSpace(disActor) == "" && strings.TrimSpace(os.Getenv("SIDERA_ACTOR")) == "" {
				return fmt.Errorf("%w: --actor or SIDERA_ACTOR is required for reflect dismiss (unless --list is used)", memory.ErrInvalidInput)
			}
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			actor := "cli"
			if !disList {
				actor, err = resolveCLIActorChecked(cfg, disActor, "", true)
				if err != nil {
					return err
				}
			}

			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "dismiss",
				Actor: actor,
				Dismiss: &memory.DismissInput{
					Kind:   disKind,
					Key:    disKey,
					Reason: disReason,
					Undo:   disUndo,
					List:   disList,
				},
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectDismissCmd.Flags().StringVar(&disKind, "kind", "", "Finding kind: duplicate_pair, override_suspect, missing_target, or zero_hit_query")
	reflectDismissCmd.Flags().StringVar(&disKey, "key", "", "Finding key: 'memA|memB', memory ID, 'root_id:rel_path', or query text")
	reflectDismissCmd.Flags().StringVar(&disReason, "reason", "", "Reason for dismissal")
	reflectDismissCmd.Flags().BoolVar(&disUndo, "undo", false, "Remove an existing dismissal")
	reflectDismissCmd.Flags().BoolVar(&disList, "list", false, "List active dismissals (optionally filtered by --kind)")
	reflectDismissCmd.Flags().StringVar(&disActor, "actor", "", "Authorized guardian/admin/human actor (required unless $SIDERA_ACTOR is set or --list is used)")
	reflectCmd.AddCommand(reflectDismissCmd)

	var compActor string
	reflectCompactSignalsCmd := &cobra.Command{
		Use:   "compact-signals",
		Short: "Fold cross-machine usage signal JSONL files in proposal_store/signals/ into summary counts (maintenance only)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()
			if strings.TrimSpace(compActor) == "" && strings.TrimSpace(os.Getenv("SIDERA_ACTOR")) == "" {
				return fmt.Errorf("%w: --actor or SIDERA_ACTOR is required for compact-signals", memory.ErrInvalidInput)
			}
			actor, err := resolveCLIActorChecked(cfg, compActor, "", true)
			if err != nil {
				return err
			}
			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "compact_signals",
				Actor: actor,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectCompactSignalsCmd.Flags().StringVar(&compActor, "actor", "", "Authorized guardian/maintenance or human actor")
	reflectCmd.AddCommand(reflectCompactSignalsCmd)

	rootCmd.AddCommand(reflectCmd)

	// -----------------------------------------------------------------------
	// resolve
	// -----------------------------------------------------------------------
	var resApprove, resReject, resRevert, resApplyWrite, resForce, resAllowProtected, resAllowFuzzy, resDryRun bool
	var resReason, resDeclaredReason, resActor, resPatchSHA, resExpectPostSHA string
	var resRev int
	resolveCmd := &cobra.Command{
		Use:   "resolve <proposal-id>",
		Short: "Approve, reject, or revert a governance proposal (requires --actor or SIDERA_ACTOR)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selected := 0
			decision := ""
			if resApprove {
				selected++
				decision = "approve"
			}
			if resReject {
				selected++
				decision = "reject"
			}
			if resRevert {
				selected++
				decision = "revert"
			}
			if selected != 1 {
				return fmt.Errorf("%w: specify exactly one of --approve, --reject, or --revert", memory.ErrInvalidInput)
			}
			// #67: Reject no-op / mismatched flag combinations.
			if resForce && !resRevert {
				return fmt.Errorf("%w: --force is only valid with --revert", memory.ErrInvalidInput)
			}
			if resApplyWrite && !resApprove {
				return fmt.Errorf("%w: --apply-write is only valid with --approve", memory.ErrInvalidInput)
			}
			if resAllowProtected && !resApprove {
				return fmt.Errorf("%w: --allow-protected is only valid with --approve", memory.ErrInvalidInput)
			}
			if resAllowFuzzy && !resApprove {
				return fmt.Errorf("%w: --allow-fuzzy is only valid with --approve", memory.ErrInvalidInput)
			}
			if strings.TrimSpace(resExpectPostSHA) != "" && !resApprove {
				return fmt.Errorf("%w: --expect-post-sha is only valid with --approve", memory.ErrInvalidInput)
			}
			// #97: Never default resolve actor to "cli" or a privileged identity.
			if strings.TrimSpace(resActor) == "" && strings.TrimSpace(os.Getenv("SIDERA_ACTOR")) == "" {
				return fmt.Errorf("%w: --actor or SIDERA_ACTOR is required for resolve", memory.ErrInvalidInput)
			}

			var eng *engine.CoreEngine
			var cfg config.Config
			var err error
			if resDryRun {
				eng, cfg, err = openEngineReadOnly(cmd.Context())
			} else {
				eng, cfg, err = openEngine(cmd.Context())
			}
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, resActor, "", true)
			if err != nil {
				return err
			}

			resp, err := eng.Resolve(cmd.Context(), memory.ResolveRequest{
				Mode:             "single",
				ProposalID:       args[0],
				Decision:         decision,
				ExpectedPatchRev: resRev,
				ExpectedPatchSHA: resPatchSHA,
				ExpectedPostSHA:  resExpectPostSHA,
				AllowFuzzy:       resAllowFuzzy,
				DryRun:           resDryRun,
				ApplyWrite:       resApplyWrite,
				Force:            resForce,
				AllowProtected:   resAllowProtected,
				DeclaredReason:   resDeclaredReason,
				Reason:           resReason,
				Actor:            actor,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	resolveCmd.Flags().BoolVar(&resApprove, "approve", false, "Approve the proposal")
	resolveCmd.Flags().BoolVar(&resReject, "reject", false, "Reject the proposal")
	resolveCmd.Flags().BoolVar(&resRevert, "revert", false, "Revert an applied proposal using its pre-write snapshot")
	resolveCmd.Flags().IntVar(&resRev, "rev", 0, "Expected patch_rev reviewed (required on guardian roots)")
	resolveCmd.Flags().StringVar(&resPatchSHA, "patch-sha", "", "Expected body patch_sha reviewed (required on guardian roots)")
	resolveCmd.Flags().StringVar(&resExpectPostSHA, "expect-post-sha", "", "Expected merged post_sha from --allow-fuzzy --dry-run (required with --allow-fuzzy on live apply)")
	resolveCmd.Flags().BoolVar(&resAllowFuzzy, "allow-fuzzy", false, "Explicitly allow 3-way fuzzy apply when target diverged from base_sha")
	resolveCmd.Flags().BoolVar(&resDryRun, "dry-run", false, "Run all policy/diff/lint checks without mutating disk, DB, or Markdown")
	resolveCmd.Flags().BoolVar(&resApplyWrite, "apply-write", false, "Write approved promote_to_target/file_patch content directly to the confined write_root file")
	resolveCmd.Flags().BoolVar(&resForce, "force", false, "Bypass revert safety checks (status=applied and post_sha match; human-only on guardian roots)")
	resolveCmd.Flags().BoolVar(&resAllowProtected, "allow-protected", false, "Explicitly authorize --approve on protected or human_only paths (configured human_actors only)")
	resolveCmd.Flags().StringVar(&resDeclaredReason, "declared-reason", "", "Optional declared bypass reason for worker --revert on require_review paths: human_approved or high_confidence")
	resolveCmd.Flags().StringVar(&resReason, "reason", "", "Resolution or revert note")
	resolveCmd.Flags().StringVar(&resActor, "actor", "", "Resolver identity (required unless $SIDERA_ACTOR is set)")
	rootCmd.AddCommand(resolveCmd)

	// -----------------------------------------------------------------------
	// write — unified single-call document add/update/delete (#210, #238)
	// -----------------------------------------------------------------------
	var docWrRootID, docWrTarget, docWrContent, docWrContentFile, docWrSummary, docWrRationale, docWrBaseSHA, docWrReason, docWrActor string
	var docWrDryRun, docWrDelete bool
	writeCmd := &cobra.Command{
		Use:   "write",
		Short: "Add, update, or delete a document under a writable root (derives diff and policy automatically)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if docWrContent != "" && docWrContentFile != "" {
				return fmt.Errorf("%w: specify either --content or --content-file, not both", memory.ErrInvalidInput)
			}
			body := docWrContent
			if docWrContentFile != "" {
				if docWrContentFile == "-" {
					b, err := io.ReadAll(cmd.InOrStdin())
					if err != nil {
						return fmt.Errorf("read stdin: %w", err)
					}
					body = string(b)
				} else {
					b, err := os.ReadFile(docWrContentFile)
					if err != nil {
						return fmt.Errorf("read --content-file %q: %w", docWrContentFile, err)
					}
					body = string(b)
				}
			}

			var eng *engine.CoreEngine
			var cfg config.Config
			var err error
			if docWrDryRun {
				eng, cfg, err = openEngineReadOnly(cmd.Context())
			} else {
				eng, cfg, err = openEngine(cmd.Context())
			}
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, docWrActor, "cli", false)
			if err != nil {
				return err
			}
			resp, err := eng.Write(cmd.Context(), memory.WriteRequest{
				Actor:      actor,
				RootID:     docWrRootID,
				TargetPath: docWrTarget,
				Content:    body,
				Delete:     docWrDelete,
				Summary:    docWrSummary,
				Rationale:  docWrRationale,
				BaseSHA:    docWrBaseSHA,
				Reason:     docWrReason,
				DryRun:     docWrDryRun,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	writeCmd.Flags().StringVar(&docWrRootID, "root-id", "", "Target root_id (optional if --target uses root_id:rel_path or one writable root exists)")
	writeCmd.Flags().StringVar(&docWrTarget, "target", "", "Target path relative to root (or 'root_id:rel_path') (required)")
	writeCmd.Flags().StringVar(&docWrContent, "content", "", "Full new file content (mutually exclusive with --content-file and --delete)")
	writeCmd.Flags().StringVar(&docWrContentFile, "content-file", "", "Path to file containing full new content (or '-' for stdin)")
	writeCmd.Flags().BoolVar(&docWrDelete, "delete", false, "Delete the target document (snapshot preserves full content for revert; requires --base-sha)")
	writeCmd.Flags().StringVar(&docWrSummary, "summary", "", "One-line summary of the change (required)")
	writeCmd.Flags().StringVar(&docWrRationale, "rationale", "", "Optional longer rationale")
	writeCmd.Flags().StringVar(&docWrBaseSHA, "base-sha", "", "SHA-256 of existing file bytes read before editing (omit for new files)")
	writeCmd.Flags().StringVar(&docWrReason, "reason", "", "Optional declared reason for review-gated paths: human_approved or high_confidence")
	writeCmd.Flags().StringVar(&docWrActor, "actor", "", "Caller identity (defaults to $SIDERA_ACTOR or cli)")
	writeCmd.Flags().BoolVar(&docWrDryRun, "dry-run", false, "Preview policy/lint/base outcome without writing disk, store, or SQLite")
	rootCmd.AddCommand(writeCmd)

	// -----------------------------------------------------------------------
	// watch — blocking event-driven watcher for continuous maintenance
	// -----------------------------------------------------------------------
	var watchCursor string
	var watchKinds []string
	var watchTimeout, watchPollMs, watchLimit int
	watchCmd := &cobra.Command{
		Use:   "watch",
		Short: "Block until new store events (direct applies, proposals, reverts, or signals) arrive",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			resp, err := eng.Watch(ctx, memory.WatchRequest{
				Cursor:         watchCursor,
				Kinds:          watchKinds,
				TimeoutSeconds: watchTimeout,
				PollIntervalMs: watchPollMs,
				Limit:          watchLimit,
			})
			if err != nil && !resp.TimedOut {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	watchCmd.Flags().StringVar(&watchCursor, "cursor", "", "Opaque cursor from previous watch call (omit to wait for new events; pass '0' to catch up from start)")
	watchCmd.Flags().StringSliceVar(&watchKinds, "kind", nil, "Optional event kinds: direct_apply, proposal_pending, proposal_updated, proposal_reverted, curation_updated, signal_misleading, signal_zero_hit")
	watchCmd.Flags().IntVar(&watchTimeout, "timeout", 0, "Max seconds to block waiting (0 = wait indefinitely until an event arrives or SIGINT/SIGTERM)")
	watchCmd.Flags().IntVar(&watchPollMs, "poll-ms", 1000, "Internal store poll interval in ms (default 1000, min 50)")
	watchCmd.Flags().IntVar(&watchLimit, "limit", 50, "Max events per wake-up batch")
	rootCmd.AddCommand(watchCmd)

	// -----------------------------------------------------------------------
	// install-base — render embedded base rules, skills, policy, and wiring (#214)
	// -----------------------------------------------------------------------
	var ibOut, ibRootDir, ibRootID, ibSideraBin, ibConfigFile, ibPolicyFile, ibWorkerActor, ibMaintActor, ibHumanActor string
	var ibDryRun, ibForce bool
	installBaseCmd := &cobra.Command{
		Use:   "install-base",
		Short: "Install Sidera's versioned base rules, worker/maintenance skills, policy template, and CLI/MCP wiring",
		RunE: func(cmd *cobra.Command, _ []string) error {
			bin := strings.TrimSpace(ibSideraBin)
			if bin == "" {
				if exe, err := os.Executable(); err == nil && exe != "" {
					bin = exe
				} else {
					bin = "sidera"
				}
			}
			cfgFile := strings.TrimSpace(ibConfigFile)
			if cfgFile == "" {
				cfgFile = strings.TrimSpace(cfgPath)
			}
			res, err := basekit.Install(basekit.InstallParams{
				OutDir:           ibOut,
				RootDir:          ibRootDir,
				RootID:           ibRootID,
				SideraBin:        bin,
				ConfigFile:       cfgFile,
				PolicyFile:       ibPolicyFile,
				WorkerActor:      ibWorkerActor,
				MaintenanceActor: ibMaintActor,
				HumanActor:       ibHumanActor,
				Version:          Version,
				Commit:           BuildCommit(),
				DryRun:           ibDryRun,
				Force:            ibForce,
			})
			if err != nil {
				return fmt.Errorf("%w: %v", memory.ErrInvalidInput, err)
			}
			return printJSON(cmd, res)
		},
	}
	installBaseCmd.Flags().StringVar(&ibOut, "out", "", "Destination directory for base rules, skills, policy template, and wiring (required; must be outside --root-dir)")
	installBaseCmd.Flags().StringVar(&ibRootDir, "root-dir", "", "Shared knowledge root directory path (required)")
	installBaseCmd.Flags().StringVar(&ibRootID, "root-id", "kb", "Root ID for --root-dir")
	installBaseCmd.Flags().StringVar(&ibSideraBin, "sidera-bin", "", "Path to sidera binary (defaults to current executable)")
	installBaseCmd.Flags().StringVar(&ibConfigFile, "config-file", "", "Path to memory.yaml (defaults to --config)")
	installBaseCmd.Flags().StringVar(&ibPolicyFile, "policy-file", "", "Path to root policy file (defaults to <out>/policies/guardian-policy.yaml)")
	installBaseCmd.Flags().StringVar(&ibWorkerActor, "worker-actor", "worker-1", "Default worker actor placeholder")
	installBaseCmd.Flags().StringVar(&ibMaintActor, "maintenance-actor", "guardian-agent", "Maintenance session actor placeholder")
	installBaseCmd.Flags().StringVar(&ibHumanActor, "human-actor", "human-admin", "Configured human operator actor placeholder")
	installBaseCmd.Flags().BoolVar(&ibDryRun, "dry-run", false, "List files that would be rendered without writing to disk")
	installBaseCmd.Flags().BoolVar(&ibForce, "force", false, "Overwrite existing modified files in --out")
	rootCmd.AddCommand(installBaseCmd)

	// -----------------------------------------------------------------------
	// revert <proposal-id> (thin CLI alias over Resolve(decision="revert"))
	// -----------------------------------------------------------------------
	var revReason, revDeclaredReason, revActor string
	var revForce, revDryRun bool
	revertCmd := &cobra.Command{
		Use:   "revert <proposal-id>",
		Short: "One-step rollback of an applied proposal using its pre-write snapshot (requires --actor or SIDERA_ACTOR)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// #97, #100 & #134: Require explicit actor (or non-human $SIDERA_ACTOR) on revert.
			if strings.TrimSpace(revActor) == "" && strings.TrimSpace(os.Getenv("SIDERA_ACTOR")) == "" {
				return fmt.Errorf("%w: --actor or SIDERA_ACTOR is required for revert", memory.ErrInvalidInput)
			}
			var eng *engine.CoreEngine
			var cfg config.Config
			var err error
			if revDryRun {
				eng, cfg, err = openEngineReadOnly(cmd.Context())
			} else {
				eng, cfg, err = openEngine(cmd.Context())
			}
			if err != nil {
				return err
			}
			defer eng.Close()

			actor, err := resolveCLIActorChecked(cfg, revActor, "", true)
			if err != nil {
				return err
			}

			resp, err := eng.Resolve(cmd.Context(), memory.ResolveRequest{
				Mode:           "single",
				ProposalID:     args[0],
				Decision:       "revert",
				DryRun:         revDryRun,
				Force:          revForce,
				Reason:         revReason,
				DeclaredReason: revDeclaredReason,
				Actor:          actor,
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	revertCmd.Flags().StringVar(&revReason, "reason", "", "Reason for reverting")
	revertCmd.Flags().StringVar(&revDeclaredReason, "declared-reason", "", "Optional declared bypass reason for review-gated paths: human_approved or high_confidence")
	revertCmd.Flags().BoolVar(&revForce, "force", false, "Force revert even if target file changed after apply or proposal status is not applied (human-only on guardian roots)")
	revertCmd.Flags().BoolVar(&revDryRun, "dry-run", false, "Validate revert checks without modifying disk or DB")
	revertCmd.Flags().StringVar(&revActor, "actor", "", "Actor identity performing revert (required unless $SIDERA_ACTOR is set)")
	rootCmd.AddCommand(revertCmd)

	// -----------------------------------------------------------------------
	// doctor
	// -----------------------------------------------------------------------
	doctorCmd := &cobra.Command{
		Use:   "doctor",
		Short: "Verify SQLite WAL, local disk safety, JSONB, FTS5/trigram, and database integrity",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, cfg, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			doc, err := eng.Doctor(cmd.Context())
			if err != nil {
				return err
			}
			dbAbs, _ := config.ExpandPath(cfg.Database.Path)
			policyErrs := eng.ValidateRootPolicies(cmd.Context())
			policyWarns := eng.ValidateRootPolicyWarnings(cmd.Context())
			docOut := map[string]any{
				"version":        Version,
				"commit":         BuildCommit(),
				"database":       dbAbs,
				"curation_file":  eng.CurationFilePath(),
				"proposal_store": eng.ProposalStorePath(),
				"health":         doc,
			}
			if warnings := eng.ConfigWarnings(cmd.Context()); len(warnings) > 0 {
				docOut["warnings"] = warnings
			}
			if len(policyWarns) > 0 {
				docOut["policy_warnings"] = policyWarns
			}
			if len(policyErrs) > 0 {
				docOut["policy_errors"] = policyErrs
			}
			if err := printJSON(cmd, docOut); err != nil {
				return err
			}
			var failures []string
			if !doc.IntegrityOK {
				failures = append(failures, "integrity_ok=false")
			}
			if !doc.FTS5Support {
				failures = append(failures, "fts5_support=false")
			}
			if !doc.JSONBSupport {
				failures = append(failures, "jsonb_support=false")
			}
			if cfg.Search.EnableTrigram && !doc.TrigramReady {
				failures = append(failures, "trigram_ready=false")
			}
			if !cfg.Database.AllowNetworkFS && !doc.LocalDiskOK {
				failures = append(failures, "local_disk_ok=false")
			}
			if len(policyErrs) > 0 {
				return fmt.Errorf("%w: doctor policy checks failed: %s", memory.ErrInvalidInput, strings.Join(policyErrs, "; "))
			}
			if len(failures) > 0 {
				return fmt.Errorf("doctor checks failed: %s", strings.Join(failures, ", "))
			}
			return nil
		},
	}
	rootCmd.AddCommand(doctorCmd)

	return rootCmd
}

// resolveCLIActorChecked resolves actor from explicit --actor flag, else $SIDERA_ACTOR,
// else fallback. #134: NEVER allows $SIDERA_ACTOR to confer a governance.human_actors
// identity (or legacy "human") so an operator shell env can never silently grant human
// authority to sub-agent sessions.
func resolveCLIActorChecked(cfg config.Config, flagVal, fallback string, required bool) (string, error) {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s, nil
	}
	if env := strings.TrimSpace(os.Getenv("SIDERA_ACTOR")); env != "" {
		if cfg.IsHumanActor(env) || strings.EqualFold(env, "human") {
			return "", fmt.Errorf("%w: SIDERA_ACTOR is set to a human operator identity; agents must pass their own --actor (for example --actor guardian-agent or --actor worker-1)", memory.ErrForbidden)
		}
		return env, nil
	}
	if required {
		return "", fmt.Errorf("%w: --actor or SIDERA_ACTOR is required (set SIDERA_ACTOR only to agent identities; human actions require explicit --actor)", memory.ErrInvalidInput)
	}
	return fallback, nil
}

func printJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
