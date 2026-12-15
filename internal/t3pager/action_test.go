package t3pager

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	idleAction    = `{"projection":{"thread":{"id":"t"},"runs":[],"messages":[],"turnItems":[],"runtimeRequests":[]}}`
	runningAction = `{"projection":{
        "thread":{"id":"t","modelSelection":{"instanceId":"provider","model":"a"}},
        "runs":[{"id":"run","status":"running","userMessageId":"initial","activeAttemptId":"attempt",
            "providerThreadId":"pt","modelSelection":{"instanceId":"provider","model":"a"}}],
        "providerThreads":[{"id":"pt","providerSessionId":"session"}],
        "providerSessions":[{"id":"session","status":"running","capabilities":{"turns":{"supportsActiveSteering":true}}}],
        "providerTurns":[{"runAttemptId":"attempt","status":"running"}],
        "messages":[{"id":"initial","role":"user","runId":"run","text":"task"}],
        "turnItems":[],"runtimeRequests":[]}}`
	acceptedAction = `{"_tag":"Success","value":{"sequence":12}}`
	actionKey      = "page:5:action:Yes:1"
)

func placedAction(id, intent string) string {
	initial := "initial"
	if intent == "turn_start" || intent == "queued_turn" {
		initial = id
	}
	return fmt.Sprintf(`{"projection":{"thread":{"id":"t"},"runs":[{"id":"run","status":"running","userMessageId":%q}],
        "messages":[{"id":%q,"runId":"run","role":"user"}],"runtimeRequests":[],
        "turnItems":[{"type":"user_message","messageId":%q,"runId":"run","inputIntent":%q,
          "status":"completed","startedAt":"2026-01-01T00:00:00Z","completedAt":"2026-01-01T00:00:01Z"}]}}`, initial, id, id, intent)
}

func actionClient(t *testing.T, f *fakeServer) *Client {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok")
}

func TestManualActionDispatchAndReplay(t *testing.T) {
	for _, tc := range []struct{ mode, snapshot, intent string }{
		{"steer_active", runningAction, "steer"},
		{"start_immediately", idleAction, "turn_start"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			state := tc.snapshot
			f := &fakeServer{bounded: func() string { return state }, exit: func(cmd map[string]any) string {
				state = placedAction(cmd["messageId"].(string), tc.intent)
				return acceptedAction
			}}
			c := actionClient(t, f)
			for range 2 {
				if err := c.Action(t.Context(), "t", "Yes", actionKey); err != nil {
					t.Fatal(err)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.commands) != 1 {
				t.Fatalf("commands %v", f.commands)
			}
			cmd := f.commands[0]
			mode := cmd["dispatchMode"].(map[string]any)
			if mode["type"] != tc.mode || cmd["type"] != "message.dispatch" || cmd["deliveryIntent"] != nil ||
				(tc.intent == "steer" && mode["targetRunId"] != "run") || (tc.intent == "turn_start" && mode["targetRunId"] != nil) {
				t.Fatalf("unsafe dispatch %v", cmd)
			}
		})
	}
}

