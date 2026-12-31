package proposer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

// NewConfigured restricts proposal completions to API clients without local tool execution.
func NewConfigured(cfg *config.Config) Request {
	settings := cfg.AI
	fallbackModels := slices.Clone(settings.FallbackModels)
	return Request{
		Workspace: cfg.GetSoulPath(),
		OutputDir: cfg.Evolution.EvolutionDir,
		Width:     cfg.Evolution.ProposalWidth,
		OpenClient: func() (Client, error) {
			provider := strings.ToLower(strings.TrimSpace(settings.Provider))
			switch provider {
			case "":
				provider = "openrouter"
			case "droid":
				return nil, fmt.Errorf("proposals require a text-only API provider")
			}
			apiKey := strings.TrimSpace(settings.APIKey)
			if apiKey == "" && provider == "anthropic" {
				if creds, err := ai.LoadAnthropicOAuthCredentials(""); err == nil && creds != nil {
					apiKey = "oauth:" + creds.AccessToken
				}
			}
			primary := ai.ProviderConfig{
				Name:             provider,
				APIKey:           apiKey,
				BaseURL:          settings.BaseURL,
				Model:            settings.Model,
				ThinkLevel:       settings.DefaultThinking,
				ChatGPTAuthFile:  settings.ChatGPT.AuthFile,
				ChatGPTCodexHome: settings.ChatGPT.CodexHome,
				StreamTimeouts: ai.StreamTimeouts{
					Header: time.Duration(settings.StreamHeaderTimeoutSeconds) * time.Second,
					Idle:   time.Duration(settings.StreamIdleTimeoutSeconds) * time.Second,
				},
			}
			if len(fallbackModels) > 0 {
				return ai.NewClientWithFailover(primary, fallbackModels)
			}
			return ai.NewClient(primary)
		},
	}
}

// buildContext only accepts a validated workspace document and structured production records.
func buildContext(ctx context.Context, store Store, base string, patterns []storage.WeaknessPattern, width int) (string, error) {
	outcomes, err := store.RecentProposalOutcomes(ctx, 8)
	if err != nil {
		return "", fmt.Errorf("load proposal outcomes: %w", err)
	}
	passing, err := store.RecentPassingTasks(ctx, 8)
	if err != nil {
		return "", fmt.Errorf("load recent passing tasks: %w", err)
	}

	type pattern struct {
		ID        string `json:"id"`
		Support   int    `json:"support"`
		Mechanism string `json:"mechanism"`
		Symptoms  string `json:"symptoms"`
	}
	type passingTask struct {
		Kind       string   `json:"kind,omitempty"`
		Summary    string   `json:"summary,omitempty"`
		Tools      []string `json:"tools"`
		DurationMS int64    `json:"duration_ms"`
		Retries    int      `json:"retries"`
	}
	input := struct {
		Width    int                       `json:"width"`
		Harness  string                    `json:"current_harness"`
		Patterns []pattern                 `json:"ranked_failure_patterns"`
		Outcomes []storage.ProposalSummary `json:"previous_outcomes"`
		Passing  []passingTask             `json:"recent_passing_tasks"`
	}{Width: width, Harness: base, Outcomes: outcomes}

	for _, p := range patterns {
		input.Patterns = append(input.Patterns, pattern{p.ClusterID, p.Support, clean(p.Signature.Mechanism), clean(p.Symptoms)})
	}
	for _, task := range passing {
		var tools []string
		for _, tool := range task.Tools[:min(12, len(task.Tools))] {
			tools = append(tools, clean(tool))
		}
		input.Passing = append(input.Passing, passingTask{
			Kind: clean(task.Kind), Summary: clean(task.Summary), Tools: tools,
			DurationMS: task.DurationMS, Retries: task.Retries,
		})
	}
	data, err := json.Marshal(input)
	return string(data), err
}
