package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/control"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/redact"
	"ok-gobot/internal/tools"
)

// sessionKeyForChat returns the canonical session key for a Telegram chat.
// Private (DM) chats use "dm:<chatID>"; groups/supergroups/channels use "group:<chatID>".
func sessionKeyForChat(chat *telebot.Chat) agent.SessionKey {
	if chat.Type == telebot.ChatPrivate {
		return agent.NewDMSessionKey(chat.ID)
	}
	return agent.NewGroupSessionKey(chat.ID)
}

// processViaHub submits an inbound envelope to the legacy RuntimeHub compatibility
// path and renders the resulting events back to Telegram. New feature work should
// land on the chat/jobs runtime contract instead of expanding this flow.
func (b *Bot) processViaHub(ctx context.Context, delivery telegramDelivery, sessionKey agent.SessionKey, content, session string) error {
	return b.processViaHubWithContent(ctx, delivery, sessionKey, content, nil, session, nil, b.ackManager.Peek(delivery.Chat.ID), nil)
}

func (b *Bot) runViaHubAsync(
	ctx context.Context,
	delivery telegramDelivery,
	sessionKey agent.SessionKey,
	content string,
	userContent []ai.ContentBlock,
	session string,
	overrides *agent.RunOverrides,
	errorText string,
	runToken string,
) {
	chatID := delivery.Chat.ID
	turnAck := b.ackManager.Peek(chatID)

	go func() {
		finishRun := func() {
			if runToken == "" {
				return
			}
			queued := b.queueManager.EndRun(chatID, runToken)
			if len(queued) == 0 {
				return
			}

			logger.Debugf("Bot: processing %d queued messages for chat=%d", len(queued), chatID)
			for _, qMsg := range queued {
				b.debouncer.Debounce(chatID, qMsg, func(qCombined string) {
					session, err := b.store.GetSession(chatID)
					if err != nil {
						log.Printf("Failed to get session for queued message: %v", err)
					}

					b.sendImmediateAck(delivery.Chat, 0)
					nextToken := b.queueManager.StartRun(chatID)
					// Queued drains are ordinary agent turns, like the live path,
					// including the deep-think trigger check on the queued text.
					qContent, qOverrides := b.deepThinkTurn(chatID, qCombined)
					b.runViaHubAsync(ctx, telegramDelivery{Chat: delivery.Chat}, sessionKey, qContent, nil, session, qOverrides, errorText, nextToken)
				})
			}
		}
		defer finishRun()

		if err := b.processViaHubWithContent(ctx, delivery, sessionKey, content, userContent, session, overrides, turnAck, finishRun); err != nil {
			log.Printf("[bot] async hub run failed for session %s: %v", sessionKey, err)
			if errorText != "" {
				b.api.Send(delivery.Chat, errorText) //nolint:errcheck
			}
		}
	}()
}

