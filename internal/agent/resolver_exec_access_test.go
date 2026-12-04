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

// toolListRecordingClient answers every request with a plain text reply and
// records the tool names offered to the model.
type toolListRecordingClient struct {
	mu    sync.Mutex
	seen  [][]string
	reply string
}

func (c *toolListRecordingClient) Complete(context.Context, []ai.Message) (string, error) {
	return c.reply, nil
}

func (c *toolListRecordingClient) CompleteWithTools(_ context.Context, _ []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Function.Name)
	}
	c.mu.Lock()
	c.seen = append(c.seen, names)
	c.mu.Unlock()
	return timeoutAITextResponse(c.reply), nil
}

func (c *toolListRecordingClient) lastOffered() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.seen) == 0 {
		return nil
	}
	return c.seen[len(c.seen)-1]
}

func offered(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func TestRuntimeHub_WorkersInheritExecAllowedFromParentRun(t *testing.T) {
	client := &toolListRecordingClient{reply: "done"}
	registry := tools.NewRegistry()
	registry.Register(&resolverDangerousTool{name: "local"})
	registry.Register(&resolverDangerousTool{name: "web_fetch"})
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

	// A host_task/browser_task tool call runs under the parent's run context:
	// the worker it starts gets exactly the parent's permission.
	for _, tc := range []struct {
		name   string
		parent bool
	}{
		{name: "operator run starts a worker", parent: true},
		{name: "non-operator run starts a worker", parent: false},
	} {
		ctx := WithExecAllowed(context.Background(), tc.parent)
		if _, err := hub.SubmitAndWait(ctx, 123, "do the thing", delegation.Job{}); err != nil {
			t.Fatalf("%s: SubmitAndWait: %v", tc.name, err)
		}
		if got := offered(client.lastOffered(), "local"); got != tc.parent {
			t.Fatalf("%s: worker offered local = %v, want %v (tools %v)", tc.name, got, tc.parent, client.lastOffered())
		}
	}

	// A context that never passed through a run grants nothing.
	if _, err := hub.SubmitAndWait(context.Background(), 123, "do the thing", delegation.Job{}); err != nil {
		t.Fatalf("SubmitAndWait: %v", err)
	}
	if offered(client.lastOffered(), "local") {
		t.Fatalf("worker without a parent permission was offered local (tools %v)", client.lastOffered())
	}
}
