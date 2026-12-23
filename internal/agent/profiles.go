package agent

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"ok-gobot/internal/config"
	"ok-gobot/internal/tools"
)

// Names of the blessed model-strength profiles.
const (
	ProfileStrategist          = "strategist"
	ProfileCoder               = "coder"
	ProfileFreeLocalResearcher = "free-local-researcher"
)

// ErrUnknownProfile is returned when a requested profile is not registered.
var ErrUnknownProfile = errors.New("unknown agent profile")

// BlessedProfiles returns fresh copies of the opinionated default profiles.
// Model and Personality are left empty: a registry fills them from the
// configured default model and the default profile's personality, so a preset
// never assumes a particular provider.
func BlessedProfiles() []*AgentProfile {
	// Read and research only: file tools cannot write, and the capability
	// policy denies shell even if a shell tool is added to the allowlist.
	readOnlyPolicy := func() *tools.CapabilityPolicy {
		return &tools.CapabilityPolicy{
			Network:      true,
			Spawn:        true,
			FileReadOnly: true,
		}
	}
	return []*AgentProfile{
		{
			Name:        ProfileStrategist,
			Description: "High-reasoning strategy and planning",
			RoleSummary: "You are working as a strategist. Clarify the goal, gather evidence from files, memory and the web, " +
				"compare the realistic options with their trade-offs and risks, then recommend one with concrete next steps. " +
				"You research and plan; you do not modify files or run host commands.",
			Think: "high",
			AllowedTools: []string{
				"file", "grep", "search", "web_fetch",
				"memory_search", "memory_get", "session_search", "session_get",
				"deep_think",
			},
			Policy:  readOnlyPolicy(),
			Blessed: true,
		},
		{
			Name:        ProfileCoder,
			Description: "Engineering and implementation",
			RoleSummary: "You are working as a software engineer. Read the relevant code before changing it, make the smallest change " +
				"that solves the problem, verify it with the project's own checks, and report what changed and what was verified.",
			Think: "medium",
			// Host-command tools stay subject to the exec access policy: only
			// the operator's private chat ever receives them.
			AllowedTools: []string{
				"file", "patch", "grep", "local", "exec", "host_task", "frontend_verify",
				"search", "web_fetch", "memory_search", "memory_get",
			},
			Blessed: true,
		},
		{
			Name:        ProfileFreeLocalResearcher,
			Description: "Light research for free or local models",
			RoleSummary: "You are working as a researcher on a small or local model. Keep steps short, look facts up instead of recalling them, " +
				"cite the source of each finding, and say plainly when the evidence is missing.",
			Think: "low",
			AllowedTools: []string{
				"file", "grep", "search", "web_fetch", "memory_search", "memory_get",
			},
			Policy:  readOnlyPolicy(),
			Blessed: true,
		},
	}
}

func blessedProfile(name string) *AgentProfile {
	for _, profile := range BlessedProfiles() {
		if profile.Name == name {
			return profile
		}
	}
	return nil
}

// RegisterBlessedProfiles adds the blessed profiles that are not configured by
// the user. A configured agent of the same name always wins. Presets never
// grant more than the default profile does: its tool allowlist and capability
// policy also bound every preset, and a preset left without tools is skipped.
func (r *AgentRegistry) RegisterBlessedProfiles() {
	for _, preset := range BlessedProfiles() {
		if r.Get(preset.Name) != nil {
			continue
		}
		if !r.adoptPreset(preset) {
			log.Printf("🤖 Skipping blessed profile '%s': the default agent allows none of its tools", preset.Name)
			continue
		}
		r.add(preset)
	}
}