func (b *Bot) processViaHubWithContent(
	ctx context.Context,
	delivery telegramDelivery,
	sessionKey agent.SessionKey,
	content string,
	userContent []ai.ContentBlock,
	session string,
	overrides *agent.RunOverrides,
	turnAck *AckHandle,
	onReplyReady func(),
) error {
	// Clear inherited authority on queued, combined, media or synthetic turns.
	ctx = tesseraRunContext(ctx, delivery, content, len(userContent) > 0)
	// The user's own wording is evidence for tools (deep_think accepts a
	// strong model only when the user named it).
	ctx = tools.WithUserMessage(ctx, content)
	chatID := delivery.Chat.ID
	var jobID string

	var requesterID int64
	if delivery.Message != nil && delivery.Message.Sender != nil {
		requesterID = delivery.Message.Sender.ID
	}
	ctx = context.WithValue(ctx, approvalRequesterKey{}, requesterID)

	// Track which skills are read during this run so scores can be updated on completion.
	tracker := newSkillTracker()

	// Wire LiveStreamEditor for real-time token streaming and tool-event status lines.
	// The ⏳ ack message (sent upfront in the message handler) is continuously updated
	// while the run is active. Control hub events are also emitted for each tool
	// lifecycle event.
	var liveEditor *LiveStreamEditor
	var onToolEvent func(agent.ToolEvent)
	var onDelta func(string)
	var onDeltaReset func()
	if ackHandle := turnAck; ackHandle != nil {
		jobID = ackHandle.JobID
		liveEditor = NewLiveStreamEditor(b.api, ackHandle.Message)
		// Attach so terminal status writers (updateAckStatus, including the
		// queue-interrupt path) stop the editor before their final edit, and
		// defer Stop so no return path can leak the spinner ticker.
		ackHandle.AttachEditor(liveEditor)
		defer liveEditor.Stop()
		liveEditor.Flush()
		ctrlHub := b.controlHub
		onToolEvent = func(event agent.ToolEvent) {
			tracker.observe(event)
			liveEditor.OnToolEvent(event)
			if ctrlHub != nil {
				switch event.Type {
				case agent.ToolEventStarted:
					ctrlHub.Emit(control.EvtToolStarted, control.ToolEventPayload{
						ChatID:   chatID,
						ToolName: event.ToolName,
						Input:    event.Input,
					})
				case agent.ToolEventFinished:
					if event.Denial != nil {
						ctrlHub.Emit(control.EvtToolDenied, control.ToolDeniedPayload{
							ChatID:      chatID,
							ToolName:    event.Denial.ToolName,
							Family:      event.Denial.Family,
							Reason:      event.Denial.Reason,
							Remediation: event.Denial.Remediation,
						})
					} else {
						p := control.ToolEventPayload{ChatID: chatID, ToolName: event.ToolName, Output: event.Output}
						if event.Err != nil {
							p.Error = event.Err.Error()
						}
						ctrlHub.Emit(control.EvtToolFinished, p)
					}
				}
			}
		}
		onDelta = func(delta string) {
			liveEditor.AppendDelta(delta)
			if ctrlHub != nil && delta != "" {
				ctrlHub.Emit(control.EvtRunDelta, control.RunDeltaPayload{
					ChatID: chatID,
					Delta:  delta,
				})
			}
		}
		onDeltaReset = func() {
			liveEditor.ResetContent()
		}
	} else if b.controlHub != nil {
		// No ack message, but we still want control hub events.
		ctrlHub := b.controlHub
		onToolEvent = func(event agent.ToolEvent) {
			tracker.observe(event)
			switch event.Type {
			case agent.ToolEventStarted:
				ctrlHub.Emit(control.EvtToolStarted, control.ToolEventPayload{
					ChatID:   chatID,
					ToolName: event.ToolName,
					Input:    event.Input,
				})
			case agent.ToolEventFinished:
				if event.Denial != nil {
					ctrlHub.Emit(control.EvtToolDenied, control.ToolDeniedPayload{
						ChatID:      chatID,
						ToolName:    event.Denial.ToolName,
						Family:      event.Denial.Family,
						Reason:      event.Denial.Reason,
						Remediation: event.Denial.Remediation,
					})
				} else {
					p := control.ToolEventPayload{ChatID: chatID, ToolName: event.ToolName, Output: event.Output}
					if event.Err != nil {
						p.Error = event.Err.Error()
					}
					ctrlHub.Emit(control.EvtToolFinished, p)
				}
			}
		}
		onDelta = func(delta string) {
			if delta == "" {
				return
			}
			ctrlHub.Emit(control.EvtRunDelta, control.RunDeltaPayload{
				ChatID: chatID,
				Delta:  delta,
			})
		}
	}

	// Ensure skill tracker observes events even when no other listeners are wired.
	if onToolEvent == nil {
		onToolEvent = func(event agent.ToolEvent) {
			tracker.observe(event)
		}
	}

	// Deep-think bookkeeping for the reply indicator: the run's resolved
	// model/effort (OnRunStarted fires synchronously inside Submit) and a
	// successful deep_think escalation (first line of its result). Both are
	// read only after the events channel closes, so no locking is needed.
	var runInfo agent.RunStartInfo
	var escalation *deepThinkEscalation
	if inner := onToolEvent; inner != nil {
		onToolEvent = func(event agent.ToolEvent) {
			if esc := deepThinkEscalationFromEvent(event); esc != nil {
				escalation = esc
			}
			inner(event)
		}
	}

	// Start typing indicator while the hub is running.
	stopTyping := NewTypingIndicator(b.api, delivery.Chat)
	defer stopTyping()

	// Load multi-turn conversation history from the v2 transcript store.
	// When compaction summaries exist, search both summaries and raw
	// transcript together and expand only the relevant branch instead of
	// replaying the full history. Falls back to simple token-budget
	// trimming when no compactions are present.
	var history []ai.ChatMessage
	if v2Msgs, err := b.store.GetSessionMessagesV2(string(sessionKey), 500); err == nil && len(v2Msgs) > 0 {
		for _, m := range v2Msgs {
			history = append(history, ai.ChatMessage{Role: m.Role, Content: m.Content})
		}
		history = buildRunHistory(history, content, b.getEffectiveModel(chatID))
	}

	// Run the bounded pre-reply Active Memory recall step. The result is
	// always non-nil; on disabled/skipped/timeout/no-results we fall through
	// to the main run with no injected context. Errors never block the reply.
	userID := turnSenderID(delivery.Message, delivery.Chat)
	preNotes, activeMemDiag := b.runActiveMemoryRecall(ctx, sessionKey, chatID, userID, content, history)
	if activeMemDiag != "" {
		b.maybeSendVerboseDiagnostic(chatID, delivery.Chat, activeMemDiag)
	}

	// Submit to the hub — the hub owns agent resolution, tool execution,
	// and run lifecycle. We only provide the inbound envelope.
	foregroundDone := make(chan struct{})
	transcriptCommitted := false
	defer close(foregroundDone)
	req := agent.RunRequest{
		SessionKey:   sessionKey,
		ChatID:       chatID,
		Content:      content,
		UserContent:  userContent,
		Session:      session,
		History:      history,
		Context:      ctx,
		Overrides:    overrides,
		OnToolEvent:  onToolEvent,
		OnDelta:      onDelta,
		OnDeltaReset: onDeltaReset,
		OnBackgroundToolResult: func(toolName, output string, err error) {
			<-foregroundDone
			b.deliverBackgroundToolResult(delivery.Chat, sessionKey, transcriptCommitted, toolName, output, err)
		},
		OnRunStarted: func(info agent.RunStartInfo) {
			runInfo = info
			if b.controlHub == nil {
				return
			}
			b.controlHub.Emit(control.EvtSessionAccepted, control.SessionInfo{
				ChatID:        info.ChatID,
				Model:         info.Model,
				ModelTier:     valueOrStatus(info.ModelTier, "default"),
				Effort:        valueOrStatus(info.Effort, "off"),
				Backend:       info.Backend,
				BackendHealth: string(info.BackendHealth.Status),
				State:         "running",
			})
			b.controlHub.Emit(control.EvtRunStarted, control.RunEventPayload{ChatID: info.ChatID})
		},
		PreUserSystemNotes: preNotes,
		MemoryScope:        b.memoryRecallContext(chatID, userID, string(delivery.Chat.Type), sessionKey),
		// Group turns stay non-operator: the debouncer and the steer/collect
		// queues merge texts per chat, so a group turn has no single sender.
		ExecAllowed: b.operatorPrivateChat(userID, string(delivery.Chat.Type)),
	}
	events := b.hub.Submit(req)

	// ── Render events back to Telegram ──

	var result *agent.AgentResponse
	var profileName string
	for ev := range events {
		switch ev.Type {
		case agent.RunEventDone:
			result = ev.Result
			profileName = ev.ProfileName

		case agent.RunEventError:
			tracker.flush(b.store, false)
			stopTyping()
			if liveEditor != nil {
				liveEditor.Stop()
			}
			ackHandle := b.ackManager.TakeIfCurrent(turnAck)
			timedOut := errors.Is(ev.Err, context.DeadlineExceeded)
			if !timedOut && (ctx.Err() != nil || errors.Is(ev.Err, context.Canceled)) {
				if ackHandle != nil {
					b.updateAckStatus(ackHandle, jobStatusCancelled, stoppedBeforeDoneDetail)
				}
				if b.controlHub != nil {
					b.controlHub.Emit(control.EvtRunFailed, control.RunEventPayload{
						ChatID: chatID,
						Error:  "cancelled",
					})
				}
				return nil
			}
			log.Printf("[bot] hub error for session %s: %v", sessionKey, ev.Err)
			if b.controlHub != nil {
				b.controlHub.Emit(control.EvtRunFailed, control.RunEventPayload{
					ChatID: chatID,
					Error:  ev.Err.Error(),
				})
			}
			if timedOut {
				const detail = "This turn timed out before it could finish."
				if !b.updateAckStatus(ackHandle, jobStatusFailed, detail) {
					b.api.Send(delivery.Chat, "⌛ "+detail) //nolint:errcheck
				}
			} else if !b.updateAckStatus(ackHandle, jobStatusFailed, genericFailureDetail) {
				b.api.Send(delivery.Chat, runFailureText) //nolint:errcheck
			}
			return nil
		}
	}

	if result == nil {
		// Run was cancelled before producing a result.
		if liveEditor != nil {
			liveEditor.Stop()
		}
		if ackHandle := b.ackManager.TakeIfCurrent(turnAck); ackHandle != nil {
			b.updateAckStatus(ackHandle, jobStatusCancelled, stoppedBeforeDoneDetail)
		}
		if b.controlHub != nil {
			b.controlHub.Emit(control.EvtRunFailed, control.RunEventPayload{
				ChatID: chatID,
				Error:  "cancelled",
			})
		}
		return nil
	}

	// Flush skill score updates — run completed successfully.
	tracker.flush(b.store, true)

	// Emit run.completed to control hub.
	if b.controlHub != nil {
		b.controlHub.Emit(control.EvtRunCompleted, control.RunEventPayload{ChatID: chatID})
	}

	// Record token usage.
	if result.PromptTokens > 0 || result.CompletionTokens > 0 {
		b.store.UpdateTokenUsage(chatID, result.PromptTokens, result.CompletionTokens, result.TotalTokens)
	}

	// Deliver images the model returned inside its own message. A natively
	// image-capable backend answers an image request this way instead of
	// calling image_gen, and it usually sends no text at all — so this must run
	// before the empty-message paths below, or the picture is lost and the user
	// is told the model produced nothing.
	imagesDelivered := b.deliverInlineImages(delivery.Chat, result.Images)

	// Suppress internal sentinel tokens.
	trimmed := strings.TrimSpace(result.Message)
	if trimmed == "SILENT_REPLY" || trimmed == "HEARTBEAT_OK" {
		log.Printf("[bot] agent '%s' returned silent token: %s — suppressing reply", profileName, trimmed)
		if ackHandle := b.ackManager.TakeIfCurrent(turnAck); ackHandle != nil {
			b.updateAckStatus(ackHandle, jobStatusCompleted, silentReplyDetail)
		}
		return nil
	}

	// Build the outbound message, optionally appending a usage footer.
	// Strip Active Memory recall tags so the raw injection markers never
	// leak into a Telegram reply, even if the model echoes them back.
	msg := agent.StripActiveMemoryTags(result.Message)
	usageMode, _ := b.store.GetSessionOption(chatID, "usage_mode")
	if (usageMode == "tokens" || usageMode == "full") && result.PromptTokens > 0 {
		msg += "\n\n" + FormatUsageFooter(result.PromptTokens, result.CompletionTokens)
	}
	if usageMode == "full" {
		if footer := formatMemoryContextFooter(result.MemoryContext); footer != "" {
			msg += "\n\n" + footer
		}
	}
	if footer := deepThinkFooter(overrides, runInfo, escalation); footer != "" {
		msg += "\n\n" + footer
	}

	// Extract and send emoji reactions.
	msg, reactions := parseReactions(msg)
	if len(reactions) > 0 && delivery.Message != nil {
		for _, emoji := range reactions {
			if err := b.api.React(delivery.Chat, delivery.Message, telebot.Reactions{
				Reactions: []telebot.Reaction{{Type: telebot.ReactionTypeEmoji, Emoji: emoji}},
			}); err != nil {
				log.Printf("[bot] failed to set reaction %s: %v", emoji, err)
			}
		}
	}

	// Extract reply-to tags.
	replyTarget := parseReplyTags(msg)
	msg = replyTarget.Clean

	// Guard against empty messages (Telegram rejects them).
	if strings.TrimSpace(msg) == "" {
		// A picture that already reached the chat is the answer. Warning about
		// an empty response underneath it calls a delivered image a failure.
		if imagesDelivered > 0 {
			b.removeAckAfterReply(b.ackManager.TakeIfCurrent(turnAck))
			return nil
		}
		msg = "⚠️ Got an empty response from the model."
	}

	// Stop updating the preview once final delivery begins.
	if liveEditor != nil {
		liveEditor.Stop()
	}

	ackHandle := b.ackManager.TakeIfCurrent(turnAck)
	replyToID := replyTarget.MessageID
	if replyToID == -1 && delivery.Message != nil {
		replyToID = delivery.Message.ID
	}
	var deliverDM func()
	if delivery.Chat.Type == telebot.ChatPrivate {
		deliverDM = b.prepareInteractiveReply(delivery.Chat, msg, replyToID, ackHandle, result.IsFallback)
	} else {
		b.deliverHubReply(delivery.Chat, msg, replyToID, ackHandle, result.IsFallback)
	}

	// Persist to scoped daily memory.
	memoryEntry := fmt.Sprintf("Assistant (%s): %s", profileName, result.Message)
	if result.ToolUsed {
		memoryEntry += fmt.Sprintf(" [Tool: %s]", result.ToolName)
	}
	b.appendToTelegramMemory(delivery.Chat, senderIDFromMessage(delivery.Message), memoryEntry)

	// Persist session state unless the response is a synthetic fallback.
	// Fallback messages pollute history and cause the model to lose track of tasks.
	if !result.IsFallback {
		// Persist session state (legacy single-string for backwards compat).
		if err := b.store.SaveSession(chatID, result.Message); err != nil {
			log.Printf("[bot] failed to save session: %v", err)
		}
		// Persist both user and assistant messages to v2 transcript in a single
		// transaction on success only. A non-atomic write could leave an orphaned
		// user message that produces consecutive user turns on the next request,
		// which most providers (Anthropic, etc.) reject as invalid.
		if err := b.store.SaveSessionMessagePairV2(string(sessionKey), content, result.Message, jobID); err != nil {
			log.Printf("[bot] failed to persist v2 transcript: %v", err)
		} else {
			transcriptCommitted = true
		}
	} else {
		// The reply is synthetic; the question is not. SaveSessionMessagePairV2
		// writes both rows in one transaction, so skipping the call erased the
		// user's own message along with the apology — the next turn had no record
		// it had ever been asked. Keep the question, and store a short marker in
		// place of the synthetic reply: enough for the model to see the turn
		// failed, too little to derail it. SaveSession stays skipped, since that
		// is the "last good answer" cache.
		if err := b.store.SaveSessionMessagePairV2(string(sessionKey), content, fallbackTranscriptNote, jobID); err != nil {
			log.Printf("[bot] failed to persist v2 transcript for fallback response: %v", err)
		} else {
			transcriptCommitted = true
		}
		log.Printf("[bot] stored the question without the synthetic fallback reply")
	}

	if deliverDM != nil {
		// The answer and its history are ready. Telegram delivery can take
		// longer than a new turn, so release the active run before any send.
		// Count the delivery first: once the queue is released nothing else
		// shows that this reply is still being written.
		b.replyDeliveries.Add(1)
		defer b.replyDeliveries.Add(-1)
		if onReplyReady != nil {
			onReplyReady()
		}
		stopTyping()
		deliverDM()
	}
	log.Printf("[bot] session %s processed (agent: %s)", sessionKey, profileName)
	return nil
}

