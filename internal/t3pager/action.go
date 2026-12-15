package t3pager

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"

	"github.com/google/uuid"
)

// The page stays pending in SQLite. Neither a queued turn nor a successful
// dispatch RPC proves that the running provider has taken a steer.
var errActionPending = errors.New("T3 action awaiting confirmation")

type actionRun struct {
	ID, Status, ActiveAttemptID, ProviderThreadID, UserMessageID string
	QueueHeld                                                    bool
	SteerWhenReadyRunID                                          string
	ModelSelection                                               map[string]any
}

type actionItem struct {
	Type, RunID, MessageID, InputIntent, Status, SecretStatus string
	StartedAt, CompletedAt                                    *string
}

// Only the target thread's bounded projection is authoritative. The shell
// subscription can lag and does not describe provider capabilities.
type actionProjection struct {
	Thread struct {
		ID                    string
		ArchivedAt, DeletedAt *string
		ModelSelection        map[string]any
	}
	Runs             []actionRun
	ProviderThreads  []struct{ ID, ProviderSessionID string }
	ProviderSessions []struct {
		ID, Status   string
		Capabilities struct {
			Turns struct {
				SupportsActiveSteering, ActiveSteeringInterruptsTools bool
			}
		}
	}
	ProviderTurns []struct{ RunAttemptID, Status string }
	Messages      []struct {
		ID, RunID, Role, Text  string
		FollowsThreadSelection bool
	}
	RuntimeRequests  []struct{ Status string }
	TurnItems        []actionItem
	VisibleTurnItems []struct{ Item actionItem }
}

func (c *Client) actionSnapshot(ctx context.Context, threadID string) (*actionProjection, error) {
	data, err := c.get(ctx, "/api/orchestration/threads/"+url.PathEscape(threadID)+"/bounded")
	if err != nil {
		return nil, err
	}
	var snap struct{ Projection actionProjection }
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	p := &snap.Projection
	if p.Thread.ID != threadID || p.Runs == nil || p.Messages == nil || p.TurnItems == nil || p.RuntimeRequests == nil {
		return nil, errors.New("incomplete or mismatched T3 action snapshot")
	}
	for _, row := range p.VisibleTurnItems {
		p.TurnItems = append(p.TurnItems, row.Item)
	}
	return p, nil
}

// A nil target with no error means idle. Never use deliveryIntent=auto or
// restart_active: T3 can restart an unsupported provider or switch models.
func (p *actionProjection) target() (*actionRun, error) {
	if p.Thread.ArchivedAt != nil || p.Thread.DeletedAt != nil {
		return nil, errActionPending
	}
	for _, req := range p.RuntimeRequests {
		if req.Status == "pending" {
			return nil, errActionPending
		}
	}
	for _, item := range p.TurnItems {
		if item.Type == "secret_request" && item.SecretStatus == "pending" {
			return nil, errActionPending
		}
	}
	var active *actionRun
	for i := range p.Runs {
		r := &p.Runs[i]
		switch r.Status {
		case "completed", "failed", "interrupted", "cancelled", "rolled_back", "queued":
		case "running":
			if active != nil {
				return nil, errActionPending
			}
			active = r
		default: // Preparing, starting, waiting or a newer state.
			return nil, errActionPending
		}
	}
	if active == nil {
		return nil, nil
	}
	if active.ID == "" || active.ActiveAttemptID == "" || active.ProviderThreadID == "" ||
		active.ModelSelection == nil || !reflect.DeepEqual(p.Thread.ModelSelection, active.ModelSelection) {
		return nil, errActionPending
	}
	// Promoting a message during explicit compaction can stop compaction.
	normal := false
	for _, m := range p.Messages {
		if m.ID == active.UserMessageID && m.ID != "" {
			switch strings.ToLower(strings.TrimSpace(m.Text)) {
			case "/compact", "/logout", "":
				return nil, errActionPending
			}
			normal = true
		}
	}
	running := false
	for _, turn := range p.ProviderTurns {
		if turn.RunAttemptID == active.ActiveAttemptID && turn.Status == "running" {
			running = true
		}
	}
	if !normal || !running {
		return nil, errActionPending
	}
	var sessionID string
	for _, pt := range p.ProviderThreads {
		if pt.ID == active.ProviderThreadID {
			sessionID = pt.ProviderSessionID
		}
	}
	for _, session := range p.ProviderSessions {
		turns := session.Capabilities.Turns
		if sessionID != "" && session.ID == sessionID && (session.Status == "ready" || session.Status == "running") &&
			turns.SupportsActiveSteering && !turns.ActiveSteeringInterruptsTools {
			return active, nil
		}
	}
	return nil, errActionPending
}

