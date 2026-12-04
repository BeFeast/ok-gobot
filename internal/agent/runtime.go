// Legacy hub/subagent runtime compatibility layer.
// New architecture work must target internal/runtime and the chat/jobs
// contract in docs/ARCHITECTURE.md. Keep changes here limited to
// compatibility fixes and removal prep.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/memory"
)

// SessionKey is the canonical identifier for a chat session.
// Format: "dm:<chatID>" for private chats, "group:<chatID>" for groups.
type SessionKey string

// NewDMSessionKey returns the canonical session key for a private (DM) chat.
func NewDMSessionKey(chatID int64) SessionKey {
	return SessionKey(fmt.Sprintf("dm:%d", chatID))
}

// NewGroupSessionKey returns the canonical session key for a group/supergroup/channel.
func NewGroupSessionKey(chatID int64) SessionKey {
	return SessionKey(fmt.Sprintf("group:%d", chatID))
}

func emptyRecallContext(ctx memory.RecallContext) bool {
	return ctx.UserID == 0 &&
		ctx.ChatID == 0 &&
		ctx.SessionKey == "" &&
		ctx.ChatType == "" &&
		ctx.RoleName == "" &&
		ctx.JobID == "" &&
		!ctx.AllowGlobalPrivate &&
		!ctx.AllowGroupChat &&
		len(ctx.ExtraPathLabels) == 0
}

func timeoutSubagentMemoryScope(req RunRequest) memory.RecallContext {
	scope := req.MemoryScope
	if scope.ChatID == 0 {
		scope.ChatID = req.ChatID
	}
	if scope.SessionKey == "" {
		scope.SessionKey = string(req.SessionKey)
	}
	return scope
}

// RunEventType describes the kind of event emitted by the hub.
type RunEventType string

const (
	// RunEventDone signals a successful completion; Result is set.
	RunEventDone RunEventType = "done"
	// RunEventError signals a failure; Err is set.
	RunEventError RunEventType = "error"
)

// RunEvent is emitted by the RuntimeHub when a run completes or fails.
type RunEvent struct {
	Type        RunEventType
	Result      *AgentResponse // set on Done, and on Error when the run produced work
	Err         error          // non-nil when Type == RunEventError
	ProfileName string         // agent profile that handled the run
}

// RunStartInfo is emitted once a run has resolved backend preflight and been
// registered as active.
type RunStartInfo struct {
	SessionKey    SessionKey
	ChatID        int64
	ProfileName   string
	Model         string
	ModelTier     string
	Effort        string
	Backend       string
	BackendHealth ai.BackendHealth
}

// RunRequest carries everything the hub needs to execute an agent run.
// The hub owns agent creation via its RunResolver — callers no longer
// supply a pre-built ToolCallingAgent.
type RunRequest struct {
	SessionKey   SessionKey
	ChatID       int64
	Content      string
	UserContent  []ai.ContentBlock // optional multimodal user blocks (e.g. image + text)
	Session      string            // legacy: last assistant text (single turn)
	History      []ai.ChatMessage  // full conversation history (preferred over Session)
	Context      context.Context
	OnToolEvent  func(ToolEvent) // optional callback for tool status updates
	OnDelta      func(string)    // optional callback for streamed text tokens
	OnDeltaReset func()          // optional callback when tool calls follow text
	OnRunStarted func(RunStartInfo)
	Overrides    *RunOverrides   // optional explicit model/thinking overrides
	Job          *delegation.Job // optional delegated-run contract
	IsSubagent   bool            // true = don't inject browser_task into the run

	Detached          bool
	OnPromotedTimeout func(toolName string)
	// PreUserSystemNotes are extra system-role messages to inject between the
	// system prompt and the current user message. Used by Active Memory to
	// pass recall results as untrusted context.
	PreUserSystemNotes []string
	MemoryScope        memory.RecallContext
}

// runSlot holds the state of a single active run.
// Using a pointer allows safe identity comparison when cleaning up.
type runSlot struct {
	cancel   context.CancelFunc
	chatID   int64
	detached bool
}

// RuntimeHub manages concurrent agent runs keyed by canonical session.
// At most one run per session key is active at any time; a new Submit
// automatically cancels the previous run for the same session.
//
// TaskObserver is notified after each agent run completes.
// Implementations must be safe to call from any goroutine.
type TaskObserver interface {
	ObserveTask(taskID, sessionKey string, success bool, tokens int, durationMS int64, retries int, toolCalls []string)
}

