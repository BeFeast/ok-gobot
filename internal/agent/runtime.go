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
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/redact"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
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

	Detached bool
	// PreUserSystemNotes are extra system-role messages to inject between the
	// system prompt and the current user message. Used by Active Memory to
	// pass recall results as untrusted context.
	PreUserSystemNotes []string
	MemoryScope        memory.RecallContext
	// ExecAllowed grants the host-command tools (local, exec, ssh, host_task,
	// frontend_verify) and cron jobs of type exec. The transport sets it only
	// for the operator: admin_id in a private chat. Workers started from
	// inside a run inherit the parent's value through the run context.
	// Default false.
	ExecAllowed bool

	// OnBackgroundToolResult delivers the result of a tool still running after
	// the foreground wait. It runs independently of the foreground callbacks.
	OnBackgroundToolResult func(toolName, output string, err error)

	untrustedApproval *runUntrustedApproval
}

type runUntrustedApprovalKey struct{}

type runUntrustedApproval struct {
	hub     *RuntimeHub
	chatID  int64
	root    context.Context
	confirm func(context.Context, string) (bool, error)
}

// ErrRunSuperseded identifies a run interrupted by a newer turn.
var ErrRunSuperseded = fmt.Errorf("run superseded by a newer turn: %w", context.Canceled)

// runSlot holds the state of a single active run.
// Using a pointer allows safe identity comparison when cleaning up.
type runSlot struct {
	cancel    context.CancelFunc
	supersede context.CancelFunc
	toolNotes []string // guarded by RuntimeHub.mu
	chatID    int64
	detached  bool
}

// RuntimeHub manages concurrent agent runs keyed by canonical session.
// At most one run per session key is active at any time; a new Submit
// automatically cancels the previous run for the same session.
//
// TaskObserver is notified after each agent run completes.
// Implementations must be safe to call from any goroutine.
type TaskObserver = storage.TaskObserver

