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

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/index"
	mcpadapter "github.com/anonymous-corgi/sidera/internal/mcp"
	"github.com/spf13/cobra"
)

const Version = "0.6.2"

var Commit = ""

func BuildCommit() string {
	if c := strings.TrimSpace(Commit); c != "" {
		return c
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi != nil {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				return s.Value[:min(len(s.Value), 12)]
			}
		}
	}
	return "dev"
}

func NewRootCmd() *cobra.Command {
	var cfgPath, homeDir string
	var asJSON bool

	withCfg := func(fn func(config.Config) error) error {
		cfg, err := config.Load(config.LoadOptions{ConfigPath: cfgPath, HomeDir: homeDir})
		if err != nil {
			return err
		}
		return fn(cfg)
	}
	withIndex := func(ctx context.Context, mode string, fn func(*index.Index, config.Config) error) error {
		return withCfg(func(cfg config.Config) error {
			openFn := index.Open
			switch mode {
			case "rebuild":
				openFn = index.OpenForRebuild
			case "ro":
				openFn = index.OpenReadOnly
			case "read-cmd":
				openFn = index.OpenForReadCommand
			}
			idx, err := openFn(ctx, cfg)
			if err != nil {
				return err
			}
			defer idx.Close()
			return fn(idx, cfg)
		})
	}
	emit := func(cmd *cobra.Command, v any, warns []string, textFn func(io.Writer)) error {
		if asJSON {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(v)
		}
		textFn(cmd.OutOrStdout())
		for _, warn := range warns {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warn)
		}
		return nil
	}

	rootCmd := &cobra.Command{
		Use: "sidera", Short: "Sidera — Simple local file index with plain-copy safety backups",
		Version: fmt.Sprintf("%s (%s)", Version, BuildCommit()), SilenceUsage: true, SilenceErrors: true,
	}
	pf := rootCmd.PersistentFlags()
	pf.StringVarP(&cfgPath, "config", "c", "", "Path to sidera.yaml (default <home>/sidera.yaml)")
	pf.StringVar(&homeDir, "home", "", "Sidera home directory (default $SIDERA_HOME or "+config.DefaultHome+")")
	pf.BoolVar(&asJSON, "json", false, "Output JSON")

	var initForce bool
	initCmd := &cobra.Command{
		Use: "init", Short: "Create starter sidera.yaml and initialize the local SQLite cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedHome, targetCfg, err := config.ResolveHomeAndConfig(config.LoadOptions{ConfigPath: cfgPath, HomeDir: homeDir})
			if err != nil {
				return err
			}
			if _, statErr := os.Stat(targetCfg); statErr == nil && !initForce {
				fmt.Fprintf(cmd.OutOrStdout(), "Config %s already exists (use --force to overwrite); initializing index...\n", targetCfg)
			} else {
				explicitHome := ""
				if strings.TrimSpace(homeDir) != "" {
					explicitHome = resolvedHome
				}
				starter := config.Starter(explicitHome)
				if err := config.WriteYAML(targetCfg, starter); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Wrote config: %s\n", targetCfg)
			}
			cfgPath = targetCfg
			return withIndex(cmd.Context(), "rw", func(_ *index.Index, cfg config.Config) error {
				fmt.Fprintf(cmd.OutOrStdout(), "Initialized index database: %s\n", cfg.Database)
				return nil
			})
		},
	}
	initCmd.Flags().BoolVar(&initForce, "force", false, "Overwrite existing sidera.yaml")

	var discRebuild bool
	discoverCmd := &cobra.Command{
		Use: "discover", Short: "Scan roots, update index, and capture changed backups",
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode := "rw"
			if discRebuild {
				mode = "rebuild"
			}
			return withIndex(cmd.Context(), mode, func(idx *index.Index, _ config.Config) error {
				res, err := idx.Discover(cmd.Context(), index.DiscoverOptions{Rebuild: discRebuild})
				if err != nil {
					return err
				}
				if err := emit(cmd, res, res.Warnings, func(w io.Writer) {
					if res.BackupFailures > 0 || res.Status != "ok" {
						fmt.Fprintf(w, "indexed=%d removed=%d links=%d backups=%d backup_failures=%d skipped=%d status=%s\n",
							res.IndexedCount, res.RemovedCount, res.LinksIndexed, res.BackupsCaptured, res.BackupFailures, res.SkippedFiles, res.Status)
					} else {
						fmt.Fprintf(w, "indexed=%d removed=%d links=%d backups=%d skipped=%d\n",
							res.IndexedCount, res.RemovedCount, res.LinksIndexed, res.BackupsCaptured, res.SkippedFiles)
					}
				}); err != nil {
					return err
				}
				if res.Status == "aborted" {
					return fmt.Errorf("%w: discover commit aborted after retry; re-run 'sidera discover'", index.ErrAborted)
				}
				return nil
			})
		},
	}
	discoverCmd.Flags().BoolVar(&discRebuild, "rebuild", false, "Drop and rebuild SQLite cache")

	var recReq index.RecallRequest
	recallCmd := &cobra.Command{
		Use: "recall [query]", Short: "Search indexed files with dual FTS5, CJK trigram, path lookup, and ranking",
		RunE: func(cmd *cobra.Command, args []string) error {
			return withIndex(cmd.Context(), "read-cmd", func(idx *index.Index, _ config.Config) error {
				req := recReq
				req.Query = strings.Join(args, " ")
				resp, err := idx.Recall(cmd.Context(), req)
				if err != nil {
					return err
				}
				return emit(cmd, resp, nil, func(w io.Writer) { printRecallText(w, resp, req.Explain) })
			})
		},
	}
	rf := recallCmd.Flags()
	rf.StringVar(&recReq.Root, "root", "", "Filter by root ID")
	rf.StringVar(&recReq.Scope, "scope", "", "Filter by scope")
	rf.StringVar(&recReq.Role, "role", "", "Filter by role")
	rf.StringSliceVar(&recReq.Tags, "tag", nil, "Filter by tag")
	rf.IntVar(&recReq.Limit, "limit", 0, "Maximum results (default 8)")
	rf.BoolVar(&recReq.Explain, "explain", false, "Include score breakdown")

	var catReq index.CatalogRequest
	catCmd := &cobra.Command{
		Use: "catalog", Short: "Inspect read-only catalog views: l0, index, roots, targets",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withIndex(cmd.Context(), "read-cmd", func(idx *index.Index, _ config.Config) error {
				resp, err := idx.Catalog(cmd.Context(), catReq)
				if err != nil {
					return err
				}
				return emit(cmd, resp, nil, func(w io.Writer) { printCatalogText(w, resp) })
			})
		},
	}
	cf := catCmd.Flags()
	cf.StringVar(&catReq.View, "view", "", "View: l0 (default), index, roots, targets (implied by --changed-since)")
	cf.StringVar(&catReq.Scope, "scope", "", "Filter by scope prefix")
	cf.IntVar(&catReq.MaxTokens, "max-tokens", 0, "Approximate token budget")
	cf.StringVar(&catReq.ChangedSince, "changed-since", "", "Filter targets changed within duration (e.g. 24h, 7d) or RFC3339")
	cf.IntVar(&catReq.Limit, "limit", 0, "Maximum items")

	var histShow string
	historyCmd := &cobra.Command{
		Use: "history <path>", Short: "List backup copies for an absolute file path, or output one copy with --show", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCfg(func(cfg config.Config) error {
				resp, err := index.HistoryFromConfig(cmd.Context(), cfg, args[0], histShow)
				if err != nil {
					return err
				}
				return emit(cmd, resp, resp.Warnings, func(w io.Writer) {
					if histShow != "" {
						fmt.Fprint(w, resp.Content)
						return
					}
					if len(resp.Entries) == 0 {
						fmt.Fprintf(w, "no backups for %s\n", resp.Path)
						return
					}
					for _, e := range resp.Entries {
						fmt.Fprintf(w, "%d  %s  %s  %7dB  %04o  %s\n", e.Index, e.SHA16, e.ModTime, e.Size, e.Mode.Perm(), e.Filename)
					}
				})
			})
		},
	}
	historyCmd.Flags().StringVar(&histShow, "show", "", "Output raw contents of <index|sha-prefix|previous>")

	restoreCmd := &cobra.Command{
		Use: "restore <path> [<index|sha-prefix|previous>]", Short: "Restore a previous (or selected) backup copy for an absolute file path", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCfg(func(cfg config.Config) error {
				sel := ""
				if len(args) == 2 {
					sel = args[1]
				}
				res, err := index.RestoreFromConfig(cmd.Context(), cfg, args[0], sel)
				if err != nil {
					return err
				}
				return emit(cmd, res, res.Warnings, func(w io.Writer) {
					extra := ""
					if res.CapturedCurrent != nil {
						extra = fmt.Sprintf(" (captured current as %s)", res.CapturedCurrent.SHA16)
					} else if res.CurrentAlreadyBackedUp {
						extra = " (current already backed up)"
					}
					fmt.Fprintf(w, "restored %s from %s (%s, %d bytes, mode %s)%s\n", res.Path, res.RestoredFrom.SHA16, res.RestoredFrom.ModTime, res.Bytes, res.Mode, extra)
				})
			})
		},
	}

	doctorCmd := &cobra.Command{
		Use: "doctor", Short: "Check config, roots, backup store, and SQLite FTS5 health",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withCfg(func(cfg config.Config) error {
				res, err := index.DoctorFromConfig(cmd.Context(), cfg)
				if err != nil {
					return err
				}
				return emit(cmd, res, res.Warnings, func(w io.Writer) {
					fmt.Fprintf(w, "home=%s\ndb=%s (local=%v, wal=%s, schema=%d, integrity=%v)\nfts5=%v trigram=%v roots=%d targets=%d\nbackup=%s (writable=%v)\n",
						res.Home, res.DatabasePath, res.LocalDiskOK, res.JournalMode, res.SchemaVersion, res.IntegrityOK,
						res.FTS5Ready, res.TrigramReady, res.RootCount, res.TargetCount, res.BackupDir, res.BackupWritable)
				})
			})
		},
	}

	mcpCmd := &cobra.Command{
		Use: "mcp", Short: "Run Sidera MCP server over stdio with background auto-scan",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return withIndex(ctx, "rw", func(idx *index.Index, cfg config.Config) error {
				return mcpadapter.RunStdio(ctx, idx, mcpadapter.Options{
					Version: Version, Commit: BuildCommit(),
					AutoScan: cfg.Backup.AutoScan.Duration(), LogWriter: cmd.ErrOrStderr(),
				})
			})
		},
	}

	versionCmd := &cobra.Command{
		Use: "version", Short: "Print Sidera version",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "sidera %s (%s)\n", Version, BuildCommit())
		},
	}

	rootCmd.AddCommand(initCmd, discoverCmd, recallCmd, catCmd, historyCmd, restoreCmd, doctorCmd, mcpCmd, versionCmd)
	return rootCmd
}