// The hub owns agent creation through its RunResolver, making it the
// single owner of run lifecycle, tool execution, and session mutation.
type RuntimeHub struct {
	mu          sync.Mutex
	active      map[SessionKey]*runSlot
	resolver    *RunResolver
	observer    TaskObserver // optional: called after each run completes
	turnTimeout time.Duration
}

const DefaultTurnTimeout = 30 * time.Minute

// NewRuntimeHub creates a new RuntimeHub with the given resolver.
// The resolver is used to build tool-calling agents for each run.
func NewRuntimeHub(resolver *RunResolver) *RuntimeHub {
	return NewRuntimeHubWithTimeout(resolver, DefaultTurnTimeout)
}

func NewRuntimeHubWithTimeout(resolver *RunResolver, turnTimeout time.Duration) *RuntimeHub {
	if turnTimeout <= 0 {
		turnTimeout = DefaultTurnTimeout
	}
	return &RuntimeHub{
		active:      make(map[SessionKey]*runSlot),
		resolver:    resolver,
		turnTimeout: turnTimeout,
	}
}

// SetTaskObserver wires a TaskObserver that will be called after each run.
func (h *RuntimeHub) SetTaskObserver(obs TaskObserver) {
	h.mu.Lock()
	h.observer = obs
	h.mu.Unlock()
}