// registerPresetOverride registers an `agents:` entry that names a blessed
// profile without a soul_path. Fields set in the entry replace the preset's.
func (r *AgentRegistry) registerPresetOverride(cfg config.AgentConfig) {
	if r.Get(cfg.Name) != nil {
		return // a full definition of the same name wins
	}
	profile := blessedProfile(cfg.Name)
	adopted := r.adoptPreset(profile)
	if len(cfg.AllowedTools) > 0 {
		profile.AllowedTools = cfg.AllowedTools
	} else if !adopted {
		log.Printf("⚠️ Skipping agent '%s': the default agent allows none of its preset tools; set allowed_tools", cfg.Name)
		return
	}
	if cfg.Model != "" {
		profile.Model = cfg.Model
	}
	if cfg.Capabilities != nil {
		profile.Policy = resolveCapabilityPolicy(cfg.Capabilities)
	}
	r.add(profile)
	log.Printf("✅ Agent '%s' loaded from preset (model: %s)", profile.Name, profile.Model)
}

// adoptPreset fills a preset from the registry defaults and bounds it by the
// default profile. It reports false when no preset tool is left; the caller
// must not register such a profile, because an empty allowlist means all tools.
func (r *AgentRegistry) adoptPreset(preset *AgentProfile) bool {
	preset.Model = r.globalModel
	base := r.Default()
	if base == nil {
		return true
	}
	preset.Personality = base.Personality
	preset.Policy = intersectPolicies(preset.Policy, base.Policy)
	preset.AllowedTools = slices.DeleteFunc(preset.AllowedTools, func(name string) bool {
		return !base.IsToolAllowed(name)
	})
	return len(preset.AllowedTools) > 0
}

// intersectPolicies returns the capabilities granted by both the preset and
// the base policy. Presets carry no allowlists or roots, so the base's apply.
func intersectPolicies(preset, base *tools.CapabilityPolicy) *tools.CapabilityPolicy {
	if base == nil {
		return preset
	}
	out := *base
	if preset != nil {
		out.Shell = out.Shell && preset.Shell
		out.Network = out.Network && preset.Network
		out.AllowInternalNetworks = out.AllowInternalNetworks && preset.AllowInternalNetworks
		out.Cron = out.Cron && preset.Cron
		out.MemoryWrite = out.MemoryWrite && preset.MemoryWrite
		out.Spawn = out.Spawn && preset.Spawn
		out.FileReadOnly = out.FileReadOnly || preset.FileReadOnly
	}
	return &out
}

// ToolsetSummary describes the profile's tools in one line.
func (p *AgentProfile) ToolsetSummary() string {
	summary := "all tools"
	if p.HasToolRestrictions() {
		summary = strings.Join(p.AllowedTools, ", ")
	}
	if p.Policy != nil {
		if !p.Policy.Shell {
			summary += "; no shell"
		}
		if !p.Policy.Network {
			summary += "; no network"
		}
		if p.Policy.FileReadOnly {
			summary += "; files read-only"
		}
	}
	return summary
}

// ProfileStore persists the profile selected for a chat.
type ProfileStore interface {
	GetActiveAgent(chatID int64) (string, error)
	SwitchActiveAgent(chatID int64, agentName string, resetThink bool) error
}

// ProfileSwitcher reads and changes the active profile of a chat. Telegram
// and the Mission Control API share it so both switch in the same way.
type ProfileSwitcher struct {
	Registry *AgentRegistry
	Store    ProfileStore
}

// Active returns the profile the next run of the chat will use. Like the run
// resolver, it falls back to the default when the stored name is unknown.
func (s *ProfileSwitcher) Active(chatID int64) (*AgentProfile, error) {
	name, err := s.Store.GetActiveAgent(chatID)
	if err != nil {
		return nil, fmt.Errorf("get active agent: %w", err)
	}
	if profile := s.Registry.Get(name); profile != nil {
		return profile, nil
	}
	return s.Registry.Default(), nil
}

// Select makes the named profile active for the chat. A profile with its own
// think level clears the chat's /think override so that level takes effect;
// other profiles leave the override alone.
func (s *ProfileSwitcher) Select(chatID int64, name string) (*AgentProfile, error) {
	profile := s.Registry.Get(name)
	if profile == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
	}
	if err := s.Store.SwitchActiveAgent(chatID, profile.Name, profile.Think != ""); err != nil {
		return nil, fmt.Errorf("switch active agent: %w", err)
	}
	return profile, nil
}
