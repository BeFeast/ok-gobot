package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/role"
	"ok-gobot/internal/rolejob"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

func newRolesCommand(cfg *config.Config) *cobra.Command {
	return newRolesCommandWithDeps(cfg, roleRunDeps{})
}

type roleRunDeps struct {
	newSubmitter func(*config.Config, *storage.Store) (rolejob.AgentSubmitter, error)
	waitPoll     time.Duration
}

func newRolesCommandWithDeps(cfg *config.Config, deps roleRunDeps) *cobra.Command {
	if deps.newSubmitter == nil {
		deps.newSubmitter = newRoleRunSubmitter
	}
	if deps.waitPoll <= 0 {
		deps.waitPoll = 200 * time.Millisecond
	}

	cmd := &cobra.Command{
		Use:   "roles",
		Short: "List, inspect, run, and manage roles",
	}

	cmd.AddCommand(newRolesListCommand(cfg))
	cmd.AddCommand(newRolesShowCommand(cfg))
	cmd.AddCommand(newRolesRunCommand(cfg, deps))
	cmd.AddCommand(newRolesEnableCommand(cfg))
	cmd.AddCommand(newRolesDisableCommand(cfg))

	return cmd
}

// loadRoles returns all roles from the configured roles path plus bundled roles.
func loadRoles(cfg *config.Config) ([]*role.Manifest, error) {
	var all []*role.Manifest

	if cfg.RolesPath != "" {
		manifests, errs := role.LoadDirLenient(cfg.RolesPath)
		for _, e := range errs {
			fmt.Printf("warning: %v\n", e)
		}
		all = append(all, manifests...)
	}

	bundled, err := role.LoadBundled()
	if err != nil {
		return all, fmt.Errorf("loading bundled roles: %w", err)
	}

	// Only add bundled roles not already loaded from disk.
	seen := make(map[string]bool, len(all))
	for _, m := range all {
		seen[m.Name] = true
	}
	for _, m := range bundled {
		if !seen[m.Name] {
			all = append(all, m)
		}
	}

	return all, nil
}

// findRole looks up a role by name from the loaded set.
func findRole(roles []*role.Manifest, name string) *role.Manifest {
	for _, m := range roles {
		if m.Name == name {
			return m
		}
	}
	return nil
}

// --- list ---

func newRolesListCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available roles",
		RunE: func(cmd *cobra.Command, args []string) error {
			roles, err := loadRoles(cfg)
			if err != nil {
				return err
			}

			if len(roles) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No roles found.")
				return nil
			}

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tWORKER\tMODEL\tSCHEDULE\tTOOLS\tAPPROVAL\tSOURCE")
			for _, m := range roles {
				source := "bundled"
				if m.SourcePath != "" {
					source = "disk"
				}
				schedule := m.Schedule
				if schedule == "" {
					schedule = "-"
				}
				toolsStr := "-"
				if len(m.Tools) > 0 {
					toolsStr = strings.Join(m.Tools, ", ")
					if len(toolsStr) > 30 {
						toolsStr = toolsStr[:27] + "..."
					}
				}
				worker := m.Worker
				if worker == "" {
					worker = "(default)"
				}
				model := m.Model
				if model == "" {
					model = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					m.Name, worker, model, schedule, toolsStr, m.Approval, source)
			}
			return w.Flush()
		},
	}
}

// --- show ---

func newRolesShowCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show detailed information about a role",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			roles, err := loadRoles(cfg)
			if err != nil {
				return err
			}

			m := findRole(roles, args[0])
			if m == nil {
				return fmt.Errorf("role %q not found", args[0])
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Name:      %s\n", m.Name)
			worker := m.Worker
			if worker == "" {
				worker = "(default)"
			}
			fmt.Fprintf(out, "Worker:    %s\n", worker)
			if m.Model != "" {
				fmt.Fprintf(out, "Model:     %s\n", m.Model)
			}
			fmt.Fprintf(out, "Approval:  %s\n", m.Approval)
			if m.Schedule != "" {
				fmt.Fprintf(out, "Schedule:  %s\n", m.Schedule)
			}
			if len(m.Tools) > 0 {
				fmt.Fprintf(out, "Tools:     %s\n", strings.Join(m.Tools, ", "))
			}
			if m.MaxToolCalls > 0 {
				fmt.Fprintf(out, "MaxToolCalls: %d\n", m.MaxToolCalls)
			}
			if m.MaxDuration > 0 {
				fmt.Fprintf(out, "MaxDuration:  %s\n", m.MaxDuration)
			}
			if m.MaxTokens > 0 {
				fmt.Fprintf(out, "MaxTokens:    %d\n", m.MaxTokens)
			}
			if m.MaxCostUSD > 0 {
				fmt.Fprintf(out, "MaxCostUSD:   %g\n", m.MaxCostUSD)
			}
			if m.MemoryPolicy != "" {
				fmt.Fprintf(out, "MemoryPolicy: %s\n", m.MemoryPolicy)
			}
			if m.SourcePath != "" {
				fmt.Fprintf(out, "Source:    %s\n", m.SourcePath)
			} else {
				fmt.Fprintf(out, "Source:    bundled\n")
			}
			if m.ReportTemplate != "" {
				fmt.Fprintf(out, "\nReport template:\n%s\n", m.ReportTemplate)
			}
			fmt.Fprintf(out, "\nPrompt:\n%s\n", m.Prompt)

			return nil
		},
	}
}

