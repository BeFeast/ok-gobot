package agent

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/deepthink"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/tools"
)

// execAccessResolver builds a resolver whose base registry holds every
// host-command tool next to an ordinary one, with the per-chat injections
// (cron, browser_task, host_task) wired.
func execAccessResolver() *RunResolver {
	base := tools.NewRegistry()
	base.Register(&resolverDangerousTool{name: "local"})
	base.Register(&resolverDangerousTool{name: "ssh"})
	base.Register(&resolverDangerousTool{name: "frontend_verify"})
	base.Register(&resolverDangerousTool{name: "web_fetch"})
	base.Register(tools.NewExecTool(""))
	return &RunResolver{
		ToolRegistry:      base,
		Scheduler:         noopCronScheduler{},
		SubagentSubmitter: stubSubagentSubmitter{},
		MediaSender:       &resolverMediaSender{},
	}
}

func registryNames(reg *tools.Registry) []string {
	var names []string
	for _, tool := range reg.List() {
		names = append(names, tool.Name())
	}
	sort.Strings(names)
	return names
}

func cronAddExec(t *testing.T, reg *tools.Registry) error {
	t.Helper()
	_, err := reg.Execute(context.Background(), "cron", "add", "0 9 * * *", "echo hello", "--type", "exec")
	return err
}

func cronAddReminder(t *testing.T, reg *tools.Registry) error {
	t.Helper()
	_, err := reg.Execute(context.Background(), "cron", "add", "0 9 * * *", "morning reminder")
	return err
}

func TestBuildToolRegistry_HostCommandToolsFollowExecAllowed(t *testing.T) {
	t.Parallel()

	hostTools := []string{"local", "exec", "ssh", "host_task", "frontend_verify"}
	cases := []struct {
		name        string
		execAllowed bool
		subagent    bool
		want        []string // host-command tools present
		cronExec    bool
	}{
		// The operator's main agent keeps local and spawns host_task; exec is
		// for its workers only.
		{name: "operator main agent", execAllowed: true, want: []string{"frontend_verify", "host_task", "local", "ssh"}, cronExec: true},
		{name: "operator worker", execAllowed: true, subagent: true, want: []string{"exec", "frontend_verify", "local", "ssh"}, cronExec: true},
		// Non-admin senders, group turns, jobs outside the operator's DM and
		// workers they start: no host-command tool at all.
		{name: "non-operator main agent", execAllowed: false, want: nil, cronExec: false},
		{name: "non-operator worker", execAllowed: false, subagent: true, want: nil, cronExec: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := execAccessResolver().buildToolRegistry(123, &AgentProfile{}, tc.subagent, nil, tc.execAllowed)

			var got []string
			for _, name := range hostTools {
				if _, ok := reg.Get(name); ok {
					got = append(got, name)
				}
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("host-command tools = %v, want %v (registry %v)", got, tc.want, registryNames(reg))
			}
			if _, ok := reg.Get("web_fetch"); !ok {
				t.Fatal("ordinary tool web_fetch missing")
			}

			err := cronAddExec(t, reg)
			if tc.cronExec && err != nil {
				t.Fatalf("cron add --type exec refused for the operator: %v", err)
			}
			if !tc.cronExec && !errors.Is(err, tools.ErrCronExecNotAllowed) {
				t.Fatalf("cron add --type exec err = %v, want ErrCronExecNotAllowed", err)
			}
			if err := cronAddReminder(t, reg); err != nil {
				t.Fatalf("plain reminder refused: %v", err)
			}
		})
	}
}

func TestBuildToolRegistry_AllowedToolsCoversInjectedTools(t *testing.T) {
	t.Parallel()

	resolver := execAccessResolver()
	resolver.DeepThink = deepthink.NewPolicy(deepthink.PolicyOptions{
		Tiers: []deepthink.TierTarget{{Name: "premium", Model: "gpt-6-sol", Thinking: "high"}},
	})
	profile := &AgentProfile{AllowedTools: []string{"web_fetch"}}

	reg := resolver.buildToolRegistry(123, profile, false, nil, true)
	for _, name := range []string{"host_task", "cron", "browser_task", "deep_think", "local"} {
		if _, ok := reg.Get(name); ok {
			t.Errorf("%s present although allowed_tools is [web_fetch] (registry %v)", name, registryNames(reg))
		}
	}
	if _, ok := reg.Get("web_fetch"); !ok {
		t.Fatal("web_fetch missing")
	}
}

func TestBuildToolRegistry_ShellCapabilityOffRefusesCronExec(t *testing.T) {
	t.Parallel()

	profile := &AgentProfile{Policy: &tools.CapabilityPolicy{Shell: false, Network: true, Cron: true, MemoryWrite: true, Spawn: true}}
	reg := execAccessResolver().buildToolRegistry(123, profile, false, nil, true)

	if err := cronAddExec(t, reg); !errors.Is(err, tools.ErrCronExecNotAllowed) {
		t.Fatalf("cron add --type exec with shell=false err = %v, want ErrCronExecNotAllowed", err)
	}
	if err := cronAddReminder(t, reg); err != nil {
		t.Fatalf("plain reminder refused with shell=false: %v", err)
	}
}

