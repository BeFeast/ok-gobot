package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"ok-gobot/internal/app"
	"ok-gobot/internal/config"
	"ok-gobot/internal/version"
)

func NewRootCommand(cfg *config.Config, app *app.App) *cobra.Command {
	root := &cobra.Command{
		Use:   "ok-gobot",
		Short: "ok-gobot - Personal AI assistant via Telegram",
		Long: `🦞 ok-gobot - Personal AI assistant via Telegram

A fast Go AI agent bot for Telegram.
Supports Telegram bot integration with personality and memory.`,

		// Update references in other commands
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	// Add commands
	root.AddCommand(newStartCommand(cfg, app))
	root.AddCommand(newConfigCommand(cfg))
	root.AddCommand(newStatusCommand(cfg))
	root.AddCommand(newBrowserCommand(cfg))
	root.AddCommand(newVersionCommand())
	root.AddCommand(newDoctorCommand(cfg))
	root.AddCommand(newDaemonCommand(cfg))
	root.AddCommand(newTUICommand(cfg))
	root.AddCommand(newAuthCommand(cfg))
	root.AddCommand(newEstopCommand(cfg))
	root.AddCommand(newOnboardCommand())
	root.AddCommand(newMigrateCommand(cfg))
	root.AddCommand(newWebCommand(cfg))
	root.AddCommand(newJobsCommand(cfg))
	root.AddCommand(newProvidersCommand(cfg))
	root.AddCommand(newModelsCommand(cfg))
	root.AddCommand(newMemoryCommand(cfg))
	root.AddCommand(newQMDCommand(cfg))
	root.AddCommand(newSkillsCommand(cfg))
	root.AddCommand(newSessionsCommand(cfg))
	root.AddCommand(newWorkCommand(cfg))
	root.AddCommand(newWorktreesCommand(cfg))
	root.AddCommand(newMaestroCommand(cfg))
	root.AddCommand(newBabysitCommand(cfg))
	root.AddCommand(newBatchCommand(cfg))
	root.AddCommand(newVoiceCommand(cfg))
	root.AddCommand(newExportCommand(cfg))
	root.AddCommand(newEvolutionCommand(cfg))
	root.AddCommand(newRolesCommand(cfg))
	root.AddCommand(newBenchmarkCommand(cfg))

	return root
}

// releaseProvenance checks the running binary against published Releases.
// Tests replace it so they never reach the network.
var releaseProvenance = func(ctx context.Context) version.Provenance {
	return version.DefaultReleaseLookup().CheckRunning(ctx)
}

func newVersionCommand() *cobra.Command {
	var checkRelease bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Long: `Print version information.

With --check-release, also ask the canonical Forgejo repository whether this
exact version and commit are a published Release. The command then exits
non-zero when the build is not in a published Release or the lookup cannot
answer, and says which of the two it is.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "ok-gobot %s\n", version.String())
			if !checkRelease {
				return nil
			}
			p := releaseProvenance(cmd.Context())
			fmt.Fprintf(out, "release: %s: %s\n", p.Status, p.Detail)
			switch p.Status {
			case version.ReleasePublished:
				return nil
			case version.ReleaseUnpublished:
				return fmt.Errorf("this build is not in any published release")
			default:
				return fmt.Errorf("release lookup unavailable; provenance not verified")
			}
		},
	}
	cmd.Flags().BoolVar(&checkRelease, "check-release", false, "verify that this build is a published Forgejo Release (network)")
	return cmd
}