// --- run ---

func newRolesRunCommand(cfg *config.Config, deps roleRunDeps) *cobra.Command {
	var (
		input string
		tier  string
	)
	cmd := &cobra.Command{
		Use:   "run <name>",
		Short: "Run a role manually as a durable job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			roles, err := loadRoles(cfg)
			if err != nil {
				return err
			}

			m := findRole(roles, args[0])
			if m == nil {
				return fmt.Errorf("role %q not found", args[0])
			}

			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				return fmt.Errorf("failed to open storage: %w", err)
			}
			defer store.Close() //nolint:errcheck

			worker := m.Worker
			if tier != "" {
				worker = tier
			}
			opts := rolejob.Options{
				SessionKey:    fmt.Sprintf("cli:role:%s", m.Name),
				Worker:        worker,
				ArtifactRoots: cfg.Artifacts.Roots,
				// The CLI runs as the operator on the host, like the TUI.
				ExecAllowed: true,
			}
			if selector, selErr := rolejob.SelectorFromConfig(cfg.Runtime); selErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: runtime.cost_tiers config invalid, cost tiers disabled: %v\n", selErr)
			} else {
				opts.Selector = selector
			}
			spec, err := rolejob.JobSpec(m, opts)
			if err != nil {
				return err
			}

			submitter, err := deps.newSubmitter(cfg, store)
			if err != nil {
				return fmt.Errorf("failed to initialize role runtime: %w", err)
			}

			js := runtime.NewJobService(store)
			if cfg.Evolution.Enabled {
				js.SetTaskObserver(evolution.NewConfigured(cfg.Evolution, store))
			}
			job, err := js.StartDetached(cmd.Context(), spec, rolejob.AgentJobRunner(submitter, m, input, opts))
			if err != nil {
				return fmt.Errorf("failed to start job: %w", err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Job started: %s\n", job.JobID)
			finished, err := waitForRoleJobCompletion(cmd.Context(), store, job.JobID, deps.waitPoll)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Job finished: %s (%s)\n", finished.JobID, finished.Status)
			if finished.Status != string(runtime.JobStatusSucceeded) {
				detail := strings.TrimSpace(finished.Error)
				if detail == "" {
					detail = strings.TrimSpace(finished.Summary)
				}
				if detail == "" {
					detail = finished.Status
				}
				return fmt.Errorf("role job %s ended with status %s: %s", finished.JobID, finished.Status, detail)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&input, "input", "", "additional input for the role")
	cmd.Flags().StringVar(&tier, "tier", "", "override worker tier (cheap, standard, premium, local)")
	return cmd
}

func newRoleRunSubmitter(cfg *config.Config, store *storage.Store) (rolejob.AgentSubmitter, error) {
	providerCfg, droidCfg := cliProviderConfig(cfg)
	aiClient, err := ai.NewClientWithDroid(providerCfg, droidCfg)
	if err != nil {
		return nil, err
	}
	soulPath := cfg.GetSoulPath()
	loaderOptions := bootstrap.LoaderOptions{TrustWorkspaceScripts: cfg.TrustWorkspaceScripts()}
	personality, err := agent.NewPersonalityWithOptions(soulPath, loaderOptions)
	if err != nil {
		personality = &agent.Personality{}
	}
	personality.SetScoreProvider(store)

	var agentRegistry *agent.AgentRegistry
	if len(cfg.Agents) > 0 {
		agentRegistry, err = agent.NewAgentRegistryWithOptions(cfg.Agents, cfg.AI.Model, soulPath, loaderOptions)
		if err != nil {
			return nil, err
		}
	}

	browserProfiles, err := cfg.Browser.AccountProfiles()
	if err != nil {
		return nil, err
	}
	toolRegistry, err := tools.LoadFromConfigWithOptions(soulPath, &tools.ToolsConfig{
		OpenAIAPIKey:     providerCfg.APIKey,
		OpenAIBaseURL:    cfg.AI.BaseURL,
		TTSProvider:      cfg.TTS.Provider,
		TTSVoice:         cfg.TTS.DefaultVoice,
		ChromePath:       cfg.Browser.ChromePath,
		BrowserProfile:   cfg.Browser.ProfilePath,
		BrowserProfiles:  browserProfiles,
		ObsidianVaultDir: cfg.Obsidian.VaultDir,
		ObsidianReadOnly: cfg.Obsidian.ReadOnly,
		ArtifactRoots:    cfg.Artifacts.Roots,
		ImageGen:         tools.ImageGenSettings(cfg.ImageGen),
		PatternStore:     store,
		EmergencyStop:    store,
		AIClient:         aiClient,
		Contacts:         cfg.Contacts,
	})
	if err != nil {
		return nil, err
	}

	var modelRouter *ai.Router
	if len(cfg.AI.Routing.Routes) > 0 {
		modelRouter = ai.NewRouter(cfg.AI.Routing.Routes, cfg.AI.Model)
	}

	resolver := &agent.RunResolver{
		Store:              store,
		Registry:           agentRegistry,
		DefaultPersonality: personality,
		AIConfig: agent.AIResolverConfig{
			StreamTimeouts:     providerCfg.StreamTimeouts,
			Provider:           providerCfg.Name,
			Model:              cfg.AI.Model,
			APIKey:             providerCfg.APIKey,
			BaseURL:            cfg.AI.BaseURL,
			ChatGPTAuthFile:    cfg.AI.ChatGPT.AuthFile,
			ChatGPTCodexHome:   cfg.AI.ChatGPT.CodexHome,
			ChatGPTCodexBinary: cfg.AI.ChatGPT.BinaryPath,
			DefaultThinking:    cfg.AI.DefaultThinking,
			DefaultClient:      aiClient,
			FallbackModels:     append([]string(nil), cfg.AI.FallbackModels...),
			ModelAliases:       cfg.ModelAliases,
			MemoryMode:         config.NormalizeMemoryMode(cfg.Memory.Mode),
		},
		ToolRegistry: toolRegistry,
		Router:       modelRouter,
	}
	hub := agent.NewRuntimeHubWithTimeout(resolver, time.Duration(cfg.Runtime.TurnTimeoutSeconds)*time.Second)
	resolver.SubagentSubmitter = hub
	return hub, nil
}

func waitForRoleJobCompletion(ctx context.Context, store *storage.Store, jobID string, poll time.Duration) (*storage.Job, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		job, err := store.GetJob(jobID)
		if err != nil {
			return nil, err
		}
		if job != nil && isRoleJobTerminal(job.Status) {
			return job, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func isRoleJobTerminal(status string) bool {
	switch status {
	case string(runtime.JobStatusSucceeded),
		string(runtime.JobStatusFailed),
		string(runtime.JobStatusPreflightFailed),
		string(runtime.JobStatusCancelled),
		string(runtime.JobStatusTimedOut),
		string(runtime.JobStatusBudgetExceeded):
		return true
	default:
		return false
	}
}

// --- enable ---

func newRolesEnableCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "enable <name>",
		Short: "Enable a scheduled role's cron job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return toggleRoleCronJob(cmd, cfg, args[0], true)
		},
	}
}