func TestManualActionWaitsForSafeTarget(t *testing.T) {
	for name, change := range map[string][2]string{
		"unsupported":            {`"supportsActiveSteering":true`, `"supportsActiveSteering":false,"supportsSteeringByInterruptRestart":true`},
		"interrupts tools":       {`"supportsActiveSteering":true`, `"supportsActiveSteering":true,"activeSteeringInterruptsTools":true`},
		"wrong provider session": {`"providerSessionId":"session"`, `"providerSessionId":"other"`},
		"provider not ready":     {`"id":"session","status":"running"`, `"id":"session","status":"starting"`},
		"starting":               {`"status":"running"`, `"status":"starting"`},
		"waiting":                {`"status":"running"`, `"status":"waiting"`},
		"other attempt":          {`"runAttemptId":"attempt"`, `"runAttemptId":"other"`},
		"question":               {`"runtimeRequests":[]`, `"runtimeRequests":[{"status":"pending"}]`},
		"secret":                 {`"turnItems":[]`, `"turnItems":[{"type":"secret_request","secretStatus":"pending"}]`},
		"model switch":           {`"model":"a"`, `"model":"b"`},
		"maintenance":            {`"text":"task"`, `"text":"/compact"`},
		"wrong thread":           {`"id":"t"`, `"id":"other"`},
		"missing run list":       {`"runs"`, `"other"`},
	} {
		t.Run(name, func(t *testing.T) {
			state := strings.Replace(runningAction, change[0], change[1], 1)
			f := &fakeServer{bounded: func() string { return state }}
			c := actionClient(t, f)
			if err := c.Action(t.Context(), "t", "Yes", actionKey); err == nil || errors.Is(err, ErrRejected) {
				t.Fatalf("want pending: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.commands) > 0 {
				t.Fatalf("sent %v", f.commands)
			}
		})
	}
}

func TestManualActionUnsupportedTurnThenIdle(t *testing.T) {
	state := strings.Replace(runningAction, `"supportsActiveSteering":true`, `"supportsActiveSteering":false,"supportsSteeringByInterruptRestart":true`, 1)
	f := &fakeServer{bounded: func() string { return state }}
	f.exit = func(cmd map[string]any) string {
		state = placedAction(cmd["messageId"].(string), "turn_start")
		return acceptedAction
	}
	h := newHarness(t)
	h.svc.t3 = actionClient(t, f)
	res, err := h.svc.Notify(NotifyRequest{ThreadID: "t", Level: LevelShowstopper, Text: "Instruction", Actions: []string{"Done"}})
	if err != nil || res.Status != PageSent {
		t.Fatalf("notify: %+v %v", res, err)
	}
	h.press(h.tg.sent[0].Rows[0][0].Args)
	h.svc.retryActions(t.Context())
	if p, _ := h.store.Page(res.ID); p.ActionState != ActionPending || p.Attempt != 1 {
		t.Fatalf("premature delivery %+v", p)
	}
	f.mu.Lock()
	state = idleAction
	f.mu.Unlock()
	h.svc.retryActions(t.Context())
	h.svc.retryActions(t.Context())
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, _ := h.store.Page(res.ID); p.ActionState != ActionDelivered || p.Attempt != 1 ||
		len(f.commands) != 1 || f.commands[0]["dispatchMode"].(map[string]any)["type"] != "start_immediately" {
		t.Fatalf("expected one start after idle, page %+v, commands %v", p, f.commands)
	}
}

func TestManualActionLostReceiptAndRunChange(t *testing.T) {
	state := runningAction
	f := &fakeServer{bounded: func() string { return state }}
	f.exit = func(cmd map[string]any) string {
		if len(f.commands) == 1 {
			state = idleAction
			return ""
		}
		state = placedAction(cmd["messageId"].(string), "turn_start")
		return acceptedAction
	}
	c := actionClient(t, f)
	if err := c.Action(t.Context(), "t", "Yes", actionKey); err == nil || errors.Is(err, ErrRejected) {
		t.Fatalf("ambiguous %v", err)
	}
	if err := c.Action(t.Context(), "t", "Yes", actionKey); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a, b := f.commands[0], f.commands[1]
	if a["commandId"] != b["commandId"] || a["messageId"] != b["messageId"] || b["dispatchMode"].(map[string]any)["type"] != "start_immediately" {
		t.Fatalf("retry %+v", f.commands)
	}
}

func TestManualActionCachedRefusalRefreshesTarget(t *testing.T) {
	state := runningAction
	f := &fakeServer{bounded: func() string { return state }}
	f.exit = func(cmd map[string]any) string {
		if len(f.commands) == 1 {
			state = strings.ReplaceAll(runningAction, `"run"`, `"new"`)
			return fmt.Sprintf(`{"_tag":"Failure","cause":[{"_tag":"Fail","error":{"_tag":"OrchestrationV2DispatchCommandError","commandId":"%[1]s","commandType":"message.dispatch","message":"Command %[1]s was previously rejected: stale target"}}]}`, cmd["commandId"])
		}
		state = strings.ReplaceAll(placedAction(cmd["messageId"].(string), "steer"), `"run"`, `"new"`)
		return acceptedAction
	}
	c := actionClient(t, f)
	if err := c.Action(t.Context(), "t", "Yes", actionKey); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a, b := f.commands[0], f.commands[1]
	if a["commandId"] == b["commandId"] || a["messageId"] != b["messageId"] || b["dispatchMode"].(map[string]any)["targetRunId"] != "new" {
		t.Fatalf("retry %v", f.commands)
	}
}

func queuedAction(id string) string {
	state := strings.Replace(runningAction, `"runs":[`, fmt.Sprintf(`"runs":[{"id":"q","status":"queued","userMessageId":%q},`, id), 1)
	return strings.Replace(state, `"messages":[`, fmt.Sprintf(`"messages":[{"id":%q,"runId":"q","role":"user","followsThreadSelection":true},`, id), 1)
}

func TestManualActionPromotesOnlyItsOwnRacedQueueEntry(t *testing.T) {
	state := idleAction
	f := &fakeServer{bounded: func() string { return state }}
	var id string
	f.exit = func(cmd map[string]any) string {
		if len(f.commands) == 1 {
			id = cmd["messageId"].(string)
			state = queuedAction(id)
		} else {
			state = placedAction(id, "promoted_queued_to_steer")
		}
		return acceptedAction
	}
	c := actionClient(t, f)
	if err := c.Action(t.Context(), "t", "Yes", actionKey); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.commands) != 2 || f.commands[1]["type"] != "queued-message.promote-to-steer" ||
		f.commands[1]["queuedRunId"] != "q" || f.commands[1]["targetRunId"] != "run" {
		t.Fatalf("commands %v", f.commands)
	}
}