// The hub owns agent creation through its RunResolver, making it the
// single owner of run lifecycle, tool execution, and session mutation.
type RuntimeHub struct {
	mu          sync.Mutex
	active      map[SessionKey]*runSlot
	interrupted map[SessionKey][]string
	background  map[SessionKey]map[*runSlot]struct{}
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
		interrupted: make(map[SessionKey][]string),
		background:  make(map[SessionKey]map[*runSlot]struct{}),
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
	runCtx, cancelRun := context.WithCancelCause(req.Context)
	ctx, cancelTimeout := context.WithTimeout(runCtx, timeout)
	cancel := func() {
		cancelRun(nil)
		cancelTimeout()
	}
	ctx = WithExecAllowed(ctx, req.ExecAllowed)
	ctx = tools.WithUntrustedApprovalMode(ctx, h.resolver.DisableUntrustedApproval)
	if newApproval := h.resolver.NewUntrustedApproval; newApproval != nil && !h.resolver.DisableUntrustedApproval {
		approval := req.untrustedApproval
		if approval == nil {
			approval = &runUntrustedApproval{hub: h, chatID: req.ChatID, root: ctx, confirm: newApproval(req.ChatID)}
		}
		ctx = context.WithValue(ctx, runUntrustedApprovalKey{}, approval)
		ctx = tools.WithUntrustedApproval(ctx, func(ctx context.Context, action string) (bool, error) {
			if err := approval.root.Err(); err != nil {
				return false, err
			}
			approved, err := approval.confirm(ctx, action)
			if rootErr := approval.root.Err(); rootErr != nil {
				return false, rootErr
			}
			return approved, err
		})
	}
	slot := &runSlot{
		cancel: cancel, chatID: req.ChatID, detached: req.Detached,
		supersede: func() { cancelRun(ErrRunSuperseded) },
	}
	carry, err := h.register(ctx, req.SessionKey, slot)
	if err != nil {
		cancel()
		events <- RunEvent{Type: RunEventError, Err: err}
		close(events)
		return events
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
	components, err := h.resolver.resolve(ctx, req.ChatID, overrides, job, recallCtx, req.ExecAllowed, req.IsSubagent)
	if err != nil || ctx.Err() != nil {
		if cause := h.finish(ctx, req.SessionKey, slot); cause != nil {
			err = cause
		}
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
	info := h.runStartInfo(req, components, components.Profile.Name)
	jobID := delegation.DurableJobID(ctx)
	runID := fmt.Sprintf("%s:%d", req.SessionKey, time.Now().UnixNano())
	sink, _ := h.resolver.Store.(interface {
		AppendToolInvocation(storage.ToolInvocation, string) error
	})
	names := make([]string, 0)
	// ToolCallingAgent executes calls serially, including multiple calls in one reply.
	var started time.Time
	var args string
	components.Agent.SetToolEventCallback(func(ev ToolEvent) {
		switch ev.Type {
		case ToolEventStarted:
			started, args = time.Now(), ev.Input
		case ToolEventFinished:
			names = append(names, ev.ToolName)
			if sink != nil {
				call := storage.ToolInvocation{
					SessionKey: string(req.SessionKey), JobID: jobID, RunID: runID,
					ToolName: ev.ToolName, Model: info.Model, Backend: info.Backend,
					DurationMS: time.Since(started).Milliseconds(), Status: "ok",
				}
				if ev.Err != nil {
					call.Status = "error"
					call.ErrorText = ev.Err.Error()
				}
				if err := sink.AppendToolInvocation(call, args); err != nil {
					log.Printf("[hub] persist tool trace: %v", err)
				}
			}
			args = ""
		}
		if req.OnToolEvent != nil {
			req.OnToolEvent(ev)
		}
	})
	if req.OnDelta != nil {
		components.Agent.SetDeltaCallback(req.OnDelta)
	}
	if req.OnDeltaReset != nil {
		components.Agent.SetDeltaResetCallback(req.OnDeltaReset)
	}
	if job != nil {
		components.Agent.SetMaxToolCalls(job.MaxToolCalls)
	}

	profileName := components.Profile.Name
	content := req.Content
	if job != nil {
		content = job.ContractPrompt(req.Content)
	}

	if !req.Detached && !req.IsSubagent && job == nil {
		components.Agent.onToolCompleted = func(name, output string) {
			h.recordCompletedTool(ctx, slot, name, output)
		}
	}

	if !req.IsSubagent && job == nil && req.OnBackgroundToolResult != nil {
		components.Agent.setToolTimeoutCallback(DefaultToolTimeout,
			func(toolCtx context.Context, toolCancel context.CancelFunc, toolName string, results <-chan toolResult) bool {
				return h.trackBackgroundTool(ctx, req, toolCtx, toolCancel, toolName, results)
			})
	}

	if req.OnRunStarted != nil {
		req.OnRunStarted(info)
	}

	go func() {
		startTime := time.Now()
		defer close(events)

		// Inject pre-user system notes (e.g. Active Memory recall block) at the
		// tail of history. Trimming protects the recent-tail window so these
		// stay visible to the model alongside the user message.
		history := req.History
		if len(req.PreUserSystemNotes) > 0 || carry != "" {
			history = append([]ai.ChatMessage(nil), req.History...)
			if len(history) == 0 && req.Session != "" {
				history = append(history, ai.ChatMessage{Role: ai.RoleAssistant, Content: req.Session})
			}
			for _, note := range req.PreUserSystemNotes {
				if note != "" {
					history = append(history, ai.ChatMessage{Role: ai.RoleSystem, Content: note})
				}
			}
			if carry != "" {
				history = append(history, ai.ChatMessage{Role: ai.RoleUser, Content: carry})
			}
		}

		if components.BackendHealth.Identity.Model != "" {
			log.Printf("[hub] starting run for session %s (agent: %s backend: %s fallback=%s)", req.SessionKey, profileName, components.BackendHealth.Identity.String(), components.BackendHealth.Fallback.Action)
		} else {
			log.Printf("[hub] starting run for session %s (agent: %s)", req.SessionKey, profileName)
		}
		result, err := components.Agent.ProcessRequestWithContent(ctx, content, req.UserContent, req.Session, history)
		if cause := h.finish(ctx, req.SessionKey, slot); cause != nil {
			err = cause
			if errors.Is(cause, context.Canceled) {
				result = nil
			}
		}

		// Notify the task observer (evolution metrics collection).
		h.mu.Lock()
		obs := h.observer
		h.mu.Unlock()
		if obs != nil && !req.IsSubagent && jobID == "" {
			durationMS := time.Since(startTime).Milliseconds()

			sessionKey := string(req.SessionKey)
			success := err == nil && result != nil
			tokens := 0
			if result != nil {
				tokens = result.TotalTokens
			}
			if !success {
				if ledger, ok := h.resolver.Store.(interface{ AddEvidenceEvent(evidence.Event) error }); ok {
					event := evidence.Event{
						SessionKey: sessionKey, Type: evidence.EventFinalDecision, Status: "failed",
						Summary: "Run ended without a result",
						Payload: map[string]any{"run_id": runID, "model": info.Model, "backend": info.Backend},
					}
					if err != nil {
						event.Summary = redact.Assignments(err.Error())
					}
					if errors.Is(err, context.DeadlineExceeded) {
						event.Status = "timed_out"
					}
					if ledgerErr := ledger.AddEvidenceEvent(event); ledgerErr != nil {
						log.Printf("[hub] persist failed run evidence: %v", ledgerErr)
					}
				}
			}
			obs.ObserveTask(runID, sessionKey, success, tokens, durationMS, 0, names)
		}

		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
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

func (h *RuntimeHub) register(ctx context.Context, key SessionKey, slot *runSlot) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	h.interruptLocked(key)
	h.active[key] = slot
	if slot.detached {
		return "", nil
	}
	slot.toolNotes = h.interrupted[key]
	delete(h.interrupted, key)
	if len(slot.toolNotes) == 0 {
		return "", nil
	}
	return untrusted.Wrap("completed tool calls from the interrupted turn", strings.Join(slot.toolNotes, "\n\n")), nil
}

func (h *RuntimeHub) finish(ctx context.Context, key SessionKey, slot *runSlot) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[key] == slot {
		delete(h.active, key)
	}
	cause := context.Cause(ctx)
	slot.cancel()
	return cause
}

func (h *RuntimeHub) recordCompletedTool(ctx context.Context, slot *runSlot, name, output string) {
	note := name + ": " + truncateToolSummary([]string{output}, 1000)
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	const maxNotes = 8
	if len(slot.toolNotes) == maxNotes {
		copy(slot.toolNotes, slot.toolNotes[1:])
		slot.toolNotes = slot.toolNotes[:maxNotes-1]
	}
	slot.toolNotes = append(slot.toolNotes, note)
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

// trackBackgroundTool takes ownership of the already-started call. There is
// no second agent run, so neither arguments nor tool authority are replayed.
func (h *RuntimeHub) trackBackgroundTool(runCtx context.Context, req RunRequest, toolCtx context.Context, cancel context.CancelFunc, toolName string, results <-chan toolResult) bool {
	key := req.SessionKey
	h.mu.Lock()
	if runCtx.Err() != nil {
		h.mu.Unlock()
		return false
	}
	stopCtx, stopBackground := context.WithCancel(req.Context)
	slot := &runSlot{chatID: req.ChatID, cancel: func() {
		stopBackground()
		cancel()
	}}
	if h.background[key] == nil {
		h.background[key] = make(map[*runSlot]struct{})
	}
	h.background[key][slot] = struct{}{}
	h.mu.Unlock()

	stop := context.AfterFunc(req.Context, cancel)
	go func() {
		defer slot.cancel()
		defer stop()

		var result toolResult
		select {
		case result = <-results:
		case <-toolCtx.Done():
			if errors.Is(toolCtx.Err(), context.DeadlineExceeded) {
				// Give the killed tool time to drain its output pipes and report
				// partial output. Shell commands may spend up to 3s draining.
				grace := time.NewTimer(4 * time.Second)
				defer grace.Stop()
				select {
				case result = <-results:
				case <-stopCtx.Done():
				case <-grace.C:
				}
			}
		}

		h.mu.Lock()
		if errors.Is(toolCtx.Err(), context.Canceled) || stopCtx.Err() != nil {
			result = toolResult{err: context.Canceled}
		} else if result.err == nil {
			result.err = toolCtx.Err()
		}
		delete(h.background[key], slot)
		if len(h.background[key]) == 0 {
			delete(h.background, key)
		}
		h.mu.Unlock()
		req.OnBackgroundToolResult(toolName, result.output, result.err)
	}()
	return true
}

// CancelActiveRun interrupts the foreground run for a newer turn and preserves
// completed tool results for that turn. Handed-off tools continue separately.
func (h *RuntimeHub) CancelActiveRun(key SessionKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.interruptLocked(key)
}

func (h *RuntimeHub) interruptLocked(key SessionKey) {
	if slot := h.active[key]; slot != nil {
		log.Printf("[hub] superseding run for session %s", key)
		slot.supersede()
		if len(slot.toolNotes) > 0 {
			h.interrupted[key] = slot.toolNotes
			slot.toolNotes = nil
		}
	}
}

// Cancel stops the active run and any background tools for the session key.
func (h *RuntimeHub) Cancel(key SessionKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.interrupted, key)
	if slot := h.active[key]; slot != nil {
		slot.toolNotes = nil
		slot.cancel()
	}
	for slot := range h.background[key] {
		slot.cancel()
	}
}

// CancelAll stops runs and handed-off tools across all sessions.
func (h *RuntimeHub) CancelAll() (runs, backgroundTools int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.interrupted)
	for _, slot := range h.active {
		slot.toolNotes = nil
		slot.cancel()
		runs++
	}
	for _, slots := range h.background {
		for slot := range slots {
			slot.cancel()
			backgroundTools++
		}
	}
	return runs, backgroundTools
}

// CancelChat stops the main run, detached runs, and background tools on an explicit stop.
func (h *RuntimeHub) CancelChat(key SessionKey, chatID int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	stopped := false
	delete(h.interrupted, key)
	for activeKey, slot := range h.active {
		if activeKey == key || (slot.detached && slot.chatID == chatID) {
			log.Printf("[hub] cancelling run for session %s", activeKey)
			slot.toolNotes = nil
			slot.cancel()
			stopped = true
		}
	}
	for backgroundKey, slots := range h.background {
		for slot := range slots {
			if backgroundKey == key || slot.chatID == chatID {
				slot.cancel()
				stopped = true
			}
		}
	}
	return stopped
}

// IsActive reports whether the session has a run or a background tool to stop.
func (h *RuntimeHub) IsActive(key SessionKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active[key] != nil || len(h.background[key]) > 0
}

// SubmitAndWait spawns a subagent run and blocks until it completes or times out.
// Implements the SubagentSubmitter interface used by browser_task tool.
// The worker gets the host-command permission carried by ctx, i.e. that of
// the run whose tool call started it.
func (h *RuntimeHub) SubmitAndWait(ctx context.Context, chatID int64, task string, job delegation.Job) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	job = job.WithDefaults()

	subKey := SessionKey(fmt.Sprintf("subagent:%d:%d", chatID, time.Now().UnixNano()))
	approval, _ := ctx.Value(runUntrustedApprovalKey{}).(*runUntrustedApproval)
	if approval != nil && (approval.hub != h || approval.chatID != chatID) {
		approval = nil
	}

	events := h.Submit(RunRequest{
		SessionKey:        subKey,
		ChatID:            chatID,
		Content:           task,
		Context:           ctx,
		Job:               &job,
		IsSubagent:        true,
		ExecAllowed:       ExecAllowedFromContext(ctx),
		untrustedApproval: approval,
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
