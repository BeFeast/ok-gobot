package bot

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/storage"
)

const (
	artifactListLimit     = 10
	maxAutoFiledLinks     = 10
	artifactReplyMaxRunes = 3800
	artifactURIMaxRunes   = 300

	artifactSaveUsage   = "Usage: /save <url or note> [#tag ...]"
	artifactSearchUsage = "Usage: /artifacts search <query>\nFilters: kind:link, kind:image, kind:file, kind:note, source:reddit.com, tag:go or #go"
)

var (
	inboxURLPattern     = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"` + "`" + `]+`)
	inboxHashtagPattern = regexp.MustCompile(`(^|\s)#([\p{L}\p{N}_][\p{L}\p{M}\p{N}_.-]*)`)
)

func (b *Bot) registerArtifactInboxHandlers() {
	b.api.Handle("/artifacts", b.guardUnauthorizedDM(false, b.handleArtifactsCommand))
	b.api.Handle("/save", b.guardUnauthorizedDM(false, b.handleSaveCommand))
}

// respondsTo reports whether the bot takes part in this message's chat.
// Standby group traffic must never be stored.
func (b *Bot) respondsTo(msg *telebot.Message) bool {
	if msg == nil || msg.Chat == nil {
		return false
	}
	if msg.Chat.Type == telebot.ChatPrivate {
		return true
	}
	if b.groupManager == nil || b.api == nil || b.api.Me == nil {
		return false
	}
	return b.groupManager.ShouldRespond(msg.Chat.ID, msg, b.api.Me.Username)
}

// inboxLink is a URL found in a message, with the anchor text when it came
// from a Telegram text link.
type inboxLink struct {
	url   string
	title string
}

// messageLinks returns the distinct http(s) URLs of a message, including
// hidden text links, in order of appearance.
func messageLinks(msg *telebot.Message, text string) []inboxLink {
	var links []inboxLink
	seen := map[string]bool{}
	add := func(url, title string) {
		if url != "" && !seen[url] {
			seen[url] = true
			links = append(links, inboxLink{url: url, title: title})
		}
	}
	for _, raw := range inboxURLPattern.FindAllString(text, -1) {
		add(trimURLPunctuation(raw), "")
	}
	for _, entities := range []telebot.Entities{msg.Entities, msg.CaptionEntities} {
		for _, entity := range entities {
			if entity.Type == telebot.EntityTextLink && inboxURLPattern.MatchString(entity.URL) {
				add(entity.URL, msg.EntityText(entity))
			}
		}
	}
	return links
}

// trimURLPunctuation removes sentence punctuation after a URL. A closing
// bracket stays when the URL itself opened it.
func trimURLPunctuation(raw string) string {
	for raw != "" {
		trimmed := strings.TrimRight(raw, ".,;:!?'*»”’…")
		for _, pair := range []string{"()", "[]", "{}"} {
			if strings.HasSuffix(trimmed, pair[1:]) && strings.Count(trimmed, pair[1:]) > strings.Count(trimmed, pair[:1]) {
				trimmed = trimmed[:len(trimmed)-1]
			}
		}
		if trimmed == raw {
			break
		}
		raw = trimmed
	}
	return raw
}

// splitInboxText separates hashtags and prose. URLs are removed first, so a
// URL fragment is never read as a tag.
func splitInboxText(text string) (prose string, tags []string) {
	text = inboxURLPattern.ReplaceAllString(text, " ")
	for _, match := range inboxHashtagPattern.FindAllStringSubmatch(text, -1) {
		tags = append(tags, match[2])
	}
	text = inboxHashtagPattern.ReplaceAllString(text, " ")
	prose = strings.Join(strings.Fields(text), " ")
	if strings.Trim(prose, " .,;:!?-—()[]") == "" {
		prose = ""
	}
	return prose, tags
}

// autoFileLinks saves the URLs of an incoming message. Callers have already
// checked authorization and group activation. It costs a few local inserts,
// makes no network call, and a failure only reaches the log.
func (b *Bot) autoFileLinks(msg *telebot.Message) {
	if b.store == nil || msg == nil || msg.Chat == nil {
		return
	}
	text := msg.Text
	if text == "" {
		text = msg.Caption
	}
	links := messageLinks(msg, text)
	if len(links) == 0 {
		return
	}
	prose, tags := splitInboxText(text)
	for _, link := range links[:min(len(links), maxAutoFiledLinks)] {
		b.fileInboxArtifact(storage.InboxArtifact{
			ChatID: msg.Chat.ID, Kind: storage.InboxKindLink, URI: link.url,
			Title: link.title, Tags: tags, Note: prose,
		})
	}
}

