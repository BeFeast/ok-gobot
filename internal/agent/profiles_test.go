package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ok-gobot/internal/config"
	"ok-gobot/internal/tools"
)

var blessedNames = []string{ProfileStrategist, ProfileCoder, ProfileFreeLocalResearcher}

func newProfileTestRegistry(t *testing.T, agents ...config.AgentConfig) *AgentRegistry {
	t.Helper()
	registry, err := NewProfileRegistry(RegistryOptions{
		Agents:             agents,
		Model:              "vendor/default-model",
		DefaultPersonality: &Personality{BasePath: "shared"},
		BlessedProfiles:    true,
	})
	if err != nil {
		t.Fatalf("NewProfileRegistry: %v", err)
	}
	return registry
}

func TestBlessedProfilesResolveWithoutConfiguredAgents(t *testing.T) {
	t.Parallel()
	registry := newProfileTestRegistry(t)

	if got, want := registry.List(), append([]string{"default"}, blessedNames...); !slices.Equal(got, want) {
		t.Fatalf("List() = %v, want %v", got, want)
	}
	def := registry.Default()
	if def.Name != "default" || def.Think != "" || def.HasToolRestrictions() || def.Policy != nil || def.Blessed || def.RoleSummary != "" {
		t.Fatalf("default profile changed: %+v", def)
	}

	wantThink := map[string]string{ProfileStrategist: "high", ProfileCoder: "medium", ProfileFreeLocalResearcher: "low"}
	for name, think := range wantThink {
		profile := registry.Get(name)
		if profile.Think != think || !profile.Blessed {
			t.Errorf("%s: think = %q, blessed = %v, want %q, true", name, profile.Think, profile.Blessed, think)
		}
		if profile.Model != "vendor/default-model" {
			t.Errorf("%s: model = %q, want the configured default", name, profile.Model)
		}
		if profile.Description == "" || profile.RoleSummary == "" {
			t.Errorf("%s: missing description or role summary", name)
		}
		if profile.Personality != def.Personality {
			t.Errorf("%s: does not share the default personality", name)
		}
	}
}

func TestBlessedProfileToolAllowlists(t *testing.T) {
	t.Parallel()
	registry := newProfileTestRegistry(t)

	for _, name := range []string{ProfileStrategist, ProfileFreeLocalResearcher} {
		profile := registry.Get(name)
		for _, tool := range []string{"file", "grep", "search", "web_fetch", "memory_search", "memory_get"} {
			if !profile.IsToolAllowed(tool) {
				t.Errorf("%s: %s must be allowed", name, tool)
			}
		}
		for _, tool := range []string{"local", "exec", "ssh", "host_task", "frontend_verify", "patch", "cron", "message"} {
			if profile.IsToolAllowed(tool) {
				t.Errorf("%s: %s must not be allowed", name, tool)
			}
		}
		if profile.Policy == nil || profile.Policy.Shell || !profile.Policy.FileReadOnly || !profile.Policy.Network {
			t.Errorf("%s: policy = %+v, want network, no shell, read-only files", name, profile.Policy)
		}
	}

	coder := registry.Get(ProfileCoder)
	for _, tool := range []string{"file", "patch", "grep", "local", "exec", "search"} {
		if !coder.IsToolAllowed(tool) {
			t.Errorf("coder: %s must be allowed", tool)
		}
	}
	for _, tool := range []string{"ssh", "message", "cron"} {
		if coder.IsToolAllowed(tool) {
			t.Errorf("coder: %s must not be allowed", tool)
		}
	}
}

func TestCoderProfileHostToolsFollowExecAccess(t *testing.T) {
	t.Parallel()
	base := tools.NewRegistry()
	for _, name := range []string{"local", "file"} {
		base.Register(&resolverDangerousTool{name: name})
	}
	resolver := &RunResolver{ToolRegistry: base}
	coder := newProfileTestRegistry(t).Get(ProfileCoder)

	for _, execAllowed := range []bool{false, true} {
		reg := resolver.buildToolRegistry(0, coder, false, nil, execAllowed)
		if _, ok := reg.Get("local"); ok != execAllowed {
			t.Errorf("execAllowed=%v: local present = %v", execAllowed, ok)
		}
		if _, ok := reg.Get("file"); !ok {
			t.Errorf("execAllowed=%v: file tool missing", execAllowed)
		}
	}
}

