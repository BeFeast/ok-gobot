package agent

import (
	"fmt"
	"log"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/tools"
)

// AgentProfile holds an agent's configuration and personality
type AgentProfile struct {
	Name         string
	Description  string // one line for profile pickers
	RoleSummary  string // role instructions added to the system prompt; empty = none
	Personality  *Personality
	Model        string
	Think        string // default thinking level; empty = global default, /think overrides it
	AllowedTools []string
	Policy       *tools.CapabilityPolicy // nil = fully permissive (backward compatible)
	Blessed      bool                    // built-in preset, possibly with configured overrides
}

// AgentRegistry manages multiple agent profiles
type AgentRegistry struct {
	agents       map[string]*AgentProfile
	order        []string // registration order, for stable listings
	defaultAgent string
	globalModel  string
}

// RegistryOptions configures NewProfileRegistry.
type RegistryOptions struct {
	Agents   []config.AgentConfig
	Model    string // model for profiles that do not set one
	SoulPath string // personality directory of the implicit default agent
	Loader   bootstrap.LoaderOptions
	// DefaultPersonality, when set, is used by the implicit default agent
	// instead of loading SoulPath again.
	DefaultPersonality *Personality
	// BlessedProfiles adds the built-in presets next to the configured agents.
	BlessedProfiles bool
}

// NewAgentRegistry creates a new agent registry from configuration
func NewAgentRegistry(configs []config.AgentConfig, globalModel string, globalSoulPath string) (*AgentRegistry, error) {
	return NewAgentRegistryWithOptions(configs, globalModel, globalSoulPath, bootstrap.LoaderOptions{})
}

// NewAgentRegistryWithOptions creates an agent registry with explicit bootstrap
// loader options, including trusted workspace skill compatibility.
func NewAgentRegistryWithOptions(configs []config.AgentConfig, globalModel string, globalSoulPath string, loaderOptions bootstrap.LoaderOptions) (*AgentRegistry, error) {
	return NewProfileRegistry(RegistryOptions{
		Agents:   configs,
		Model:    globalModel,
		SoulPath: globalSoulPath,
		Loader:   loaderOptions,
	})
}

// NewProfileRegistry creates an agent registry from the configured agents,
// an implicit default agent when none is fully configured, and optionally the
// blessed profiles.
func NewProfileRegistry(opts RegistryOptions) (*AgentRegistry, error) {
	registry := &AgentRegistry{
		agents:       make(map[string]*AgentProfile),
		defaultAgent: "default",
		globalModel:  opts.Model,
	}

	// Load each configured agent
	var presetOverrides []config.AgentConfig
	for _, cfg := range opts.Agents {
		if cfg.Name == "" {
			return nil, fmt.Errorf("agent name cannot be empty")
		}

		if cfg.SoulPath == "" {
			if blessedProfile(cfg.Name) != nil {
				// Registered below: it inherits from the default agent.
				presetOverrides = append(presetOverrides, cfg)
				continue
			}
			return nil, fmt.Errorf("agent %s: soul_path cannot be empty", cfg.Name)
		}

		log.Printf("🤖 Loading agent '%s' from %s...", cfg.Name, cfg.SoulPath)
		personality, err := NewPersonalityWithOptions(cfg.SoulPath, opts.Loader)
		if err != nil {
			log.Printf("⚠️ Failed to load personality for agent '%s': %v", cfg.Name, err)
			personality = &Personality{}
		}

		// Use global model if agent doesn't specify one
		model := cfg.Model
		if model == "" {
			model = opts.Model
		}

		registry.add(&AgentProfile{
			Name:         cfg.Name,
			Personality:  personality,
			Model:        model,
			AllowedTools: cfg.AllowedTools,
			Policy:       resolveCapabilityPolicy(cfg.Capabilities),
		})

		log.Printf("✅ Agent '%s' loaded (model: %s)", cfg.Name, model)
	}

	if len(registry.order) == 0 {
		// No fully configured agent: create the implicit default
		log.Println("🤖 No agents configured, creating default agent")
		personality := opts.DefaultPersonality
		if personality == nil {
			var err error
			personality, err = NewPersonalityWithOptions(opts.SoulPath, opts.Loader)
			if err != nil {
				log.Printf("⚠️ Failed to load default personality: %v", err)
				personality = &Personality{}
			}
		}
		registry.add(&AgentProfile{
			Name:         "default",
			Personality:  personality,
			Model:        opts.Model,
			AllowedTools: []string{}, // Empty = all tools allowed
		})
	} else if registry.Get("default") == nil {
		// Set first agent as default if "default" doesn't exist
		registry.defaultAgent = registry.order[0]
	}

	for _, cfg := range presetOverrides {
		registry.registerPresetOverride(cfg)
	}
	if opts.BlessedProfiles {
		registry.RegisterBlessedProfiles()
	}

	return registry, nil
}

// add registers a profile, replacing an earlier one of the same name.
func (r *AgentRegistry) add(profile *AgentProfile) {
	if _, exists := r.agents[profile.Name]; !exists {
		r.order = append(r.order, profile.Name)
	}
	r.agents[profile.Name] = profile
}

// Get returns an agent profile by name
func (r *AgentRegistry) Get(name string) *AgentProfile {
	if profile, ok := r.agents[name]; ok {
		return profile
	}
	return nil
}

// List returns all agent names in registration order
func (r *AgentRegistry) List() []string {
	return append([]string{}, r.order...)
}

// Default returns the default agent profile
func (r *AgentRegistry) Default() *AgentProfile {
	if profile, ok := r.agents[r.defaultAgent]; ok {
		return profile
	}
	// Fallback to any agent if default is missing
	for _, profile := range r.agents {
		return profile
	}
	return nil
}

// HasToolRestrictions checks if an agent has tool restrictions
func (p *AgentProfile) HasToolRestrictions() bool {
	return len(p.AllowedTools) > 0
}

// IsToolAllowed checks if a tool is allowed for this agent
func (p *AgentProfile) IsToolAllowed(toolName string) bool {
	if !p.HasToolRestrictions() {
		return true // No restrictions = all tools allowed
	}

	for _, allowed := range p.AllowedTools {
		if allowed == toolName {
			return true
		}
	}
	return false
}

// resolveCapabilityPolicy converts config-level capability policy (with *bool
// defaults) into a concrete runtime policy. Returns nil when no policy is
// configured (backward compatible).
func resolveCapabilityPolicy(cfg *config.CapabilityPolicyConfig) *tools.CapabilityPolicy {
	if cfg == nil {
		return nil
	}

	p := &tools.CapabilityPolicy{
		Shell:                 boolDefault(cfg.Shell, true),
		Network:               boolDefault(cfg.Network, true),
		NetworkAllowlist:      cfg.NetworkAllowlist,
		AllowInternalNetworks: cfg.AllowInternalNetworks,
		Cron:                  boolDefault(cfg.Cron, true),
		MemoryWrite:           boolDefault(cfg.MemoryWrite, true),
		Spawn:                 boolDefault(cfg.Spawn, true),
		FilesystemRoots:       cfg.FilesystemRoots,
		FileReadOnly:          cfg.FileWriteScope == "read_only",
	}
	return p
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}
