package bot

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/untrusted"
)

const (
	mediaGroupQuietTime = 400 * time.Millisecond
	mediaGroupMaxWait   = 1500 * time.Millisecond
	mediaGroupMaxPhotos = 10
	mediaGroupMaxBytes  = 10 * 1024 * 1024
	maxMediaSize        = 10 * 1024 * 1024
)

type MediaGroupBuffer struct {
	mu      sync.Mutex
	groups  map[mediaGroupKey]*mediaGroupEntry
	stopped bool
}

type mediaGroupKey struct {
	chatID int64
	id     string
}

type mediaGroupEntry struct {
	photos   []*telebot.Message
	deadline time.Time
	timer    *time.Timer
	version  int
	skipped  int
	respond  bool
}

func NewMediaGroupBuffer() *MediaGroupBuffer {
	return &MediaGroupBuffer{groups: make(map[mediaGroupKey]*mediaGroupEntry)}
}

func (mgb *MediaGroupBuffer) AddPhoto(msg *telebot.Message, respond bool, callback func([]*telebot.Message, int)) {
	mgb.mu.Lock()
	defer mgb.mu.Unlock()
	if mgb.stopped {
		return
	}

	key := mediaGroupKey{chatID: msg.Chat.ID, id: msg.AlbumID}
	entry := mgb.groups[key]
	if entry == nil {
		entry = &mediaGroupEntry{deadline: time.Now().Add(mediaGroupMaxWait)}
		mgb.groups[key] = entry
	}
	entry.respond = entry.respond || respond
	index, exists := slices.BinarySearchFunc(entry.photos, msg.ID, func(photo *telebot.Message, id int) int {
		return cmp.Compare(photo.ID, id)
	})
	if exists {
		return
	}
	if len(entry.photos) < mediaGroupMaxPhotos {
		entry.photos = slices.Insert(entry.photos, index, msg)
	} else {
		entry.skipped++
		if index < mediaGroupMaxPhotos {
			copy(entry.photos[index+1:], entry.photos[index:])
			entry.photos[index] = msg
		}
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	entry.version++
	version := entry.version
	entry.timer = time.AfterFunc(min(mediaGroupQuietTime, time.Until(entry.deadline)), func() {
		mgb.mu.Lock()
		if mgb.groups[key] != entry || entry.version != version {
			mgb.mu.Unlock()
			return
		}
		delete(mgb.groups, key)
		mgb.mu.Unlock()
		if entry.respond {
			callback(entry.photos, entry.skipped)
		}
	})
}

func (mgb *MediaGroupBuffer) Stop() {
	mgb.mu.Lock()
	defer mgb.mu.Unlock()
	mgb.stopped = true
	for _, entry := range mgb.groups {
		entry.timer.Stop()
	}
	clear(mgb.groups)
}

// registerMediaHandlers sets up handlers for photos, voice, stickers, documents
func (b *Bot) registerMediaHandlers(ctx context.Context) {
	// Handle photos
	b.api.Handle(telebot.OnPhoto, b.guardUnauthorizedDM(false, func(c telebot.Context) error {
		return b.handlePhotoMessage(ctx, c)
	}))

	// Handle voice messages
	b.api.Handle(telebot.OnVoice, b.guardUnauthorizedDM(false, func(c telebot.Context) error {
		return b.handleVoiceRoute(ctx, c)
	}))

	// Handle stickers (static only)
	b.api.Handle(telebot.OnSticker, b.guardUnauthorizedDM(false, func(c telebot.Context) error {
		return b.handleStickerMessage(ctx, c)
	}))

	// Handle documents
	b.api.Handle(telebot.OnDocument, b.guardUnauthorizedDM(false, func(c telebot.Context) error {
		return b.handleDocumentMessage(ctx, c)
	}))

	// Catch-all for message kinds with no dedicated handler (video, animation,
	// video notes, audio, …). Without this, telebot drops them SILENTLY: a
	// forwarded post with a video produced no journal line and no reply, which
	// reads exactly like a hung bot (reported 2026-08-21). If the message
	// carries usable text (caption or forwarded text), route it through the
	// normal text flow; otherwise say honestly what arrived and that this kind
	// is not supported yet. Never again silence.
	unsupported := b.guardUnauthorizedDM(false, func(c telebot.Context) error {
		return b.handleUnsupportedMessage(ctx, c)
	})
	for _, endpoint := range []string{
		telebot.OnVideo, telebot.OnAnimation, telebot.OnVideoNote, telebot.OnAudio,
		telebot.OnLocation, telebot.OnContact, telebot.OnPoll, telebot.OnVenue, telebot.OnDice,
	} {
		b.api.Handle(endpoint, unsupported)
	}
}

// handleUnsupportedMessage deals with message kinds the bot has no real
// pipeline for. Priority one is visibility: log it, acknowledge it.
func (b *Bot) handleUnsupportedMessage(ctx context.Context, c telebot.Context) error {
	msg := c.Message()
	if (msg.Video != nil || msg.Audio != nil) && b.respondsTo(msg) {
		b.autoFileMedia(msg, "")
	}
	// Videos and video notes get a real pipeline: Scribe transcription with a
	// summary delivered back to the chat (same flow as /video_summary).
	if msg.Video != nil || msg.VideoNote != nil {
		log.Printf("[recv] video kind=%s chat=%d size=%dB — routing to scribe upload",
			describeMessageKind(msg), msg.Chat.ID, videoFileSize(msg))
		return b.handleForwardedVideo(ctx, c)
	}
	// Audio files (an .m4a voice note forwarded from WhatsApp arrives as
	// msg.Audio) go to Scribe and the configured skill when it is enabled.
	if msg.Audio != nil && b.scribeAudioSkillName() != "" {
		return b.handleScribeAudio(ctx, c)
	}
	kind := describeMessageKind(msg)
	text := strings.TrimSpace(msg.Caption)
	if text == "" {
		text = strings.TrimSpace(msg.Text)
	}
	log.Printf("[recv] unsupported message kind=%s chat=%d forwarded=%t caption_len=%d",
		kind, msg.Chat.ID, isForwarded(msg), len(text))

	if text != "" {
		// The interesting part of a forwarded post is usually its caption —
		// feed it through the regular text pipeline (auth, router, agent) by
		// rewriting the message text in place; handleMessage reads msg.Text.
		if isForwarded(msg) {
			msg.Text = text
		} else {
			msg.Text = fmt.Sprintf("[%s с подписью] %s", kind, text)
		}
		return b.handleMessage(ctx, c)
	}
	return c.Send(fmt.Sprintf("Получил %s — обрабатывать этот тип сообщений пока не умею. Перешли текстом или скриншотом, и я разберу.", kind))
}

func describeMessageKind(m *telebot.Message) string {
	switch {
	case m == nil:
		return "сообщение"
	case m.Video != nil:
		return "видео"
	case m.Animation != nil:
		return "анимацию (GIF)"
	case m.VideoNote != nil:
		return "видео-кружок"
	case m.Audio != nil:
		return "аудио"
	case m.Location != nil:
		return "геолокацию"
	case m.Contact != nil:
		return "контакт"
	case m.Poll != nil:
		return "опрос"
	case m.Dice != nil:
		return "кубик"
	default:
		return "сообщение неподдерживаемого типа"
	}
}

// handlePhotoMessage processes incoming photos
func (b *Bot) handlePhotoMessage(ctx context.Context, c telebot.Context) error {
	msg := c.Message()
	chatID := msg.Chat.ID
	userID := msg.Sender.ID

	// Auth check — deny before any state mutation and emit structured audit log.
	if !b.authManager.CheckAccess(userID, chatID) {
		logDeniedAccess(userID, msg.Sender.Username, chatID, string(msg.Chat.Type))
		return c.Send("🔒 Not authorized.")
	}

	if msg.Photo == nil {
		return nil
	}
	respond := b.groupManager.ShouldRespond(chatID, msg, b.api.Me.Username)
	if msg.AlbumID != "" {
		b.mediaGroupBuf.AddPhoto(msg, respond, func(photos []*telebot.Message, skipped int) {
			if ctx.Err() == nil {
				b.processPhotoAlbum(ctx, photos, skipped)
			}
		})
		return nil
	}
	if !respond {
		return nil
	}
	b.autoFileMedia(msg, "")

	input, _, err := b.photoInput(msg, maxMediaSize)
	if err != nil {
		log.Printf("[photo] failed to process photo: %v", err)
		return c.Send("❌ Could not process the photo. Check that it is no larger than 10 MB and try again.")
	}
	b.routePhotoTurn(ctx, newTelegramDelivery(c), input, true)
	return nil
}

func (b *Bot) processPhotoAlbum(ctx context.Context, photos []*telebot.Message, skipped int) {
	remaining := mediaGroupMaxBytes
	inputs := make([]chatInput, 0, len(photos)+1)
	for _, msg := range photos {
		if ctx.Err() != nil {
			return
		}
		b.autoFileMedia(msg, "")
		input, size, err := b.photoInput(msg, remaining)
		if err != nil {
			log.Printf("[photo] skipped album photo: %v", err)
			skipped++
			if caption := forwardedText(msg, msg.Caption); caption != "" {
				inputs = append(inputs, chatInput{text: caption, lastMessageID: msg.ID})
			}
			continue
		}
		remaining -= size
		inputs = append(inputs, input)
	}
	first := photos[0]
	hasContent := len(inputs) > 0
	if skipped > 0 {
		notice := fmt.Sprintf("⚠️ Skipped %d album photo(s) because of download errors or the album limits (%d photos, 10 MB total).", skipped, mediaGroupMaxPhotos)
		if _, err := b.api.Send(first.Chat, notice); err != nil {
			log.Printf("[photo] could not send album notice: %v", err)
		}
		inputs = append(inputs, chatInput{text: notice})
	}
	if !hasContent {
		return
	}
	combined := combineChatInputs(inputs)
	combined.lastMessageID = photos[len(photos)-1].ID
	b.routePhotoTurn(ctx, telegramDelivery{Chat: first.Chat, Message: first}, combined, false)
}

func (b *Bot) photoInput(msg *telebot.Message, limit int) (chatInput, int, error) {
	photo := *msg.Photo
	if limit <= 0 || photo.FileSize > int64(limit) {
		return chatInput{}, 0, fmt.Errorf("photo exceeds remaining %d-byte limit", limit)
	}

	reader, err := b.api.File(&photo.File)
	if err != nil {
		return chatInput{}, 0, fmt.Errorf("download photo: %w", err)
	}
	defer reader.Close()

	data, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if err != nil {
		return chatInput{}, 0, fmt.Errorf("read photo: %w", err)
	}
	if len(data) == 0 || len(data) > limit {
		return chatInput{}, 0, fmt.Errorf("invalid photo payload size (%d bytes, limit %d)", len(data), limit)
	}

	caption := forwardedText(msg, msg.Caption)
	if caption == "" {
		caption = "User sent a photo."
	}

	content := untrusted.Wrap("Telegram attachment", fmt.Sprintf("[Photo attached: %dx%d, %d bytes]", photo.Width, photo.Height, len(data))) + "\n" + caption
	if err := b.store.SaveMessage(msg.Chat.ID, int64(msg.ID), msg.Sender.ID, msg.Sender.Username, content); err != nil {
		log.Printf("Failed to save message: %v", err)
	}
	return chatInput{text: content, blocks: buildVisionImageContent(data, "image/jpeg", caption), lastMessageID: msg.ID}, len(data), nil
}

func (b *Bot) routePhotoTurn(ctx context.Context, delivery telegramDelivery, input chatInput, debounce bool) {
	chatID := delivery.Chat.ID
	sessionKey := sessionKeyForChat(delivery.Chat)
	if b.queueManager.enqueue(chatID, input, true) || b.handleWithQueueMode(sessionKey, chatID, input) {
		b.sendQueuedAck(delivery.Chat)
		return
	}
	b.sendImmediateAck(delivery.Chat, delivery.Message.ID)
	const errorText = "❌ Sorry, I encountered an error processing your photo."
	if debounce {
		b.debounceMediaTurn(ctx, delivery, sessionKey, input, errorText)
	} else {
		b.handleCombinedChatTurn(ctx, delivery, sessionKey, input, nil, errorText)
	}
}

func buildVisionImageContent(data []byte, mediaType string, text string) []ai.ContentBlock {
	if len(data) == 0 {
		return nil
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	blocks := []ai.ContentBlock{{
		Type: "image",
		Source: &ai.ContentSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      encoded,
		},
	}}
	if text != "" {
		blocks = append(blocks, ai.ContentBlock{Type: "text", Text: text})
	}
	return blocks
}

// handleVoiceRoute sends a voice note to the Scribe audio skill pipeline when
// it is enabled for this instance, and to the STT flow otherwise.
func (b *Bot) handleVoiceRoute(ctx context.Context, c telebot.Context) error {
	if b.scribeAudioSkillName() != "" {
		return b.handleScribeAudio(ctx, c)
	}
	return b.handleVoiceMessage(ctx, c)
}

// handleVoiceMessage processes incoming voice messages by transcribing them via
// the configured Whisper STT API and routing the text through the normal agent
// pipeline.
func (b *Bot) handleVoiceMessage(ctx context.Context, c telebot.Context) error {
	msg := c.Message()
	chatID := msg.Chat.ID
	userID := msg.Sender.ID

	if !b.authManager.CheckAccess(userID, chatID) {
		logDeniedAccess(userID, msg.Sender.Username, chatID, string(msg.Chat.Type))
		return c.Send("🔒 Not authorized.")
	}

	if !b.groupManager.ShouldRespond(chatID, msg, b.api.Me.Username) {
		return nil
	}

	voice := msg.Voice
	if voice == nil {
		return nil
	}

	logger.Debugf("Bot: voice from user=%d chat=%d duration=%ds", userID, chatID, voice.Duration)

	if b.voiceTranscriber == nil || !b.voiceTranscriber.IsAvailable() {
		content := fmt.Sprintf("[Voice message: %ds] (STT not configured)", voice.Duration)
		if err := b.store.SaveMessage(chatID, int64(msg.ID), userID, msg.Sender.Username, content); err != nil {
			log.Printf("Failed to save message: %v", err)
		}
		return c.Send("🎤 Voice message received. Speech-to-text is not configured (set stt.base_url in config).")
	}

	// Show typing while we download + transcribe
	stopTyping := NewTypingIndicator(b.api, msg.Chat)
	defer stopTyping()

	// Download voice file
	reader, err := b.api.File(&voice.File)
	if err != nil {
		log.Printf("[voice] failed to get file: %v", err)
		return c.Send("❌ Failed to download voice message.")
	}
	defer reader.Close()

	data, err := io.ReadAll(reader)
	if err != nil {
		log.Printf("[voice] failed to read file: %v", err)
		return c.Send("❌ Failed to read voice message.")
	}

	// Write to a temp file for the multipart upload
	tmp, err := os.CreateTemp("", "voice_*.ogg")
	if err != nil {
		log.Printf("[voice] failed to create temp file: %v", err)
		return c.Send("❌ Failed to process voice message.")
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		log.Printf("[voice] failed to write temp file: %v", err)
		return c.Send("❌ Failed to process voice message.")
	}
	tmp.Close()

	// Transcribe
	result, err := b.voiceTranscriber.Transcribe(ctx, tmpName)
	if err != nil {
		log.Printf("[voice] transcription failed: %v", err)
		return c.Send("❌ Failed to transcribe voice message. Please try again or type your message.")
	}

	text := strings.TrimSpace(result.Text)
	if text == "" {
		return c.Send("🎤 Could not understand voice message. Please try again.")
	}

	logger.Debugf("Bot: voice transcribed text=%q confidence=%.2f", text, result.Confidence)

	// If confidence is below threshold, warn the user but still process
	if !b.voiceTranscriber.IsHighConfidence(result.Confidence) {
		warning := fmt.Sprintf("🎤 _%s_\n\n⚠️ Low transcription confidence — please correct me if I misheard.", escapeMarkdownV1(text))
		if err := c.Send(warning, &telebot.SendOptions{ParseMode: telebot.ModeMarkdown}); err != nil {
			log.Printf("[voice] failed to send low-confidence warning: %v", err)
		}
	}

	// Process transcribed text through the normal agent pipeline
	text = forwardedText(msg, text)
	if err := b.store.SaveMessage(chatID, int64(msg.ID), userID, msg.Sender.Username, text); err != nil {
		log.Printf("Failed to save message: %v", err)
	}

	delivery := newTelegramDelivery(c)
	sessionKey := sessionKeyForChat(msg.Chat)
	b.sendImmediateAck(delivery.Chat, msg.ID)
	b.debounceMediaTurn(ctx, delivery, sessionKey, chatInput{text: text, lastMessageID: msg.ID}, "❌ Sorry, I encountered an error processing your voice message.")

	return nil
}

// escapeMarkdownV1 escapes characters that are special in Telegram's legacy
// Markdown (v1) parse mode.
func escapeMarkdownV1(s string) string {
	r := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"`", "\\`",
		"[", "\\[",
	)
	return r.Replace(s)
}