func TestManualActionRetriesOnlyRejectedPromotion(t *testing.T) {
	id := messageCommand("t", "Yes", actionKey, nil)["messageId"].(string)
	for _, outcome := range []string{"lost", "refused", "started", "missing", "mismatched"} {
		t.Run(outcome, func(t *testing.T) {
			state := queuedAction(id)
			f := &fakeServer{bounded: func() string { return state }}
			f.exit = func(cmd map[string]any) string {
				kind := cmd["type"]
				switch outcome {
				case "lost":
					switch len(f.commands) {
					case 2:
						return "" // retry reached the server, response lost
					case 4:
						state = placedAction(id, "promoted_queued_to_steer")
						return acceptedAction
					}
				case "started":
					state = placedAction(id, "queued_turn")
				case "missing":
					state = idleAction
				case "mismatched":
					kind = "message.dispatch"
				}
				return fmt.Sprintf(`{"_tag":"Failure","cause":[{"_tag":"Fail","error":{"_tag":"OrchestrationV2DispatchCommandError","commandId":"%[1]s","commandType":"%[2]s","detail":"Command %[1]s was previously rejected: stale"}}]}`, cmd["commandId"], kind)
			}
			c := actionClient(t, f)
			err := c.Action(t.Context(), "t", "Yes", actionKey)
			switch outcome {
			case "started":
				if err != nil {
					t.Fatal(err)
				}
			case "lost":
				// A transport error is ambiguous. Only ErrRejected would
				// allow a different answer on the next tap.
				if err == nil || errors.Is(err, ErrRejected) {
					t.Fatalf("lost promotion receipt: %v", err)
				}
				if err := c.Action(t.Context(), "t", "Yes", actionKey); err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, errActionPending) {
					t.Fatalf("promotion must not reject or confirm the answer: %v", err)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			want := map[string]int{"lost": 4, "refused": 3, "started": 1, "missing": 1, "mismatched": 1}
			if len(f.commands) != want[outcome] {
				t.Fatalf("commands %v", f.commands)
			}
			for _, cmd := range f.commands {
				if cmd["type"] != "queued-message.promote-to-steer" || cmd["queuedRunId"] != "q" || cmd["targetRunId"] != "run" {
					t.Fatalf("redispatch or wrong target %v", cmd)
				}
			}
			if outcome == "lost" && (f.commands[0]["commandId"] == f.commands[1]["commandId"] ||
				f.commands[0]["commandId"] != f.commands[2]["commandId"] || f.commands[1]["commandId"] != f.commands[3]["commandId"]) {
				t.Fatalf("unstable replay %v", f.commands)
			}
		})
	}
}

func TestManualActionWaitsForQueuedTurnToStart(t *testing.T) {
	id := messageCommand("t", "Yes", actionKey, nil)["messageId"].(string)
	state := strings.Replace(runningAction, `"runs":[`, fmt.Sprintf(`"runs":[{"id":"q","status":"queued","userMessageId":%q,"modelSelection":{"instanceId":"provider","model":"b"}},`, id), 1)
	state = strings.Replace(state, `"messages":[`, fmt.Sprintf(`"messages":[{"id":%q,"runId":"q","role":"user"},`, id), 1)
	f := &fakeServer{bounded: func() string { return state }}
	c := actionClient(t, f)
	// A pinned selection must never restart the current turn via promotion.
	if err := c.Action(t.Context(), "t", "Yes", actionKey); !errors.Is(err, errActionPending) {
		t.Fatalf("queued: %v", err)
	}
	placed := strings.ReplaceAll(placedAction(id, "queued_turn"), `"run"`, `"q"`)
	for _, status := range []string{"queued", "starting", "running", "completed"} {
		f.mu.Lock()
		state = strings.Replace(placed, `"status":"running"`, fmt.Sprintf(`"status":%q`, status), 1)
		f.mu.Unlock()
		err := c.Action(t.Context(), "t", "Yes", actionKey)
		if status == "queued" || status == "starting" {
			if !errors.Is(err, errActionPending) {
				t.Fatalf("%s: %v", status, err)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", status, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.commands) != 0 {
		t.Fatalf("redispatched or changed the active model: %v", f.commands)
	}
}

func TestManualActionUnconfirmedReceiptAndRestart(t *testing.T) {
	for _, exit := range []string{acceptedAction, `{"_tag":"Failure","cause":[{"_tag":"Die"}]}`, `{"_tag":"Success","value":null}`, ""} {
		t.Run(exit, func(t *testing.T) {
			state := runningAction
			var id string
			f := &fakeServer{bounded: func() string { return state }, exit: func(cmd map[string]any) string {
				id = cmd["messageId"].(string)
				state = strings.Replace(placedAction(id, "steer"), "00:00:01Z", "00:00:00Z", 1)
				return exit
			}}
			c := actionClient(t, f)
			h := newHarness(t)
			h.svc.t3 = c
			res, err := h.svc.Notify(NotifyRequest{ThreadID: "t", Level: LevelShowstopper, Text: "Do the task", Actions: []string{"Yes"}})
			if err != nil {
				t.Fatal(err)
			}
			h.press(h.tg.sent[0].Rows[0][0].Args)
			h.svc = h.newService(t)
			h.svc.t3 = NewClient(c.base, "tok")
			h.svc.retryActions(context.Background())
			if p, _ := h.store.Page(res.ID); p.ActionState != ActionPending {
				t.Fatalf("premature confirmation %+v", p)
			}
			f.mu.Lock()
			state = placedAction(id, "steer")
			f.mu.Unlock()
			h.svc.retryActions(context.Background())
			f.mu.Lock()
			defer f.mu.Unlock()
			if p, _ := h.store.Page(res.ID); p.ActionState != ActionDelivered || p.Attempt != 1 || len(f.commands) != 1 {
				t.Fatalf("duplicate or missing %+v, %v", p, f.commands)
			}
		})
	}
}
