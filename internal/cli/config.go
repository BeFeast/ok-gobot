package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
)

func newConfigCommand(cfg *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage configuration",
		Long:  `Initialize and manage ok-gobot configuration.`,
	}

	cmd.AddCommand(newConfigInitCommand())
	cmd.AddCommand(newConfigShowCommand(cfg))
	cmd.AddCommand(newConfigSetCommand(cfg))
	cmd.AddCommand(newConfigModelsCommand())

	return cmd
}

func newConfigInitCommand() *cobra.Command {
	var adminID int64
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize configuration file",
		RunE: func(cmd *cobra.Command, args []string) error {
			if adminID < 0 {
				return fmt.Errorf("--admin-id must be a positive Telegram user ID or zero to leave it unset")
			}
			configPath, err := defaultConfigPath()
			if err != nil {
				return fmt.Errorf("failed to get home directory: %w", err)
			}

			if _, err := os.Stat(configPath); err == nil {
				fmt.Printf("Config already exists at %s\n", configPath)
				fmt.Println("Use 'ok-gobot start' to run the bot, or 'ok-gobot config show' to view settings.")
				return nil
			}

			if err := writeDefaultConfig(configPath, bootstrap.DefaultPath, adminID); err != nil {
				return fmt.Errorf("failed to write config: %w", err)
			}

			fmt.Printf("✅ Created config at %s\n", configPath)
			fmt.Println("\nNext steps:")
			fmt.Println("1. Get a bot token from @BotFather on Telegram")
			fmt.Println("2. Get an API key from openrouter.ai (free credits available)")
			fmt.Println("   Or authenticate Anthropic OAuth: ok-gobot auth anthropic login")
			fmt.Println("3. Edit the config: ok-gobot config set telegram.token <token>")
			fmt.Println("4. Set AI key: ok-gobot config set ai.api_key <key>")
			fmt.Println("5. Start the bot: ok-gobot start")

			return nil
		},
	}
	cmd.Flags().Int64Var(&adminID, "admin-id", 0, "Telegram user ID of the bot administrator")
	return cmd
}

func newConfigShowCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show current configuration",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("Config file: %s\n", cfg.ConfigPath)
			fmt.Printf("\nTelegram:\n")
			fmt.Printf("  Token: %s\n", maskToken(cfg.Telegram.Token))
			fmt.Printf("\nAI Provider:\n")
			fmt.Printf("  Provider: %s\n", cfg.AI.Provider)
			fmt.Printf("  Model: %s\n", cfg.AI.Model)
			fmt.Printf("  API Key: %s\n", maskToken(cfg.AI.APIKey))
			if cfg.AI.BaseURL != "" {
				fmt.Printf("  Base URL: %s\n", cfg.AI.BaseURL)
			}
			fmt.Printf("\nAgent Personality:\n")
			fmt.Printf("  Soul Path: %s\n", cfg.GetSoulPath())
			fmt.Printf("  Trusted Workspace Scripts: %t\n", cfg.TrustWorkspaceScripts())
			fmt.Printf("\nStorage:\n")
			fmt.Printf("  Path: %s\n", cfg.StoragePath)
		},
	}
}

func newConfigSetCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set a configuration value",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			key := args[0]
			value := args[1]

			// Simple key-value setting
			switch key {
			case "telegram.token":
				cfg.Telegram.Token = value
			case "ai.provider":
				cfg.AI.Provider = value
			case "ai.api_key":
				cfg.AI.APIKey = value
			case "ai.model":
				cfg.AI.Model = value
			case "ai.base_url":
				cfg.AI.BaseURL = value
			case "ai.chatgpt.auth_file":
				cfg.AI.ChatGPT.AuthFile = value
			case "ai.chatgpt.codex_home":
				cfg.AI.ChatGPT.CodexHome = value
			case "ai.chatgpt.binary_path":
				cfg.AI.ChatGPT.BinaryPath = value
			case "soul_path":
				cfg.SoulPath = value
			case "skills.trust_workspace_scripts":
				enabled, err := strconv.ParseBool(value)
				if err != nil {
					return fmt.Errorf("invalid boolean value for %s: %w", key, err)
				}
				cfg.Skills.TrustWorkspaceScripts = enabled
			case "log_level":
				cfg.LogLevel = value
			// Legacy support
			case "openai.api_key":
				cfg.AI.APIKey = value
				cfg.AI.Provider = "openai"
			case "openai.model":
				cfg.AI.Model = value
			default:
				return fmt.Errorf("unknown config key: %s", key)
			}

			if err := cfg.Save(); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}

			fmt.Printf("✅ Set %s\n", key)
			return nil
		},
	}
}

func newConfigModelsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "models",
		Short: "Show available AI models",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("🤖 Available AI Models:")

			models := ai.AvailableModels()

			fmt.Println("OpenRouter (Recommended):")
			fmt.Println("  Get API key: https://openrouter.ai/keys")
			for _, model := range models["openrouter"] {
				fmt.Printf("    - %s\n", model)
			}

			fmt.Println("\nOpenAI:")
			fmt.Println("  Get API key: https://platform.openai.com/api-keys")
			for _, model := range models["openai"] {
				fmt.Printf("    - %s\n", model)
			}

			fmt.Println("\nAnthropic:")
			fmt.Println("  OAuth login: ok-gobot auth anthropic login")
			fmt.Println("  Or get API key: https://console.anthropic.com/settings/keys")
			for _, model := range models["anthropic"] {
				fmt.Printf("    - %s\n", model)
			}

			fmt.Println("\nUsage:")
			fmt.Println("  ok-gobot config set ai.provider openrouter")
			fmt.Println("  ok-gobot config set ai.model moonshotai/kimi-k2.5")
			fmt.Println("  ok-gobot config set ai.api_key <your-key>")
			fmt.Println("  ok-gobot auth anthropic login")
		},
	}
}

func maskToken(token string) string {
	if token == "" {
		return "(not set)"
	}
	if len(token) <= 8 {
		return "***"
	}
	return token[:4] + "..." + token[len(token)-4:]
}

func defaultConfigPath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".ok-gobot", "config.yaml"), nil
}

func ensureDefaultConfig(configPath, soulPath string, adminID int64) (bool, error) {
	if _, err := os.Stat(configPath); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}

	return true, writeDefaultConfig(configPath, soulPath, adminID)
}

func writeDefaultConfig(configPath, soulPath string, adminID int64) error {
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return err
	}

	defaultConfig := fmt.Sprintf(`# ok-gobot Configuration
# Get your Telegram bot token from @BotFather

telegram:
  token: ""  # Your Telegram bot token

auth:
  mode: allowlist
  admin_id: %d  # If unset, DM the running bot and copy your ID from the denial reply here.

# AI Provider Configuration
# Supports: openrouter, openai, anthropic, or any OpenAI-compatible API
ai:
  provider: "openrouter"  # "openrouter", "openai", "anthropic", or "custom"
  api_key: ""            # Your API key (get from openrouter.ai or openai.com)
  model: "moonshotai/kimi-k2.5"  # Model ID
  # base_url: ""         # Optional: for custom providers

# Agent Personality Files
# Path to directory containing SOUL.md, IDENTITY.md, USER.md, etc.
# Can also be set via OKGOBOT_SOUL_PATH environment variable
soul_path: %q

# Skill compatibility
# Set true only for trusted mounted OpenClaw workspaces under soul_path/skills.
skills:
  trust_workspace_scripts: false

# Storage Configuration
storage_path: "~/.ok-gobot/ok-gobot.db"

# Logging
log_level: "info"  # debug, info, warn, error
`, adminID, soulPath)

	return os.WriteFile(configPath, []byte(defaultConfig), 0o600)
}