// handleStickerMessage processes incoming stickers
func (b *Bot) handleStickerMessage(ctx context.Context, c telebot.Context) error {
	msg := c.Message()
	chatID := msg.Chat.ID
	userID := msg.Sender.ID

	if !b.authManager.CheckAccess(userID, chatID) {
		logDeniedAccess(userID, msg.Sender.Username, chatID, string(msg.Chat.Type))
		return c.Send("🔒 Not authorized.")
	}

	if !b.groupManager.ShouldRespond(chatID, msg, b.api.Me.Username) {
		return nil
	}

	sticker := msg.Sticker
	if sticker == nil {
		return nil
	}

	logger.Debugf("Bot: sticker from user=%d chat=%d emoji=%s", userID, chatID, sticker.Emoji)

	// Process sticker as emoji context
	content := fmt.Sprintf("[Sticker: %s]", sticker.Emoji)

	if err := b.store.SaveMessage(chatID, int64(msg.ID), userID, msg.Sender.Username, content); err != nil {
		log.Printf("Failed to save message: %v", err)
	}

	// Process through pipeline via hub
	delivery := newTelegramDelivery(c)
	sessionKey := sessionKeyForChat(msg.Chat)
	b.sendImmediateAck(delivery.Chat, msg.ID)
	b.debounceMediaTurn(ctx, delivery, sessionKey, chatInput{text: content, lastMessageID: msg.ID}, "❌ Sorry, I encountered an error processing your sticker.")

	return nil
}