func (b *Bot) deliverHubReply(chat *telebot.Chat, text string, replyToID int, ack *AckHandle, fallback bool) {
	if fallback {
		b.updateAckStatus(ack, jobStatusFailed, fallbackStatusDetail)
	}
	delivered := true
	for i, chunk := range splitMessage(text, maxTelegramRichMessageLen) {
		options := &telebot.SendOptions{}
		if i == 0 && replyToID > 0 {
			options.ReplyTo = &telebot.Message{ID: replyToID}
		}
		if _, err := b.sendTelegramRichMarkdown(chat, chunk, options); err != nil {
			delivered = false
			log.Printf("[bot] failed to send chunk %d for chat %d: %v", i, chat.ID, err)
		}
	}
	if !delivered {
		b.reportReplyDeliveryFailure(chat, ack)
	} else if !fallback {
		b.removeAckAfterReply(ack)
	}
}

const backgroundToolOutboxOrigin = "background_tool"

// A turn without a committed transcript can still notify the user, but must not
// replay an orphaned tool result to the model.
func (b *Bot) deliverBackgroundToolResult(chat *telebot.Chat, sessionKey agent.SessionKey, transcriptCommitted bool, toolName, output string, toolErr error) {
	message := fmt.Sprintf("Background tool %s finished.", toolName)
	switch {
	case errors.Is(toolErr, context.Canceled):
		message = fmt.Sprintf("Background tool %s cancelled.", toolName)
		output = ""
	case toolErr != nil:
		message = fmt.Sprintf("Background tool %s failed: %v", toolName, toolErr)
	}
	if output != "" {
		message += "\n\n" + output
	}
	// Redact before cutting so a cut through a credential cannot expose a fragment.
	message = tools.TruncateHeadTail(redact.Redact(redact.Assignments(message)), 3500)

	outboxID, release, enqueueErr := b.beginDirectOutbox(func() (int64, error) {
		if transcriptCommitted {
			return b.store.EnqueueSessionReplySending(string(sessionKey), chat.ID, message, backgroundToolOutboxOrigin)
		}
		return b.store.EnqueueOutboxSending(chat.ID, message, backgroundToolOutboxOrigin)
	})
	if enqueueErr != nil {
		log.Printf("[bot] could not persist background tool result: %v", enqueueErr)
	} else {
		defer release()
	}

	sent, sendErr := b.api.Send(chat, message, &telebot.SendOptions{})
	if sendErr != nil {
		log.Printf("[bot] could not send background tool result: %v", sendErr)
		if enqueueErr == nil {
			if err := b.store.RecordOutboxFailure(outboxID, sendErr.Error()); err != nil {
				log.Printf("[bot] could not record background tool delivery failure id=%d: %v", outboxID, err)
			}
		}
		return
	}
	if enqueueErr == nil {
		var sentID int64
		if sent != nil {
			sentID = int64(sent.ID)
		}
		if err := b.store.MarkOutboxDelivered(outboxID, sentID); err != nil {
			log.Printf("[bot] could not mark background tool result delivered id=%d: %v", outboxID, err)
		}
	}
}