func printRecallText(w io.Writer, resp index.RecallResponse, explain bool) {
	if len(resp.Targets) == 0 {
		fmt.Fprintln(w, "no matching targets")
		return
	}
	for i, t := range resp.Targets {
		fmt.Fprintf(w, "%d. %s [%s] (score=%.3f) — %s\n", i+1, t.Path, t.Role, t.Score, t.Title)
		if t.Summary != "" {
			fmt.Fprintf(w, "   %s\n", t.Summary)
		}
		if explain && t.ScoreBreakdown != nil {
			b := t.ScoreBreakdown
			fmt.Fprintf(w, "   explain: base=%.3f cov=%.3f rel=%.3f scope=%.2f role=%.2f canon=%.2f auth=%.2f inlink=%.2f fresh=%.2f prior=%.3f(gated=%v) dem=%.2f final=%.3f\n",
				b.BaseRel, b.Coverage, b.Relevance, b.ScopeBoost, b.RolePrior, b.CanonicalPrior, b.AuthorityWeight, b.InlinkBoost, b.FreshnessMult, b.PriorClamped, b.PriorGated, b.DemotionMult, b.FinalScore)
		}
	}
}

func printCatalogText(w io.Writer, resp index.CatalogResponse) {
	switch resp.View {
	case "roots":
		for _, r := range resp.Roots {
			fmt.Fprintf(w, "%s\t%s\trole=%s\ttargets=%d\n", r.RootID, r.Path, r.DefaultRole, r.TargetCount)
		}
	case "index":
		for _, e := range resp.IndexEntries {
			fmt.Fprintf(w, "%s\t%s — %s\n", e.Path, e.Title, e.WhenToUse)
		}
	case "targets":
		for _, t := range resp.Targets {
			fmt.Fprintf(w, "%s\t[%s]\tchanged=%s\t%s\n", t.Path, t.Role, t.ContentChangedAt, t.Title)
		}
	default:
		fmt.Fprintf(w, "roots (%d):\n", len(resp.Roots))
		for _, r := range resp.Roots {
			fmt.Fprintf(w, "  %s\t%s (%s, %d targets)\n", r.RootID, r.Path, r.DefaultRole, r.TargetCount)
		}
		fmt.Fprintf(w, "scopes (%d):\n", len(resp.Scopes))
		for _, s := range resp.Scopes {
			fmt.Fprintf(w, "  %s (%d)\n", s.Scope, s.TargetCount)
		}
		if len(resp.Targets) > 0 {
			fmt.Fprintf(w, "targets (%d/%d):\n", len(resp.Targets), resp.TargetsTotal)
			for _, t := range resp.Targets {
				fmt.Fprintf(w, "  %s [%s] — %s\n", t.Path, t.Role, t.Title)
			}
		}
	}
}