// handleDocumentMessage processes incoming documents
func (b *Bot) handleDocumentMessage(ctx context.Context, c telebot.Context) error {
	msg := c.Message()
	chatID := msg.Chat.ID
	userID := msg.Sender.ID

	if !b.authManager.CheckAccess(userID, chatID) {
		logDeniedAccess(userID, msg.Sender.Username, chatID, string(msg.Chat.Type))
		return c.Send("🔒 Not authorized.")
	}

	if !b.groupManager.ShouldRespond(chatID, msg, b.api.Me.Username) {
		return nil
	}

	doc := msg.Document
	if doc == nil {
		return nil
	}

	if audioDocument(doc) && b.scribeAudioSkillName() != "" {
		log.Printf("[recv] document kind=%s chat=%d size=%dB — routing to scribe audio skill",
			doc.MIME, chatID, doc.FileSize)
		b.autoFileMedia(msg, "")
		return b.handleScribeAudio(ctx, c)
	}

	// A video forwarded "as a file" arrives as a Document, not as msg.Video.
	// Route it into the same Scribe pipeline instead of handing the model a
	// "[Document: name, N bytes]" string it can do nothing with.
	if transcribableDocument(doc) {
		log.Printf("[recv] document kind=%s chat=%d size=%dB — routing to scribe upload",
			doc.MIME, chatID, doc.FileSize)
		b.autoFileMedia(msg, "")
		return b.handleForwardedVideo(ctx, c)
	}

	logger.Debugf("Bot: document from user=%d chat=%d name=%s size=%d", userID, chatID, doc.FileName, doc.FileSize)

	caption := forwardedText(msg, msg.Caption)
	if caption == "" {
		caption = "User sent a document."
	}

	// Download the file and keep it where the file tool can read it. Until
	// 2026-09-02 the model only ever saw "[Document: name, N bytes]", guessed a
	// path under the soul directory, failed, and spent a quarter of an hour
	// hunting for the file across the host with exec.
	content := caption + "\n\n" + untrusted.Wrap("Telegram document", fmt.Sprintf("[Document: %s, %d bytes]", doc.FileName, doc.FileSize))
	saved, err := b.saveIncomingDocument(doc, msg.ID)
	if err != nil {
		log.Printf("[document] chat=%d name=%q size=%dB not saved: %v", chatID, doc.FileName, doc.FileSize, err)
		content = caption + "\n\n" + untrusted.Wrap("Telegram document", fmt.Sprintf("[Document: %s, %d bytes]\n(The file could not be downloaded: %v)", doc.FileName, doc.FileSize, err))
	} else {
		log.Printf("[document] chat=%d name=%q saved=%s size=%dB inline=%t", chatID, doc.FileName, saved.path, saved.size, saved.inline != "")
		content = describeSavedDocument(doc.FileName, caption, saved)
	}

	b.autoFileMedia(msg, saved.path)

	if err := b.store.SaveMessage(chatID, int64(msg.ID), userID, msg.Sender.Username, content); err != nil {
		log.Printf("Failed to save message: %v", err)
	}

	delivery := newTelegramDelivery(c)
	sessionKey := sessionKeyForChat(msg.Chat)
	b.sendImmediateAck(delivery.Chat, msg.ID)
	b.debounceMediaTurn(ctx, delivery, sessionKey, chatInput{text: content, lastMessageID: msg.ID}, "❌ Sorry, I encountered an error processing your document.")

	return nil
}

func (b *Bot) debounceMediaTurn(ctx context.Context, delivery telegramDelivery, sessionKey agent.SessionKey, input chatInput, errorText string) {
	b.debouncer.debounceInputs(delivery.Chat.ID, []chatInput{input}, func(combined chatInput) {
		b.handleCombinedChatTurn(ctx, delivery, sessionKey, combined, nil, errorText)
	})
}

func videoFileSize(m *telebot.Message) int64 {
	switch {
	case m.Video != nil:
		return m.Video.FileSize
	case m.VideoNote != nil:
		return m.VideoNote.FileSize
	}
	return 0
}