// autoFileMedia saves a received photo, document, video or audio file, plus
// any links in its caption. savedPath is the local copy, if there is one.
func (b *Bot) autoFileMedia(msg *telebot.Message, savedPath string) {
	if b.store == nil || msg == nil || msg.Chat == nil {
		return
	}
	artifact := storage.InboxArtifact{ChatID: msg.Chat.ID, Kind: storage.InboxKindFile, Source: "telegram"}
	var file telebot.File
	switch {
	case msg.Photo != nil:
		artifact.Kind, file = storage.InboxKindImage, msg.Photo.File
	case msg.Document != nil:
		file, artifact.Title = msg.Document.File, msg.Document.FileName
		if strings.HasPrefix(strings.ToLower(msg.Document.MIME), "image/") {
			artifact.Kind = storage.InboxKindImage
		}
	case msg.Video != nil:
		file, artifact.Title = msg.Video.File, msg.Video.FileName
		artifact.Tags = []string{"video"}
	case msg.Audio != nil:
		file, artifact.Title = msg.Audio.File, msg.Audio.FileName
		artifact.Tags = []string{"audio"}
	default:
		return
	}

	prose, tags := splitInboxText(msg.Caption)
	artifact.Note = prose
	artifact.Tags = append(artifact.Tags, tags...)
	switch {
	case savedPath != "":
		// Only the workspace-relative form: host paths stay out of the inbox.
		artifact.URI = documentInboxDirName + "/" + filepath.Base(savedPath)
	case file.UniqueID != "":
		// The unique id is stable and, unlike file_id, cannot fetch the file.
		artifact.URI = storage.InboxTelegramURIPrefix + "file/" + file.UniqueID
	default:
		artifact.URI = fmt.Sprintf("%smessage/%d", storage.InboxTelegramURIPrefix, msg.ID)
	}
	b.fileInboxArtifact(artifact)

	// A video or animation caption goes through handleMessage, which files its
	// links again; the upsert makes that harmless.
	b.autoFileLinks(msg)
}

func (b *Bot) fileInboxArtifact(artifact storage.InboxArtifact) {
	if _, err := b.store.SaveInboxArtifact(artifact); err != nil {
		log.Printf("[artifacts] auto-file failed: chat=%d kind=%s err=%v", artifact.ChatID, artifact.Kind, err)
	}
}

// commandArguments returns everything after the command word. Unlike
// Message.Payload it keeps the lines after the first one.
func commandArguments(msg *telebot.Message) string {
	text := strings.TrimSpace(msg.Text)
	if !strings.HasPrefix(text, "/") {
		return strings.TrimSpace(msg.Payload)
	}
	if i := strings.IndexAny(text, " \t\r\n"); i >= 0 {
		return strings.TrimSpace(text[i:])
	}
	return ""
}

func (b *Bot) handleSaveCommand(c telebot.Context) error {
	return b.saveArtifactFromCommand(c, commandArguments(c.Message()))
}

func (b *Bot) handleArtifactsCommand(c telebot.Context) error {
	args := commandArguments(c.Message())
	verb, rest := args, ""
	if i := strings.IndexAny(args, " \t\r\n"); i >= 0 {
		verb, rest = args[:i], strings.TrimSpace(args[i:])
	}
	switch strings.ToLower(verb) {
	case "save":
		return b.saveArtifactFromCommand(c, rest)
	case "search":
		if rest == "" {
			return c.Send(artifactSearchUsage)
		}
		return b.sendArtifactSearch(c, rest)
	}
	return b.sendArtifactSearch(c, args)
}

func (b *Bot) saveArtifactFromCommand(c telebot.Context, args string) error {
	if b.store == nil {
		return c.Send("❌ Artifact inbox is not available")
	}
	msg := c.Message()
	links := messageLinks(msg, args)
	prose, tags := splitInboxText(args)
	if len(links) == 0 && prose == "" {
		return c.Send(artifactSaveUsage)
	}

	var items []storage.InboxArtifact
	for _, link := range links[:min(len(links), maxAutoFiledLinks)] {
		items = append(items, storage.InboxArtifact{
			ChatID: c.Chat().ID, Kind: storage.InboxKindLink, URI: link.url,
			Title: link.title, Tags: tags, Note: prose,
		})
	}
	if len(items) == 0 {
		items = append(items, storage.InboxArtifact{
			ChatID: c.Chat().ID, Kind: storage.InboxKindNote, Tags: tags, Note: prose,
		})
	}

	var sb strings.Builder
	for _, item := range items {
		saved, err := b.store.SaveInboxArtifact(item)
		if errors.Is(err, storage.ErrInvalidInboxArtifact) {
			sb.WriteString("❌ This link cannot be saved: it is not a valid http(s) URL or it is too long\n")
			continue
		}
		if err != nil {
			log.Printf("[artifacts] save failed: chat=%d err=%v", c.Chat().ID, err)
			sb.WriteString("❌ Failed to save\n")
			continue
		}
		sb.WriteString("✅ Saved " + formatInboxArtifact(saved) + "\n")
	}
	return c.Send(clipArtifactReply(sb.String()), telebot.NoPreview)
}