// trimHistoryToTokenBudget drops the oldest messages until the total fits within
// 40% of the model's context window. This is token-aware: long messages consume
// more budget, short messages leave room for more history. Messages are always
// dropped in pairs (user+assistant) to avoid orphaned roles.
func trimHistoryToTokenBudget(history []ai.ChatMessage, model string) []ai.ChatMessage {
	const historyBudgetFraction = 0.40
	budget := int(float64(agent.ModelLimits(model)) * historyBudgetFraction)

	tc := agent.NewTokenCounter()
	msgs := make([]agent.Message, len(history))
	for i, m := range history {
		msgs[i] = agent.Message{Role: m.Role, Content: m.Content}
	}

	total := tc.CountMessages(msgs)
	if total <= budget {
		return history
	}

	// Drop messages from the front (oldest) until we fit.
	// Drop in pairs to keep user/assistant alternation clean.
	for len(history) > 2 && total > budget {
		// Estimate tokens for the message being dropped.
		dropped := tc.CountTokens(history[0].Content) + 4 // +4 for message overhead
		history = history[1:]
		total -= dropped

		// If the next message forms a pair, drop it too.
		if len(history) > 0 {
			dropped = tc.CountTokens(history[0].Content) + 4
			history = history[1:]
			total -= dropped
		}
	}

	return history
}

