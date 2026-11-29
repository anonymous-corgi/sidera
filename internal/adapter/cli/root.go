package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/anonymous-corgi/sidera/internal/adapter/httpapi"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/adapter/mcp"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/spf13/cobra"
)

const Version = "0.1.0"

// NewRootCmd constructs the Sidera Cobra CLI tree.
func NewRootCmd() *cobra.Command {
	var cfgPath string
	var dbOverride string

	openEngine := func(ctx context.Context) (*engine.CoreEngine, config.Config, error) {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return nil, cfg, err
		}
		if dbOverride != "" {
			cfg.Database.Path = dbOverride
		}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			return nil, cfg, err
		}
		return eng, cfg, nil
	}

	rootCmd := &cobra.Command{
		Use:     "sidera",
		Short:   "Sidera — Host-agnostic, federated agent memory & knowledge atlas",
		Version: Version,
	}
	rootCmd.PersistentFlags().StringVarP(&cfgPath, "config", "c", "", "Path to memory.yaml (defaults to SIDERA_CONFIG or ./memory.yaml)")
	rootCmd.PersistentFlags().StringVar(&dbOverride, "db", "", "Override SQLite database path (or set SIDERA_DB)")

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
				} else {
					targetCfg = "memory.yaml"
				}
			}
			cfg := config.Default()
			if dbOverride != "" {
				cfg.Database.Path = dbOverride
			}
			if _, err := os.Stat(targetCfg); err == nil && !initForce {
				fmt.Fprintf(cmd.OutOrStdout(), "Config %s already exists (use --force to overwrite); initializing database...\n", targetCfg)
				loaded, lerr := config.Load(targetCfg)
				if lerr != nil {
					return lerr
				}
				cfg = loaded
				if dbOverride != "" {
					cfg.Database.Path = dbOverride
				}
			} else {
				if err := config.WriteYAML(targetCfg, cfg); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Wrote blank-slate config: %s\n", targetCfg)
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
	var disableResolve bool
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run Sidera MCP server over stdio",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			eng, _, err := openEngine(ctx)
			if err != nil {
				return err
			}
			defer eng.Close()

			return mcpadapter.RunStdio(ctx, eng, mcpadapter.Options{
				Version:        Version,
				DisableResolve: disableResolve,
			})
		},
	}
	mcpCmd.Flags().BoolVar(&disableResolve, "disable-resolve", false, "Do not expose sidera_resolve over MCP (enforce CLI/admin-only approval)")
	rootCmd.AddCommand(mcpCmd)

	// -----------------------------------------------------------------------
	// serve
	// -----------------------------------------------------------------------
	var listenOverride string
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

			fmt.Fprintf(cmd.ErrOrStderr(), "Sidera HTTP server listening on %s\n", listen)
			return httpapi.Serve(ctx, eng, httpapi.Options{
				ListenAddr: listen,
				AuthToken:  authToken,
				AdminToken: adminToken,
				Version:    Version,
			})
		},
	}
	serveCmd.Flags().StringVar(&listenOverride, "listen", "", "Override HTTP listen address (e.g. 127.0.0.1:8765)")
	rootCmd.AddCommand(serveCmd)

	// -----------------------------------------------------------------------
	// catalog
	// -----------------------------------------------------------------------
	var catView, catScope, catStatus, catEntity string
	var catDormant bool
	var catLimit int
	catalogCmd := &cobra.Command{
		Use:   "catalog",
		Short: "Inspect Sidera's L0 atlas, roots, targets, sources, proposals, or audit log",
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
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	catalogCmd.Flags().StringVar(&catView, "view", "l0", "View: l0, roots, targets, sources, proposals, audit")
	catalogCmd.Flags().StringVar(&catScope, "scope", "", "Filter by scope prefix")
	catalogCmd.Flags().StringVar(&catStatus, "status", "", "Filter by status")
	catalogCmd.Flags().StringVar(&catEntity, "entity-id", "", "Filter audit log by entity_id")
	catalogCmd.Flags().BoolVar(&catDormant, "include-dormant", false, "Include dormant sources/disabled roots")
	catalogCmd.Flags().IntVar(&catLimit, "limit", 0, "Maximum items to return")
	rootCmd.AddCommand(catalogCmd)

	// -----------------------------------------------------------------------
	// recall
	// -----------------------------------------------------------------------
	var recScope, recSourceID, recAsOf string
	var recIDs, recInclude, recTypes, recTags []string
	var recPayload, recArchived bool
	var recLimit int
	recallCmd := &cobra.Command{
		Use:   "recall [query]",
		Short: "Search memories, indexed skills/knowledge targets, and registered external sources",
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			resp, err := eng.Recall(cmd.Context(), memory.RecallRequest{
				Scope:           recScope,
				SourceID:        recSourceID,
				Query:           strings.Join(args, " "),
				IDs:             recIDs,
				Include:         recInclude,
				MemoryTypes:     recTypes,
				Tags:            recTags,
				IncludePayload:  recPayload,
				IncludeArchived: recArchived,
				AsOf:            recAsOf,
				Limit:           recLimit,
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
	recallCmd.Flags().BoolVar(&recArchived, "archived", false, "Include archived memories")
	recallCmd.Flags().StringVar(&recAsOf, "as-of", "", "RFC3339 bi-temporal timestamp")
	recallCmd.Flags().IntVar(&recLimit, "limit", 0, "Result limit per layer")
	rootCmd.AddCommand(recallCmd)

	// -----------------------------------------------------------------------
	// record
	// -----------------------------------------------------------------------
	var wrScope, wrType, wrTitle, wrSummary, wrDecision, wrTargetID, wrOverrideID, wrOp, wrMode, wrSourceRef, wrPayloadJSON, wrReason string
	var wrTags, wrEntities []string
	var wrPin bool
	recordCmd := &cobra.Command{
		Use:   "record",
		Short: "Store or update a memory using 4-way admission or state ops",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			var payload map[string]any
			if wrPayloadJSON != "" {
				if err := json.Unmarshal([]byte(wrPayloadJSON), &payload); err != nil {
					return fmt.Errorf("parse --payload JSON: %w", err)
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
					Actor:            "cli",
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
	recordCmd.Flags().StringVar(&wrOverrideID, "override-id", "", "Memory ID to increment override_count")
	recordCmd.Flags().StringVar(&wrOp, "op", "", "State op: override, pin, unpin, archive, restore")
	recordCmd.Flags().StringVar(&wrMode, "mode", "auto_check", "auto_check or force")
	recordCmd.Flags().StringSliceVar(&wrTags, "tag", nil, "Tags")
	recordCmd.Flags().StringSliceVar(&wrEntities, "entity", nil, "Entities")
	recordCmd.Flags().StringVar(&wrPayloadJSON, "payload", "", "JSON object payload")
	recordCmd.Flags().StringVar(&wrSourceRef, "source-ref", "", "Provenance reference")
	recordCmd.Flags().StringVar(&wrReason, "reason", "", "Reason")
	recordCmd.Flags().BoolVar(&wrPin, "pin", false, "Pin memory")
	rootCmd.AddCommand(recordCmd)

	// -----------------------------------------------------------------------
	// discover
	// -----------------------------------------------------------------------
	var discPresat []string
	var discAccessMode, discRole, discRootID, discScope string
	var discCheckDrift bool
	var discMaxDepth int
	discoverCmd := &cobra.Command{
		Use:   "discover",
		Short: "Presaturate roots, check filesystem drift, or register roots/sources",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			var req memory.DiscoverRequest
			req.Actor = "cli"
			if discCheckDrift {
				req.Mode = "check_drift"
				req.RootID = discRootID
				req.Scope = discScope
			} else {
				req.Mode = "presaturate"
				req.RootPaths = discPresat
				req.AccessMode = discAccessMode
				req.Role = discRole
				req.MaxDepth = discMaxDepth
			}

			resp, err := eng.Discover(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	discoverCmd.Flags().StringSliceVar(&discPresat, "presaturate", nil, "Directory path(s) to presaturate (empty scans all registered roots)")
	discoverCmd.Flags().StringVar(&discAccessMode, "access-mode", "scan_only", "Access mode for newly registered roots: scan_only, write_target, read_write")
	discoverCmd.Flags().StringVar(&discRole, "role", "reference", "Default role for newly registered roots")
	discoverCmd.Flags().BoolVar(&discCheckDrift, "check-drift", false, "Check SHA-256 drift on indexed targets")
	discoverCmd.Flags().StringVar(&discRootID, "root-id", "", "Filter drift check by root_id")
	discoverCmd.Flags().StringVar(&discScope, "scope", "", "Filter drift check by scope")
	discoverCmd.Flags().IntVar(&discMaxDepth, "max-depth", 5, "Max recursion depth")
	rootCmd.AddCommand(discoverCmd)

	// -----------------------------------------------------------------------
	// reflect
	// -----------------------------------------------------------------------
	var refScope string
	var refTasks []string
	reflectCmd := &cobra.Command{
		Use:   "reflect",
		Short: "Run read-only diagnostic worklist for a Maintenance Conversation Session",
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			resp, err := eng.Reflect(cmd.Context(), memory.ReflectRequest{
				Mode:  "diagnose",
				Scope: refScope,
				Tasks: refTasks,
				Actor: "cli",
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	reflectCmd.Flags().StringVar(&refScope, "scope", "", "Scope prefix filter")
	reflectCmd.Flags().StringSliceVar(&refTasks, "task", nil, "Tasks: stale, duplicates, suspects, promotions, dormant_sources, drift")
	rootCmd.AddCommand(reflectCmd)

	// -----------------------------------------------------------------------
	// resolve
	// -----------------------------------------------------------------------
	var resApprove, resReject, resApplyWrite bool
	var resReason string
	resolveCmd := &cobra.Command{
		Use:   "resolve <proposal-id>",
		Short: "Approve or reject a pending governance proposal",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			decision := ""
			if resApprove && !resReject {
				decision = "approve"
			} else if resReject && !resApprove {
				decision = "reject"
			} else {
				return fmt.Errorf("specify exactly one of --approve or --reject")
			}

			eng, _, err := openEngine(cmd.Context())
			if err != nil {
				return err
			}
			defer eng.Close()

			resp, err := eng.Resolve(cmd.Context(), memory.ResolveRequest{
				ProposalID: args[0],
				Decision:   decision,
				ApplyWrite: resApplyWrite,
				Reason:     resReason,
				Actor:      "human-cli",
			})
			if err != nil {
				return err
			}
			return printJSON(cmd, resp)
		},
	}
	resolveCmd.Flags().BoolVar(&resApprove, "approve", false, "Approve the proposal")
	resolveCmd.Flags().BoolVar(&resReject, "reject", false, "Reject the proposal")
	resolveCmd.Flags().BoolVar(&resApplyWrite, "apply-write", false, "Write approved promote_to_target content directly to the confined write_root file")
	resolveCmd.Flags().StringVar(&resReason, "reason", "", "Resolution note")
	rootCmd.AddCommand(resolveCmd)

	// -----------------------------------------------------------------------
	// doctor
	// -----------------------------------------------------------------------
	doctorCmd := &cobra.Command{
		Use:   "doctor",
		Short: "Verify SQLite WAL, JSONB, FTS5/trigram, and database integrity",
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
			return printJSON(cmd, map[string]any{
				"database": dbAbs,
				"health":   doc,
			})
		},
	}
	rootCmd.AddCommand(doctorCmd)

	return rootCmd
}

func printJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