// A queued message can race an idle check or the end of a targeted run.
// Promote that exact queue entry, never dispatch a second copy of it.
func (p *actionProjection) actionState(id string) (known, confirmed bool, queued string) {
	for _, msg := range p.Messages {
		if msg.ID != id {
			continue
		}
		for _, r := range p.Runs {
			if r.ID == "" || r.ID != msg.RunID || msg.Role != "user" {
				continue
			}
			if r.Status == "queued" && r.UserMessageID == id && !r.QueueHeld && r.SteerWhenReadyRunID == "" {
				// Promoting a pinned model into a different model's turn can
				// force an interrupt and restart even for a native steer.
				if !msg.FollowsThreadSelection && !reflect.DeepEqual(r.ModelSelection, p.Thread.ModelSelection) {
					return true, false, ""
				}
				return true, false, r.ID
			}
			if r.Status != "running" && r.Status != "waiting" && r.Status != "completed" {
				return true, false, ""
			}
			for _, item := range p.TurnItems {
				if item.Type != "user_message" || item.MessageID != id || item.RunID != r.ID || item.Status != "completed" {
					continue
				}
				switch item.InputIntent {
				case "turn_start", "queued_turn":
					// T3 keeps queued_turn when the queue drains. The
					// run status above must show that it actually started.
					return true, r.UserMessageID == id, ""
				case "steer", "promoted_queued_to_steer":
					// Dispatch sets both times to now. A later provider
					// completion is T3's read receipt for the steer.
					start := parseTime(item.StartedAt)
					return true, !start.IsZero() && parseTime(item.CompletedAt).After(start), ""
				}
			}
		}
		return true, false, ""
	}
	return false, false, ""
}

// A failed RPC can follow a commit. Only a matching, cached command refusal
// proves that T3 cannot still deliver it. Do not log server-supplied details.
func actionReceiptCheck(env rpcEnvelope, commandType string) error {
	if env.Exit == nil {
		return errActionPending
	}
	if env.Exit.Tag == "Success" {
		var v struct{ Sequence *int64 }
		if json.Unmarshal(env.Exit.Value, &v) == nil && v.Sequence != nil && *v.Sequence >= 0 {
			return nil
		}
	}
	if env.Exit.Tag == "Failure" {
		var causes []struct {
			Tag   string `json:"_tag"`
			Error struct {
				Tag                                     string `json:"_tag"`
				CommandID, CommandType, Message, Detail string
			}
		}
		if json.Unmarshal(env.Exit.Cause, &causes) == nil && len(causes) == 1 && causes[0].Tag == "Fail" {
			e := causes[0].Error
			prefix := "Command " + env.RequestID + " was previously rejected:"
			if e.Tag == "OrchestrationV2DispatchCommandError" && e.CommandID == env.RequestID && e.CommandType == commandType &&
				(strings.HasPrefix(e.Message, prefix) || strings.HasPrefix(e.Detail, prefix)) {
				return ErrRejected
			}
		}
	}
	return errActionPending
}

// Action implements T3. Keep the same message ID across run changes and
// transport failures, including pages pending from before the upgrade.
func (c *Client) Action(ctx context.Context, threadID, text, key string) error {
	if key == "" || threadID == "" {
		return errors.New("missing T3 action identity")
	}
	cmd := messageCommand(threadID, text, key, nil)
	id := cmd["messageId"].(string)
	p, err := c.actionSnapshot(ctx, threadID)
	if err != nil {
		return err
	}
	// A confirmed stale rejection consumes a command ID. Re-read the run
	// before a bounded retry. An ambiguous failure never advances the key.
	for refusals := 0; ; {
		known, confirmed, queued := p.actionState(id)
		if confirmed {
			return nil
		}
		if (known || cmd["type"] == "queued-message.promote-to-steer") && queued == "" {
			return errActionPending
		}
		target, err := p.target()
		if err != nil {
			return err
		}
		if queued != "" {
			if target == nil {
				return errActionPending
			}
			// The queued answer belongs to T3 now. A refusal applies only to
			// the promotion, never to the answer. Never dispatch it again.
			if cmd["queuedRunId"] != queued || cmd["targetRunId"] != target.ID {
				cmd = map[string]any{
					"type": "queued-message.promote-to-steer", "threadId": threadID,
					"queuedRunId": queued, "targetRunId": target.ID,
					"commandId": uuid.NewSHA1(messageNamespace, []byte("t3pager:promote:"+id+":"+queued+":"+target.ID)).String(),
				}
			}
		} else if target != nil {
			cmd["dispatchMode"] = map[string]string{"type": "steer_active", "targetRunId": target.ID}
		} else {
			cmd["dispatchMode"] = map[string]string{"type": "start_immediately"}
		}
		err = c.dispatchChecked(ctx, cmd, func(env rpcEnvelope) error {
			return actionReceiptCheck(env, cmd["type"].(string))
		})
		if errors.Is(err, ErrRejected) {
			if refusals >= 2 {
				if queued != "" {
					return errActionPending
				}
				return ErrRejected
			}
			refusals++
			cmd["commandId"] = uuid.NewSHA1(messageNamespace, []byte("t3pager:retry:"+cmd["commandId"].(string))).String()
			p, err = c.actionSnapshot(ctx, threadID)
			if err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		p, err = c.actionSnapshot(ctx, threadID)
		if err != nil {
			return err
		}
		_, confirmed, pendingQueue := p.actionState(id)
		if confirmed {
			return nil
		}
		if queued == "" && pendingQueue != "" {
			continue
		}
		return errActionPending
	}
}