func TestConfiguredAgentOverridesBlessedProfile(t *testing.T) {
	t.Parallel()
	registry := newProfileTestRegistry(t,
		config.AgentConfig{Name: "default", SoulPath: t.TempDir()},
		config.AgentConfig{Name: ProfileCoder, SoulPath: t.TempDir(), Model: "my/coder"},
	)

	coder := registry.Get(ProfileCoder)
	if coder.Model != "my/coder" || coder.HasToolRestrictions() || coder.Think != "" || coder.RoleSummary != "" || coder.Blessed {
		t.Fatalf("configured coder was altered by the preset: %+v", coder)
	}
	if registry.Get(ProfileStrategist) == nil || registry.Get(ProfileFreeLocalResearcher) == nil {
		t.Fatal("the other presets must stay available")
	}
	if got := registry.Default().Name; got != "default" {
		t.Fatalf("default agent = %q", got)
	}
}

func TestFirstConfiguredAgentStaysDefault(t *testing.T) {
	t.Parallel()
	registry := newProfileTestRegistry(t, config.AgentConfig{Name: "custom", SoulPath: t.TempDir()})
	if got := registry.Default().Name; got != "custom" {
		t.Fatalf("default agent = %q, want custom", got)
	}
}

func TestPresetOverrideWithoutSoulPathInheritsPreset(t *testing.T) {
	t.Parallel()
	registry := newProfileTestRegistry(t,
		config.AgentConfig{Name: ProfileFreeLocalResearcher, Model: "local/small"},
		config.AgentConfig{Name: ProfileCoder, AllowedTools: []string{"grep"}},
	)

	if got := registry.Default().Name; got != "default" {
		t.Fatalf("default agent = %q, a preset override must not become the default", got)
	}
	researcher := registry.Get(ProfileFreeLocalResearcher)
	if researcher.Model != "local/small" || researcher.Think != "low" || !researcher.IsToolAllowed("web_fetch") || researcher.IsToolAllowed("local") {
		t.Fatalf("researcher = %+v", researcher)
	}
	coder := registry.Get(ProfileCoder)
	if !slices.Equal(coder.AllowedTools, []string{"grep"}) || coder.Think != "medium" || coder.Model != "vendor/default-model" {
		t.Fatalf("coder = %+v", coder)
	}
}

func TestMissingSoulPathStillFailsForOtherAgents(t *testing.T) {
	t.Parallel()
	_, err := NewAgentRegistry([]config.AgentConfig{{Name: "custom"}}, "m", "")
	if err == nil || !strings.Contains(err.Error(), "soul_path cannot be empty") {
		t.Fatalf("error = %v, want a soul_path error", err)
	}
}

func TestBlessedProfilesAreBoundedByDefaultAgent(t *testing.T) {
	t.Parallel()
	no := false
	registry := newProfileTestRegistry(t, config.AgentConfig{
		Name:         "default",
		SoulPath:     t.TempDir(),
		AllowedTools: []string{"file", "patch"},
		Capabilities: &config.CapabilityPolicyConfig{Network: &no, FilesystemRoots: []string{"/srv/data"}},
	})

	for _, name := range blessedNames {
		profile := registry.Get(name)
		if profile == nil {
			t.Fatalf("%s: missing", name)
		}
		for _, tool := range profile.AllowedTools {
			if tool != "file" && tool != "patch" {
				t.Errorf("%s: gained tool %s", name, tool)
			}
		}
		if profile.Policy == nil || profile.Policy.Network || !slices.Equal(profile.Policy.FilesystemRoots, []string{"/srv/data"}) {
			t.Errorf("%s: policy = %+v, want the default agent's limits", name, profile.Policy)
		}
	}
	if !registry.Get(ProfileStrategist).Policy.FileReadOnly {
		t.Error("strategist lost its read-only file policy")
	}
	if registry.Get(ProfileCoder).Policy.FileReadOnly {
		t.Error("coder must keep the default agent's write access")
	}
}

func TestBlessedProfileWithoutToolsIsSkipped(t *testing.T) {
	t.Parallel()
	// An empty allowlist means "all tools", so it must never be registered.
	registry := newProfileTestRegistry(t, config.AgentConfig{
		Name: "default", SoulPath: t.TempDir(), AllowedTools: []string{"tts"},
	})
	if got := registry.List(); !slices.Equal(got, []string{"default"}) {
		t.Fatalf("List() = %v, want only default", got)
	}
}

