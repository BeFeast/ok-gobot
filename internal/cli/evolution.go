package cli

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/evolution/proposer"
	"ok-gobot/internal/storage"
)

// newEvolutionCommand returns the `evolution` top-level CLI command.
func newEvolutionCommand(cfg *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "evolution",
		Short: "Inspect and manage the agent self-evolution loop",
	}

	cmd.AddCommand(newEvolutionGateCommand(cfg))
	cmd.AddCommand(newEvolutionStatusCommand(cfg))
	cmd.AddCommand(newEvolutionHistoryCommand(cfg))
	cmd.AddCommand(newEvolutionRollbackCommand(cfg))
	cmd.AddCommand(newEvolutionMetricsCommand(cfg))
	cmd.AddCommand(newEvolutionMineCommand(cfg))
	cmd.AddCommand(newEvolutionProposeCommand(cfg))

	return cmd
}

// --- status ---

func newEvolutionStatusCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show current evolution configuration and latest version",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()

			fmt.Fprintf(out, "Evolution loop:   %v\n", cfg.Evolution.Enabled)
			fmt.Fprintf(out, "Tasks per cycle:  %d\n", cfg.Evolution.TasksPerCycle)
			fmt.Fprintf(out, "Proposal width:   %d\n", cfg.Evolution.ProposalWidth)
			fmt.Fprintf(out, "Gate attempts:    %d\n", cfg.Evolution.GateAttempts)
			fmt.Fprintf(out, "Max diff:         %.0f%%\n", cfg.Evolution.MaxDiffPercent*100)
			fmt.Fprintf(out, "Benchmarks dir:   %s\n", cfg.Evolution.BenchmarksDir)
			fmt.Fprintf(out, "Evolution dir:    %s\n", cfg.Evolution.EvolutionDir)

			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			latest, err := store.GetLatestEvolutionVersion()
			if err != nil {
				return fmt.Errorf("get latest version: %w", err)
			}

			fmt.Fprintln(out)
			hash, err := evolution.NewConfigured(cfg, store).LiveHash()
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Live HARNESS.md SHA256: %s\n", hash)
			if latest == nil {
				fmt.Fprintln(out, "Current version: baseline (no active snapshot)")
				return nil
			}

			fmt.Fprintf(out, "Current version:  v%d\n", latest.Version)
			if hash == latest.ConfigHash {
				fmt.Fprintln(out, "Snapshot match: yes")
			} else {
				fmt.Fprintln(out, "Snapshot match: no (drift detected)")
			}
			fmt.Fprintf(out, "Benchmark score:  %.2f\n", latest.BenchmarkScore)
			fmt.Fprintf(out, "Promoted at:      %s\n", latest.PromotedAt)
			if latest.RolledBackAt != "" {
				fmt.Fprintf(out, "Rolled back at:   %s\n", latest.RolledBackAt)
			}
			if latest.Notes != "" {
				fmt.Fprintf(out, "Notes:\n%s\n", latest.Notes)
			}

			// Summary of recent metrics.
			summary, err := store.SummarizeRecentMetrics(100)
			if err != nil {
				return fmt.Errorf("get metrics summary: %w", err)
			}
			fmt.Fprintln(out)
			fmt.Fprintf(out, "Recent tasks:     %d\n", summary.Total)
			if summary.Total > 0 {
				fmt.Fprintf(out, "Success rate:     %.1f%%\n", summary.SuccessRate*100)
				fmt.Fprintf(out, "Avg tokens:       %.0f\n", summary.AvgTokens)
				fmt.Fprintf(out, "Avg duration:     %.0fs\n", summary.AvgDurationMS/1000)
			}
			return nil
		},
	}
}

// --- history ---

func newEvolutionHistoryCommand(cfg *config.Config) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "history",
		Short: "List all evolution version records",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			versions, err := store.ListEvolutionVersions(limit)
			if err != nil {
				return fmt.Errorf("list versions: %w", err)
			}

			if len(versions) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No evolution history found.")
				return nil
			}

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "VERSION\tSCORE\tHASH\tPROMOTED\tROLLED BACK")
			for _, v := range versions {
				rolledBack := "-"
				if v.RolledBackAt != "" {
					rolledBack = formatTime(v.RolledBackAt)
				}
				fmt.Fprintf(w, "v%d\t%.2f\t%s\t%s\t%s\n",
					v.Version,
					v.BenchmarkScore,
					v.ConfigHash,
					formatTime(v.PromotedAt),
					rolledBack,
				)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum number of versions to show")
	return cmd
}

// --- rollback ---

func newEvolutionRollbackCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "rollback [version]",
		Short: "Restore HARNESS.md from before the specified promotion (default latest)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			var version int
			if len(args) > 0 {
				version, err = strconv.Atoi(strings.TrimPrefix(args[0], "v"))
				if err != nil || version <= 0 {
					return fmt.Errorf("invalid version %q", args[0])
				}
			}
			parent, err := evolution.NewConfigured(cfg, store).Rollback(version)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Restored HARNESS.md. Active version: v%d\n", parent)
			return nil
		},
	}
}

// --- metrics ---