// --- disable ---

func newRolesDisableCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "disable <name>",
		Short: "Disable a scheduled role's cron job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return toggleRoleCronJob(cmd, cfg, args[0], false)
		},
	}
}

func toggleRoleCronJob(cmd *cobra.Command, cfg *config.Config, roleName string, enable bool) error {
	store, err := storage.New(cfg.StoragePath)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	defer store.Close() //nolint:errcheck

	jobs, err := store.GetAllCronJobs()
	if err != nil {
		return fmt.Errorf("failed to list cron jobs: %w", err)
	}

	// Find the cron job for this role name.
	prefix := "[role:" + roleName + "]"
	for _, j := range jobs {
		if strings.HasPrefix(j.Task, prefix) {
			if err := store.ToggleCronJob(j.ID, enable); err != nil {
				return fmt.Errorf("failed to toggle cron job: %w", err)
			}
			action := "enabled"
			if !enable {
				action = "disabled"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Role %q cron job %s.\n", roleName, action)
			return nil
		}
	}

	return fmt.Errorf("no cron job found for role %q (is it scheduled?)", roleName)
}

func cliProviderConfig(cfg *config.Config) (ai.ProviderConfig, ai.DroidConfig) {
	provider := strings.TrimSpace(cfg.AI.Provider)
	if provider == "" {
		provider = "openrouter"
	}
	apiKey := strings.TrimSpace(cfg.AI.APIKey)
	if apiKey == "" && provider == "anthropic" {
		if creds, err := ai.LoadAnthropicOAuthCredentials(""); err == nil && creds != nil {
			apiKey = "oauth:" + creds.AccessToken
		}
	}

	streamTimeouts := ai.StreamTimeouts{
		Header: time.Duration(cfg.AI.StreamHeaderTimeoutSeconds) * time.Second,
		Idle:   time.Duration(cfg.AI.StreamIdleTimeoutSeconds) * time.Second,
	}
	return ai.ProviderConfig{
			StreamTimeouts:     streamTimeouts,
			Name:               provider,
			APIKey:             apiKey,
			BaseURL:            cfg.AI.BaseURL,
			Model:              cfg.AI.Model,
			ThinkLevel:         cfg.AI.DefaultThinking,
			ChatGPTAuthFile:    cfg.AI.ChatGPT.AuthFile,
			ChatGPTCodexHome:   cfg.AI.ChatGPT.CodexHome,
			ChatGPTCodexBinary: cfg.AI.ChatGPT.BinaryPath,
		}, ai.DroidConfig{
			BinaryPath: cfg.AI.Droid.BinaryPath,
			AutoLevel:  cfg.AI.Droid.AutoLevel,
			WorkDir:    cfg.AI.Droid.WorkDir,
		}
}