type artifactQuery struct {
	text, kind, source, tag string
}

// parseArtifactQuery splits filters from free text. The first tag is an exact
// filter; further tags become ordinary search words, which also match tags.
func parseArtifactQuery(input string) (artifactQuery, error) {
	var q artifactQuery
	var words []string
	addTag := func(tag string) {
		if q.tag == "" {
			q.tag = tag
		} else {
			words = append(words, tag)
		}
	}
	for _, field := range strings.Fields(input) {
		name, value, found := strings.Cut(field, ":")
		switch {
		case found && value != "" && strings.EqualFold(name, "kind"):
			q.kind = strings.ToLower(value)
			if !storage.IsInboxKind(q.kind) {
				return artifactQuery{}, fmt.Errorf("unknown kind")
			}
		case found && value != "" && strings.EqualFold(name, "source"):
			q.source = value
		case found && value != "" && strings.EqualFold(name, "tag"):
			addTag(strings.TrimPrefix(value, "#"))
		case len(field) > 1 && field[0] == '#':
			addTag(field[1:])
		default:
			words = append(words, field)
		}
	}
	q.text = strings.Join(words, " ")
	return q, nil
}

// sendArtifactSearch answers from the current chat only, for the admin too, so
// a group can never show what was saved in a private chat.
func (b *Bot) sendArtifactSearch(c telebot.Context, input string) error {
	if b.store == nil {
		return c.Send("❌ Artifact inbox is not available")
	}
	q, err := parseArtifactQuery(input)
	if err != nil {
		return c.Send("❌ Unknown kind. Use kind:link, kind:image, kind:file or kind:note")
	}
	items, err := b.store.SearchInboxArtifacts(c.Chat().ID, q.text, q.kind, q.source, q.tag, artifactListLimit)
	if err != nil {
		log.Printf("[artifacts] search failed: chat=%d err=%v", c.Chat().ID, err)
		return c.Send("❌ Failed to read artifacts")
	}
	if len(items) == 0 {
		if input == "" {
			return c.Send("🗂 No artifacts saved in this chat yet.\n" + artifactSaveUsage)
		}
		return c.Send("🔍 No artifacts match this search.")
	}

	heading := "🗂 Latest artifacts"
	if input != "" {
		heading = "🔍 Matching artifacts"
	}
	reply := heading
	for _, item := range items {
		reply += "\n\n" + formatInboxArtifact(item)
	}
	return c.Send(clipArtifactReply(reply), telebot.NoPreview)
}

func formatInboxArtifact(a storage.InboxArtifact) string {
	icon := map[string]string{
		storage.InboxKindLink: "🔗", storage.InboxKindImage: "🖼",
		storage.InboxKindFile: "📄", storage.InboxKindNote: "📝",
	}[a.Kind]
	title := a.Title
	if title == "" {
		title = a.Note
	}
	var lines []string
	if title != "" {
		lines = append(lines, title)
	}
	if a.URI != "" && !strings.HasPrefix(a.URI, storage.InboxTelegramURIPrefix) {
		lines = append(lines, clipRunes(a.URI, artifactURIMaxRunes))
	}
	if len(lines) == 0 {
		lines = append(lines, a.Kind)
	}
	meta := []string{a.Source}
	if len(a.Tags) > 0 {
		meta = append(meta, "tags: "+strings.Join(a.Tags, ", "))
	}
	if created, err := time.Parse(time.RFC3339Nano, a.CreatedAt); err == nil {
		meta = append(meta, created.Format("2006-01-02"))
	}
	lines = append(lines, strings.Join(meta, " · "))
	return fmt.Sprintf("[%d] %s %s", a.ID, icon, strings.Join(lines, "\n"))
}

func clipArtifactReply(text string) string {
	return clipRunes(strings.TrimSpace(text), artifactReplyMaxRunes)
}

func clipRunes(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return text
}
