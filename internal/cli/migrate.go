package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"ok-gobot/internal/config"
	"ok-gobot/internal/migrate"
)

func newMigrateCommand(cfg *config.Config) *cobra.Command {
	var (
		sourceDB        string
		targetDB        string
		sourceWorkspace string
		targetWorkspace string
		agentID         string
		dryRun          bool
		backupDir       string
	)

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "One-shot migration from OpenClaw to ok-gobot",
		Long: `Migrate sessions, conversation history, and workspace files from an
OpenClaw SQLite database or JSONL session directory to ok-gobot.

What it does:
  1. Reads sessions and message history from the source. For JSONL, sessions.json
     maps transcripts to Telegram chats. Only user and assistant text is imported.
  2. Creates a timestamped backup of the target (gobot) database.
  3. Inserts sessions and messages into the target database (skips duplicates).
  4. Optionally copies workspace files (soul/personality files) to the
     gobot workspace directory.
  5. Prints a canonical session-key mapping for reference.

Rollback:
  If anything goes wrong, restore the target database from the backup
  printed in the output:
    cp <backup-path> <target-db-path>

Example (dry-run first, then apply):
  ok-gobot migrate --from openclaw-sessions --to gobot.db --dry-run
  ok-gobot migrate --from openclaw-sessions --to gobot.db`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Default targetDB to configured storage path.
			if targetDB == "" && cfg.StoragePath != "" {
				targetDB = cfg.StoragePath
			}

			opts := migrate.Options{
				SourceDB:        sourceDB,
				TargetDB:        targetDB,
				SourceWorkspace: sourceWorkspace,
				TargetWorkspace: targetWorkspace,
				AgentID:         agentID,
				DryRun:          dryRun,
				BackupDir:       backupDir,
			}

			out := cmd.OutOrStdout()
			printMigrateHeader(out, dryRun)

			report, runErr := migrate.Run(opts)

			// Write report even on partial failure for debugging.
			if report != nil && !dryRun {
				reportPath, writeErr := migrate.WriteReport(report, opts, "")
				if writeErr != nil {
					fmt.Fprintf(out, "%sWarning: could not write report: %v%s\n", colorYellow, writeErr, colorReset)
				} else {
					report.ReportPath = reportPath
				}
			}

			if runErr != nil {
				// If we have a partial report, print what we have before returning the error.
				if report != nil {
					printReport(out, report, opts)
					if report.ReportPath != "" {
						fmt.Fprintf(out, "\nPartial report saved to: %s\n", report.ReportPath)
					}
				}
				return runErr
			}

			printReport(out, report, opts)
			if report.ReportPath != "" {
				fmt.Fprintf(out, "\nReport saved to: %s\n", report.ReportPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&sourceDB, "from", "", "Path to the OpenClaw SQLite database or JSONL session directory (required)")
	cmd.Flags().StringVar(&targetDB, "to", "", "Path to the ok-gobot SQLite database (defaults to storage_path in config)")
	cmd.Flags().StringVar(&sourceWorkspace, "from-workspace", "", "Path to the OpenClaw workspace directory (optional)")
	cmd.Flags().StringVar(&targetWorkspace, "to-workspace", "", "Destination for workspace files (required when --from-workspace is set)")
	cmd.Flags().StringVar(&agentID, "agent", "default", "Agent ID for canonical session key generation")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print planned actions without modifying any files")
	cmd.Flags().StringVar(&backupDir, "backup-dir", "", "Directory for target DB backup (default: <target-dir>/backups)")

	_ = cmd.MarkFlagRequired("from")

	return cmd
}

func printMigrateHeader(out io.Writer, dryRun bool) {
	fmt.Fprintln(out, "🦞 ok-gobot migration — OpenClaw → gobot")
	fmt.Fprintln(out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	if dryRun {
		fmt.Fprintf(out, "%s[DRY-RUN] No files will be written.%s\n", colorYellow, colorReset)
	}
	fmt.Fprintln(out)
}

func printReport(out io.Writer, r *migrate.Report, opts migrate.Options) {
	// Planned actions
	if len(r.Actions) > 0 {
		fmt.Fprintln(out, "Planned actions:")
		for _, a := range r.Actions {
			icon := "  •"
			switch a.Kind {
			case "session":
				icon = colorCyan + "  [session]" + colorReset
			case "message":
				icon = "  [message]"
			case "workspace_file":
				icon = colorGreen + "  [file]   " + colorReset
			}
			fmt.Fprintf(out, "%s %s\n", icon, a.Summary)
		}
		fmt.Fprintln(out)
	}

	// Canonical key mapping
	if len(r.KeyMapping) > 0 {
		fmt.Fprintln(out, "Session key mapping (OpenClaw chat_id → gobot canonical key):")
		for _, km := range r.KeyMapping {
			fmt.Fprintf(out, "  chat_id=%-15d %-10s → %s\n", km.ChatID, "("+km.ChatType+")", km.CanonicalKey)
		}
		fmt.Fprintln(out)
	}

	fmt.Fprintln(out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

	if len(r.Warnings) > 0 {
		fmt.Fprintln(out, "Source warnings:")
		for _, warning := range r.Warnings {
			fmt.Fprintf(out, "  • %s\n", warning)
		}
		fmt.Fprintln(out)
	}

	if opts.DryRun {
		fmt.Fprintf(out, "%s[DRY-RUN COMPLETE] Nothing was written.%s\n", colorYellow, colorReset)
		fmt.Fprintf(out, "  Sessions planned : %d\n", r.SessionsTotal)
		fmt.Fprintf(out, "  Messages planned : %d\n", r.MessagesTotal)
		fmt.Fprintf(out, "  Workspace files  : %d\n", r.WorkspaceFiles)
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Counts are for source entries. Apply skips duplicates already in the target.\nRun without --dry-run to apply.")
		return
	}

	// Backup
	if r.BackupPath != "" {
		fmt.Fprintf(out, "%s✓ Backup created:%s %s\n", colorGreen, colorReset, r.BackupPath)
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Rollback instructions:")
		fmt.Fprintf(out, "  cp %q %q\n", r.BackupPath, opts.TargetDB)
		fmt.Fprintln(out)
	}

	// Results
	errCount := len(r.Errors)
	color := colorGreen
	if errCount > 0 {
		color = colorYellow
	}

	fmt.Fprintf(out, "%s✓ Migration complete%s\n", color, colorReset)
	fmt.Fprintf(out, "  Sessions migrated : %d / %d (skipped: %d)\n", r.SessionsMigrated, r.SessionsTotal, r.SessionsSkipped)
	fmt.Fprintf(out, "  Messages migrated : %d / %d (skipped: %d)\n", r.MessagesMigrated, r.MessagesTotal, r.MessagesSkipped)
	fmt.Fprintf(out, "  Workspace files   : %d\n", r.WorkspaceFiles)

	if errCount > 0 {
		fmt.Fprintf(out, "\n%s%d error(s) occurred:%s\n", colorRed, errCount, colorReset)
		for _, e := range r.Errors {
			fmt.Fprintf(out, "  • %s\n", strings.TrimSpace(e))
		}
	}
}