// Submit starts an agent run asynchronously for the given request.
// The hub resolves the agent profile, AI client, and tool registry
// internally via the RunResolver. If another run is already active
// for the same session key it is cancelled first.
// Returns a channel that receives exactly one RunEvent then closes.
func (h *RuntimeHub) Submit(req RunRequest) <-chan RunEvent {
	events := make(chan RunEvent, 1)

	if req.Context == nil {
		req.Context = context.Background()
	}

	var job *delegation.Job
	if req.Job != nil {
		normalized := req.Job.WithDefaults()
		job = &normalized
	} else if req.Detached {
		normalized := (delegation.Job{MaxDuration: h.turnTimeout}).WithDefaults()
		job = &normalized
	}
	timeout := h.turnTimeout
	if job != nil {
		timeout = job.MaxDuration
	}
	ctx, cancel := context.WithTimeout(req.Context, timeout)
	slot := &runSlot{cancel: cancel, chatID: req.ChatID, detached: req.Detached}
	if req.Detached {
		h.register(req.SessionKey, slot)
	}

	overrides := req.Overrides
	if job != nil && (job.Model != "" || job.Thinking != "") {
		merged := RunOverrides{}
		if overrides != nil {
			merged = *overrides
		}
		if merged.Model == "" {
			merged.Model = job.Model
		}
		if merged.ThinkLevel == "" {
			merged.ThinkLevel = job.Thinking
		}
		overrides = &merged
	}

	// Resolve agent components.
	var recallCtx *memory.RecallContext
	if req.ChatID != 0 || !emptyRecallContext(req.MemoryScope) {
		memoryScope := req.MemoryScope
		if memoryScope.ChatID == 0 {
			memoryScope.ChatID = req.ChatID
		}
		if memoryScope.SessionKey == "" {
			memoryScope.SessionKey = string(req.SessionKey)
		}
		recallCtx = &memoryScope
	}
	components, err := h.resolver.resolve(ctx, req.ChatID, overrides, job, recallCtx, req.IsSubagent)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		h.finish(req.SessionKey, slot)
		events <- RunEvent{Type: RunEventError, Err: err}
		close(events)
		return events
	}
	if h.resolver.MemoryManager != nil {
		components.Agent.SetMemoryContextBuilder(
			memory.NewContextPackBuilder(h.resolver.MemoryManager),
			memory.ContextPackScope{
				SessionKey: string(req.SessionKey),
				ChatID:     req.ChatID,
				AgentName:  components.Profile.Name,
				Surface:    "runtime",
			},
			h.resolver.MemoryPackBudget,
		)
	}

	// Set context assembly mode: jobs and subagents get task-focused context,
	// interactive chat gets a protected fresh tail.
	if job != nil || req.IsSubagent {
		components.Agent.SetContextMode(ContextModeJob)
	} else {
		components.Agent.SetContextMode(ContextModeChat)
	}

	// Wire callbacks.
	if req.OnToolEvent != nil {
		components.Agent.SetToolEventCallback(req.OnToolEvent)
	}
	if req.OnDelta != nil {
		components.Agent.SetDeltaCallback(req.OnDelta)
	}
	if req.OnDeltaReset != nil {
		components.Agent.SetDeltaResetCallback(req.OnDeltaReset)
	}
	if job != nil {
		components.Agent.SetMaxToolCalls(job.MaxToolCalls)
	}

	// Promote timed-out tool calls into isolated subagent runs for main sessions
	// so the active conversation stays responsive. Subagents themselves never
	// auto-spawn further subagents.
	if req.IsSubagent {
		components.Agent.SetToolTimeoutCallback(0, nil)
	} else {
		components.Agent.SetToolTimeoutCallback(DefaultToolTimeout, func(toolName, argsJSON string) string {
			if ctx.Err() != nil {
				return ctx.Err().Error()
			}
			subKey := SessionKey(fmt.Sprintf("subagent:%d:%d", req.ChatID, time.Now().UnixNano()))
			task := fmt.Sprintf("Execute tool '%s' with arguments: %s", toolName, argsJSON)
			log.Printf("[hub] tool %s timed out for session %s — spawning subagent %s", toolName, req.SessionKey, subKey)

			events := h.Submit(RunRequest{
				SessionKey:  subKey,
				ChatID:      req.ChatID,
				Content:     task,
				Context:     context.Background(),
				IsSubagent:  true,
				Detached:    true,
				MemoryScope: timeoutSubagentMemoryScope(req),
			})
			if req.OnPromotedTimeout != nil {
				go func() {
					if event := <-events; errors.Is(event.Err, context.DeadlineExceeded) {
						req.OnPromotedTimeout(toolName)
					}
				}()
			}

			return fmt.Sprintf("❳ Tool '%s' exceeded %s — moved to subagent. You'll get a notification when it finishes.", toolName, DefaultToolTimeout)
		})
	}

	profileName := components.Profile.Name
	content := req.Content
	if job != nil {
		content = job.ContractPrompt(req.Content)
	}

	if !req.Detached {
		h.register(req.SessionKey, slot)
	}

	if req.OnRunStarted != nil {
		req.OnRunStarted(h.runStartInfo(req, components, profileName))
	}

	go func() {
		startTime := time.Now()
		defer func() {
			h.finish(req.SessionKey, slot)
			close(events)
		}()

		// Inject pre-user system notes (e.g. Active Memory recall block) at the
		// tail of history. Trimming protects the recent-tail window so these
		// stay visible to the model alongside the user message.
		history := req.History
		if len(req.PreUserSystemNotes) > 0 {
			extended := make([]ai.ChatMessage, 0, len(req.History)+len(req.PreUserSystemNotes))
			extended = append(extended, req.History...)
			for _, note := range req.PreUserSystemNotes {
				if note == "" {
					continue
				}
				extended = append(extended, ai.ChatMessage{Role: ai.RoleSystem, Content: note})
			}
			history = extended
		}

		if components.BackendHealth.Identity.Model != "" {
			log.Printf("[hub] starting run for session %s (agent: %s backend: %s fallback=%s)", req.SessionKey, profileName, components.BackendHealth.Identity.String(), components.BackendHealth.Fallback.Action)
		} else {
			log.Printf("[hub] starting run for session %s (agent: %s)", req.SessionKey, profileName)
		}
		result, err := components.Agent.ProcessRequestWithContent(ctx, content, req.UserContent, req.Session, history)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = ctx.Err()
		}

		// Notify the task observer (evolution metrics collection).
		h.mu.Lock()
		obs := h.observer
		h.mu.Unlock()
		if obs != nil && !req.IsSubagent {
			durationMS := time.Since(startTime).Milliseconds()
			taskID := fmt.Sprintf("%s:%d", req.SessionKey, startTime.UnixNano())
			sessionKey := string(req.SessionKey)
			success := err == nil && result != nil
			tokens := 0
			if result != nil {
				tokens = result.TotalTokens
			}
			obs.ObserveTask(taskID, sessionKey, success, tokens, durationMS, 0, nil)
		}

		if err != nil {
			if ctx.Err() != nil {
				log.Printf("[hub] run for session %s was cancelled", req.SessionKey)
			} else {
				log.Printf("[hub] run for session %s failed: %v", req.SessionKey, err)
			}
			events <- RunEvent{Type: RunEventError, Err: err, Result: result, ProfileName: profileName}
			return
		}

		log.Printf("[hub] run for session %s done", req.SessionKey)
		events <- RunEvent{Type: RunEventDone, Result: result, ProfileName: profileName}
	}()

	return events
}