// splitMessage breaks a long message into chunks that fit within maxLen.
// Splits on newline boundaries when possible.
func splitMessage(msg string, maxLen int) []string {
	runes := []rune(msg)
	if maxLen <= 0 || len(runes) <= maxLen {
		return []string{msg}
	}
	var chunks []string
	for len(runes) > 0 {
		if len(runes) <= maxLen {
			chunks = append(chunks, string(runes))
			break
		}
		// Find last newline before maxLen.
		cut := maxLen
		for i := maxLen - 1; i > 0; i-- {
			if runes[i] == '\n' {
				cut = i
				break
			}
		}
		chunks = append(chunks, string(runes[:cut]))
		runes = runes[cut:]
		if len(runes) > 0 && runes[0] == '\n' {
			runes = runes[1:]
		}
	}
	return chunks
}

func formatMemoryContextFooter(pack *memory.ContextPack) string {
	if pack == nil {
		return ""
	}

	footer := "Memory sources: " + pack.SourceSummary()
	if pack.Truncation.Truncated {
		footer += fmt.Sprintf(" (truncated, %d/%d chars)", pack.Truncation.UsedChars, pack.Truncation.BudgetChars)
	}
	return footer
}

// skillTracker records which skills were invoked during a run so their
// utility scores can be updated once the outcome is known.
type skillTracker struct {
	mu     sync.Mutex
	skills map[string]struct{}
}