func TestNewAgentRegistryDoesNotAddPresets(t *testing.T) {
	t.Parallel()
	registry, err := NewAgentRegistry(nil, "m", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := registry.List(); !slices.Equal(got, []string{"default"}) {
		t.Fatalf("List() = %v, want only default", got)
	}
}

func TestResolverUsesProfileThinkLevel(t *testing.T) {
	t.Parallel()
	store := &stubStore{activeAgent: ProfileStrategist, options: map[string]string{}}
	resolver := &RunResolver{
		Store:    store,
		Registry: newProfileTestRegistry(t),
		AIConfig: AIResolverConfig{
			Model:               "vendor/default-model",
			DefaultThinking:     "low",
			InteractionModel:    "vendor/fast",
			InteractionThinking: "off",
		},
	}
	profile := resolver.resolveProfile(42)
	if profile.Name != ProfileStrategist {
		t.Fatalf("resolved profile = %q", profile.Name)
	}
	lane := &RunOverrides{UseInteraction: true}
	if got := resolver.resolveThinkLevel(42, profile, lane); got != "high" {
		t.Errorf("think = %q, want the profile's high over the lane and the default", got)
	}
	if got := resolver.resolveModel(42, profile, lane); got != "vendor/default-model" {
		t.Errorf("model = %q, the fast lane must not replace a profile with its own think level", got)
	}
	if got := resolver.resolveThinkLevel(42, profile, &RunOverrides{ThinkLevel: "max"}); got != "max" {
		t.Errorf("think = %q, an explicit override must win", got)
	}
	store.options["think_level"] = "medium"
	if got := resolver.resolveThinkLevel(42, profile, lane); got != "medium" {
		t.Errorf("think = %q, session /think must win", got)
	}
	store.options["think_level"] = ""
	if got := resolver.resolveThinkLevel(42, resolver.Registry.Get("default"), nil); got != "low" {
		t.Errorf("default profile think = %q, want the global default", got)
	}
}

func TestRoleSummaryReachesSystemPrompt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "SOUL.md"), []byte("Soul line"), 0o600); err != nil {
		t.Fatal(err)
	}
	personality, err := NewPersonality(root)
	if err != nil {
		t.Fatal(err)
	}
	ta := NewToolCallingAgent(&stubAIClient{}, tools.NewRegistry(), personality)
	if strings.Contains(ta.buildSystemPrompt(), "## Active Profile") {
		t.Fatal("a profile without a role summary must not change the prompt")
	}
	ta.SetRoleSummary("Plan before acting.")
	if prompt := ta.buildSystemPrompt(); !strings.Contains(prompt, "## Active Profile\n\nPlan before acting.\n") {
		t.Fatal("role summary missing from the system prompt")
	}
}

type fakeProfileStore struct {
	active     string
	resetThink bool
	err        error
}

func (s *fakeProfileStore) GetActiveAgent(int64) (string, error) { return s.active, s.err }

func (s *fakeProfileStore) SwitchActiveAgent(_ int64, name string, resetThink bool) error {
	if s.err != nil {
		return s.err
	}
	s.active, s.resetThink = name, resetThink
	return nil
}

func TestProfileSwitcher(t *testing.T) {
	t.Parallel()
	store := &fakeProfileStore{active: "removed-agent"}
	switcher := &ProfileSwitcher{Registry: newProfileTestRegistry(t), Store: store}

	if active, err := switcher.Active(1); err != nil || active.Name != "default" {
		t.Fatalf("Active() = %+v, %v, want the default for an unknown stored name", active, err)
	}
	for _, name := range blessedNames {
		if profile, err := switcher.Select(1, name); err != nil || profile.Name != name || store.active != name || !store.resetThink {
			t.Fatalf("Select(%s) = %+v, %v; store = %+v", name, profile, err, store)
		}
	}
	if _, err := switcher.Select(1, "default"); err != nil || store.resetThink {
		t.Fatalf("Select(default): err = %v, resetThink = %v, want the /think override kept", err, store.resetThink)
	}
	if _, err := switcher.Select(1, "nope"); !errors.Is(err, ErrUnknownProfile) || store.active != "default" {
		t.Fatalf("Select(nope): err = %v, active = %q", err, store.active)
	}
	store.err = errors.New("db down")
	if _, err := switcher.Select(1, ProfileCoder); err == nil || errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("Select with a failing store: err = %v", err)
	}
}