func (h *RuntimeHub) register(key SessionKey, slot *runSlot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing := h.active[key]; existing != nil {
		log.Printf("[hub] cancelling existing run for session %s", key)
		existing.cancel()
	}
	h.active[key] = slot
}

func (h *RuntimeHub) finish(key SessionKey, slot *runSlot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[key] == slot {
		delete(h.active, key)
	}
	slot.cancel()
}

func (h *RuntimeHub) runStartInfo(req RunRequest, components *RunComponents, profileName string) RunStartInfo {
	health := components.BackendHealth
	model := components.Model
	if health.Identity.Model != "" {
		model = health.Identity.Model
	}
	modelTier := components.ModelTier
	if health.Identity.Tier != "" {
		modelTier = health.Identity.Tier
	}
	effort := components.Effort
	if health.Identity.Effort != "" {
		effort = health.Identity.Effort
	}
	backend := health.Identity.Backend
	if backend == "" && h != nil && h.resolver != nil {
		backend = h.resolver.AIConfig.Provider
	}

	return RunStartInfo{
		SessionKey:    req.SessionKey,
		ChatID:        req.ChatID,
		ProfileName:   profileName,
		Model:         model,
		ModelTier:     modelTier,
		Effort:        effort,
		Backend:       backend,
		BackendHealth: health,
	}
}

// Cancel stops the active run for the given session key (no-op if none).
func (h *RuntimeHub) Cancel(key SessionKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if slot, ok := h.active[key]; ok {
		log.Printf("[hub] cancelling run for session %s", key)
		slot.cancel()
	}
}

// CancelChat stops the main run and detached runs in this chat on an explicit stop.
func (h *RuntimeHub) CancelChat(key SessionKey, chatID int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	stopped := false
	for activeKey, slot := range h.active {
		if activeKey == key || (slot.detached && slot.chatID == chatID) {
			log.Printf("[hub] cancelling run for session %s", activeKey)
			slot.cancel()
			stopped = true
		}
	}
	return stopped
}

// IsActive reports whether a run is currently active for the given session key.
func (h *RuntimeHub) IsActive(key SessionKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.active[key]
	return ok
}

// SubmitAndWait spawns a subagent run and blocks until it completes or times out.
// Implements the SubagentSubmitter interface used by browser_task tool.
func (h *RuntimeHub) SubmitAndWait(ctx context.Context, chatID int64, task string, job delegation.Job) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	job = job.WithDefaults()

	subKey := SessionKey(fmt.Sprintf("subagent:%d:%d", chatID, time.Now().UnixNano()))

	events := h.Submit(RunRequest{
		SessionKey: subKey,
		ChatID:     chatID,
		Content:    task,
		Context:    ctx,
		Job:        &job,
		IsSubagent: true,
	})

	select {
	case ev := <-events:
		switch ev.Type {
		case RunEventDone:
			if ev.Result != nil {
				if ev.Result.IsFallback {
					// A budget/iteration stop still holds the pages the
					// worker already extracted. Treat that as a partial
					// result so the parent can report listings instead of
					// "nothing verified". Empty fallbacks stay errors.
					if strings.TrimSpace(ev.Result.ToolResult) != "" {
						return ev.Result.Message, nil
					}
					return "", fmt.Errorf("subagent returned fallback result: %s", ev.Result.Message)
				}
				return ev.Result.Message, nil
			}
			return "", fmt.Errorf("subagent returned nil result")
		case RunEventError:
			if ev.Result != nil && strings.TrimSpace(ev.Result.ToolResult) != "" {
				return ev.Result.Message, nil
			}
			if errors.Is(ev.Err, context.DeadlineExceeded) {
				return "", fmt.Errorf("subagent timed out after %s", job.MaxDuration)
			}
			return "", fmt.Errorf("subagent error: %w", ev.Err)
		default:
			return "", fmt.Errorf("unexpected event type: %s", ev.Type)
		}
	case <-ctx.Done():
		h.Cancel(subKey)
		return "", ctx.Err()
	}
}