func TestBuildToolRegistry_ChatlessRunsFollowExecAllowed(t *testing.T) {
	t.Parallel()

	// chatID 0 (TUI, control) skips the per-chat injection; the base tools
	// still obey the flag.
	reg := execAccessResolver().buildToolRegistry(0, &AgentProfile{}, false, nil, false)
	for _, name := range []string{"local", "exec", "ssh", "frontend_verify"} {
		if _, ok := reg.Get(name); ok {
			t.Errorf("%s present in a chatless run without ExecAllowed", name)
		}
	}
}

func TestExecAllowedContextRoundTrip(t *testing.T) {
	t.Parallel()

	if ExecAllowedFromContext(context.Background()) {
		t.Fatal("empty context grants exec")
	}
	if !ExecAllowedFromContext(WithExecAllowed(context.Background(), true)) {
		t.Fatal("WithExecAllowed(true) lost")
	}
	parent := WithExecAllowed(context.Background(), true)
	if ExecAllowedFromContext(WithExecAllowed(parent, false)) {
		t.Fatal("inner WithExecAllowed(false) did not override")
	}
}

// parentWorkerClient drives a parent run that calls spawn_worker once, and
// records the tools offered to the worker run that tool starts.
type parentWorkerClient struct {
	mu          sync.Mutex
	workerTools []string
}

func (c *parentWorkerClient) Complete(context.Context, []ai.Message) (string, error) {
	return "", nil
}

func (c *parentWorkerClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]
	switch {
	case last.Role == ai.RoleUser && strings.Contains(last.Content, "worker task"):
		names := make([]string, 0, len(defs))
		for _, d := range defs {
			names = append(names, d.Function.Name)
		}
		c.mu.Lock()
		c.workerTools = names
		c.mu.Unlock()
		return timeoutAITextResponse("worker done"), nil
	case last.Role == ai.RoleUser:
		return timeoutAIToolCallResponse("spawn_worker", `{}`), nil
	default:
		return timeoutAITextResponse("parent done"), nil
	}
}

func (c *parentWorkerClient) offeredToWorker(name string) (offeredTool, ran bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.workerTools == nil {
		return false, false
	}
	for _, n := range c.workerTools {
		if n == name {
			return true, true
		}
	}
	return false, true
}

// spawnWorkerTool starts a worker the way host_task and browser_task do:
// SubmitAndWait under the tool call's context.
type spawnWorkerTool struct{ hub *RuntimeHub }

func (t *spawnWorkerTool) Name() string                      { return "spawn_worker" }
func (t *spawnWorkerTool) Description() string               { return "start a worker" }
func (t *spawnWorkerTool) GetSchema() map[string]interface{} { return nil }
func (t *spawnWorkerTool) Execute(ctx context.Context, _ ...string) (string, error) {
	return t.hub.SubmitAndWait(ctx, 123, "worker task", delegation.Job{})
}

func TestRuntimeHub_WorkersInheritExecAllowedFromParentRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent bool
	}{
		{name: "operator run starts a worker", parent: true},
		{name: "non-operator run starts a worker", parent: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &parentWorkerClient{}
			spawner := &spawnWorkerTool{}
			registry := tools.NewRegistry()
			registry.Register(&resolverDangerousTool{name: "local"})
			registry.Register(spawner)
			resolver := &RunResolver{
				Store: &stubStore{},
				AIConfig: AIResolverConfig{
					Provider:      "test",
					Model:         "test-model",
					DefaultClient: client,
					ModelAliases:  map[string]string{},
				},
				DefaultPersonality: &Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}},
				ToolRegistry:       registry,
			}
			hub := NewRuntimeHub(resolver)
			spawner.hub = hub

			events := hub.Submit(RunRequest{
				SessionKey:  "dm:123",
				ChatID:      123,
				Content:     "parent task",
				Context:     context.Background(),
				ExecAllowed: tc.parent,
			})
			for ev := range events {
				if ev.Type == RunEventError {
					t.Fatalf("parent run failed: %v", ev.Err)
				}
			}

			got, ran := client.offeredToWorker("local")
			if !ran {
				t.Fatal("the parent run did not start a worker")
			}
			if got != tc.parent {
				t.Fatalf("worker offered local = %v, want %v (parent ExecAllowed=%v)", got, tc.parent, tc.parent)
			}
		})
	}

	// A context that never went through a run grants nothing.
	client := &parentWorkerClient{}
	registry := tools.NewRegistry()
	registry.Register(&resolverDangerousTool{name: "local"})
	hub := NewRuntimeHub(&RunResolver{
		Store:              &stubStore{},
		AIConfig:           AIResolverConfig{Provider: "test", Model: "test-model", DefaultClient: client, ModelAliases: map[string]string{}},
		DefaultPersonality: &Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}},
		ToolRegistry:       registry,
	})
	if _, err := hub.SubmitAndWait(context.Background(), 123, "worker task", delegation.Job{}); err != nil {
		t.Fatalf("SubmitAndWait: %v", err)
	}
	if got, ran := client.offeredToWorker("local"); !ran || got {
		t.Fatalf("worker without a parent permission: offered local = %v (ran=%v)", got, ran)
	}
}