func newEvolutionMetricsCommand(cfg *config.Config) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "metrics",
		Short: "Show recent task execution metrics",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			summary, err := store.SummarizeRecentMetrics(limit)
			if err != nil {
				return fmt.Errorf("summarize metrics: %w", err)
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Tasks analyzed:   %d\n", summary.Total)
			if summary.Total == 0 {
				fmt.Fprintln(out, "No task metrics recorded yet.")
				return nil
			}
			fmt.Fprintf(out, "Successes:        %d\n", summary.Successes)
			fmt.Fprintf(out, "Failures:         %d\n", summary.Failures)
			fmt.Fprintf(out, "Success rate:     %.1f%%\n", summary.SuccessRate*100)
			fmt.Fprintf(out, "Avg tokens:       %.0f\n", summary.AvgTokens)
			fmt.Fprintf(out, "Avg duration:     %.0fs\n", summary.AvgDurationMS/1000)

			if len(summary.TopToolCalls) > 0 {
				fmt.Fprintln(out, "\nTop tool calls:")
				w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for tool, count := range summary.TopToolCalls {
					fmt.Fprintf(w, "  %s\t%d\n", tool, count)
				}
				w.Flush() //nolint:errcheck
			}

			metrics, err := store.GetRecentTaskMetrics(limit)
			if err != nil {
				return fmt.Errorf("get recent metrics: %w", err)
			}

			if len(metrics) > 0 {
				fmt.Fprintln(out, "\nRecent tasks:")
				w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "  TASK ID\tSUCCESS\tTOKENS\tDURATION\tRETRIES\tCREATED")
				for _, m := range metrics {
					success := "no"
					if m.Success {
						success = "yes"
					}
					fmt.Fprintf(w, "  %s\t%s\t%d\t%.0fs\t%d\t%s\n",
						truncate(m.TaskID, 20),
						success,
						m.Tokens,
						float64(m.DurationMS)/1000,
						m.Retries,
						formatTime(m.CreatedAt),
					)
				}
				w.Flush() //nolint:errcheck
			}

			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "number of recent tasks to analyze")
	return cmd
}

func newEvolutionGateCommand(cfg *config.Config) *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use: "gate --candidate <dir>", Short: "Compare a candidate HARNESS.md against the active harness", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close()
			client, err := ai.NewClientWithDroid(cliProviderConfig(cfg))
			if err != nil {
				return err
			}
			result, err := evolution.NewExecutor(cfg, store, client).Run(cmd.Context(), dir)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s (held_in %+.2f pp, held_out %+.2f pp)\n", result.Decision, 100*result.DeltaHeldIn, 100*result.DeltaHeldOut)
			if result.Decision != evolution.Accept {
				return fmt.Errorf("gate rejected: %s", result.Decision)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "candidate", "", "Directory containing candidate.md or HARNESS.md")
	_ = cmd.MarkFlagRequired("candidate")
	cmd.Flags().Bool("fail-on-reject", true, "Return non-zero on rejection (always enforced)")
	return cmd
}

func newEvolutionMineCommand(cfg *config.Config) *cobra.Command {
	var since time.Duration
	cmd := &cobra.Command{
		Use:   "mine",
		Short: "Mine and rank recent failure patterns",
		Long:  "Mine recent failures using deterministic rules. View mining reports with sessions evidence " + evolution.MiningEvidenceSession + ".",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if since <= 0 {
				return fmt.Errorf("--since must be a positive duration")
			}
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			// Explicit CLI mining is available with the automatic loop disabled.
			reason, err := evolution.CheckStage(true, store, "mine")
			if err != nil {
				return fmt.Errorf("check mining gate: %w", err)
			}
			if reason != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Mining skipped (%s).\n", reason)
				return nil
			}

			until := time.Now()
			patterns, err := evolution.MineWeaknesses(cmd.Context(), store, nil, until.Add(-since), until)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(patterns) == 0 {
				fmt.Fprintln(out, "No patterns in the requested window.")
				return nil
			}

			fmt.Fprintln(out, "| Cluster | Support | Model | Mechanism | Representative job/session |")
			fmt.Fprintln(out, "| --- | ---: | --- | --- | --- |")
			for _, p := range patterns {
				var keys []string
				for _, key := range p.Representatives {
					switch {
					case key.JobID != "":
						keys = append(keys, key.JobID)
					case key.SessionKey != "":
						keys = append(keys, key.SessionKey)
					default:
						keys = append(keys, key.TaskID)
					}
				}
				model := strings.Trim(strings.Join([]string{p.Signature.Backend, p.Signature.Model}, "/"), "/")
				if model == "" {
					model = "unknown"
				}
				fmt.Fprintf(out, "| %s | %d | %s | %s | %s |\n", p.ClusterID[:12], p.Support,
					miningTableCell(model), miningTableCell(p.Signature.Mechanism), miningTableCell(strings.Join(keys, ", ")))
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&since, "since", evolution.DefaultMiningWindow, "lookback window for failed runs")
	return cmd
}

func miningTableCell(text string) string {
	escape := strings.NewReplacer("\\", "\\\\", "|", "\\|", "<", "&lt;", ">", "&gt;", "&", "&amp;")
	return escape.Replace(strings.Join(strings.Fields(text), " "))
}

func newEvolutionProposeCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "propose",
		Short: "Generate review-only HARNESS.md proposals from stored failure patterns",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("open storage: %w", err)
			}
			defer store.Close()
			result, err := evolution.Propose(cmd.Context(), store, proposer.NewConfigured(cfg))
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			switch {
			case result.SkipReason != "" && result.Count == 0:
				fmt.Fprintf(out, "Proposals skipped (%s).\n", result.SkipReason)
			case result.NoPatterns:
				fmt.Fprintln(out, "No stored failure patterns. No proposals created.")
			case result.Count == 0:
				fmt.Fprintln(out, "No valid proposals created.")
			default:
				fmt.Fprintf(out, "Created %d proposal(s) in cycle %s.\n", result.Count, result.CycleID)
			}
			return nil
		},
	}
}