func newSkillTracker() *skillTracker {
	return &skillTracker{skills: make(map[string]struct{})}
}

// observe checks whether a finished tool event corresponds to reading a
// SKILL.md file and, if so, records the skill name.
func (t *skillTracker) observe(event agent.ToolEvent) {
	if event.Type != agent.ToolEventFinished {
		return
	}
	if event.ToolName != "file" {
		return
	}
	// Extract path from the JSON arguments stored in event.Input.
	// The file tool receives e.g. {"command":"read","path":"…/SKILL.md"}.
	var params struct {
		Command string `json:"command"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal([]byte(event.Input), &params); err != nil {
		return
	}
	if params.Command != "read" {
		return
	}
	if filepath.Base(params.Path) != "SKILL.md" {
		return
	}
	// The skill name is the parent directory of SKILL.md.
	skillName := filepath.Base(filepath.Dir(params.Path))
	if skillName == "" || skillName == "." {
		return
	}
	t.mu.Lock()
	t.skills[skillName] = struct{}{}
	t.mu.Unlock()
}

// flush records the outcome for all observed skills in the provided store.
// It is safe to call even when no skills were observed.
func (t *skillTracker) flush(store skillScoreRecorder, success bool) {
	t.mu.Lock()
	names := make([]string, 0, len(t.skills))
	for name := range t.skills {
		names = append(names, name)
	}
	t.mu.Unlock()

	for _, name := range names {
		if err := store.RecordSkillResult(name, success); err != nil {
			log.Printf("[skills] failed to record result for %q: %v", name, err)
		}
	}
}

// skillScoreRecorder is the subset of storage.Store needed for skill tracking.
type skillScoreRecorder interface {
	RecordSkillResult(skillName string, success bool) error
}
