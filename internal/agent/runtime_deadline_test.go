package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"ok-gobot/internal/ai"
)

type silentStreamingClient struct{ stubAIClient }

func (silentStreamingClient) CompleteStream(context.Context, []ai.Message) <-chan ai.StreamChunk {
	return make(chan ai.StreamChunk)
}

func (silentStreamingClient) CompleteStreamWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) <-chan ai.StreamChunk {
	return make(chan ai.StreamChunk)
}

func requireRunError(t *testing.T, events <-chan RunEvent, want error) {
	t.Helper()
	select {
	case event := <-events:
		if event.Type != RunEventError || !errors.Is(event.Err, want) {
			t.Fatalf("run event = %+v, want %v", event, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not terminate")
	}
}

func TestRuntimeHubDeadlineEndsSilentStream(t *testing.T) {
	resolver := newTestResolver("")
	resolver.AIConfig.DefaultClient = &silentStreamingClient{}
	hub := NewRuntimeHubWithTimeout(resolver, 100*time.Millisecond)
	requireRunError(t, hub.Submit(RunRequest{
		SessionKey: NewDMSessionKey(42), ChatID: 42, Content: "test", OnDelta: func(string) {},
	}), context.DeadlineExceeded)
}

func TestRuntimeHubDetachedRunsHaveDeadlineAndExplicitStop(t *testing.T) {
	resolver := newTestResolver("")
	resolver.AIConfig.DefaultClient = &slowAIClient{delay: time.Hour}
	mainKey := NewDMSessionKey(42)
	side := RunRequest{SessionKey: "btw:42:1", ChatID: 42, Content: "side question", Detached: true}
	promoted := RunRequest{SessionKey: "subagent:42:1", ChatID: 42, Content: "promoted tool", Detached: true, IsSubagent: true}

	t.Run("deadline", func(t *testing.T) {
		hub := NewRuntimeHubWithTimeout(resolver, 100*time.Millisecond)
		sideEvents, promotedEvents := hub.Submit(side), hub.Submit(promoted)
		requireRunError(t, sideEvents, context.DeadlineExceeded)
		requireRunError(t, promotedEvents, context.DeadlineExceeded)
	})

	t.Run("explicit stop", func(t *testing.T) {
		hub := NewRuntimeHub(resolver)
		mainEvents := hub.Submit(RunRequest{SessionKey: mainKey, ChatID: 42, Content: "main turn"})
		sideEvents, promotedEvents := hub.Submit(side), hub.Submit(promoted)
		otherKey := SessionKey("btw:43:1")
		otherEvents := hub.Submit(RunRequest{SessionKey: otherKey, ChatID: 43, Content: "another chat", Detached: true})
		defer hub.Cancel(otherKey)
		hub.Cancel(mainKey)
		requireRunError(t, mainEvents, context.Canceled)
		for _, events := range []<-chan RunEvent{sideEvents, promotedEvents} {
			select {
			case event := <-events:
				t.Fatalf("session interrupt stopped independent run: %+v", event)
			default:
			}
		}
		if !hub.CancelChat(mainKey, 42) {
			t.Fatal("explicit stop did not find detached runs")
		}
		requireRunError(t, sideEvents, context.Canceled)
		requireRunError(t, promotedEvents, context.Canceled)
		select {
		case event := <-otherEvents:
			t.Fatalf("stop affected another chat: %+v", event)
		default:
		}
	})
}

func TestRuntimeHubCancelAllStopsPreflightAndHandedOffTools(t *testing.T) {
	resolver := newTestResolver("")
	started := make(chan struct{})
	resolver.AIConfig.BackendPreflight = func(ctx context.Context, _, _, _ string) (ai.BackendHealth, error) {
		close(started)
		<-ctx.Done()
		return ai.BackendHealth{}, ctx.Err()
	}
	hub := NewRuntimeHub(resolver)
	toolCtx, cancelTool := context.WithCancel(t.Context())
	defer cancelTool()
	background := make(chan error, 1)
	if !hub.trackBackgroundTool(t.Context(), RunRequest{
		SessionKey: NewDMSessionKey(7), Context: t.Context(),
		OnBackgroundToolResult: func(_, _ string, err error) { background <- err },
	}, toolCtx, cancelTool, "probe", make(chan toolResult)) {
		t.Fatal("tool was not handed off")
	}

	runResult := make(chan (<-chan RunEvent), 1)
	go func() {
		runResult <- hub.Submit(RunRequest{Context: t.Context(), SessionKey: NewDMSessionKey(42), ChatID: 42, Content: "wait"})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight did not start")
	}
	if runs, tools := hub.CancelAll(); runs != 1 || tools != 1 {
		t.Fatalf("CancelAll = %d runs, %d background tools, want one of each", runs, tools)
	}
	select {
	case events := <-runResult:
		requireRunError(t, events, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("preflight did not stop")
	}
	select {
	case err := <-background:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("background tool error = %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("background tool did not stop")
	}
}
