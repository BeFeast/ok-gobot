package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

func inboxItems(t *testing.T, b *Bot, chatID int64) []storage.InboxArtifact {
	t.Helper()
	items, err := b.store.SearchInboxArtifacts(chatID, "", "", "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func inboxContext(chatID int64, text string) *fakeContext {
	c := dmContext(100, text)
	c.msg.Chat = &telebot.Chat{ID: chatID, Type: telebot.ChatPrivate}
	if chatID < 0 {
		c.msg.Chat.Type = telebot.ChatGroup
	}
	return c
}

func runArtifacts(t *testing.T, b *Bot, chatID int64, text string) string {
	t.Helper()
	c := inboxContext(chatID, text)
	handler := b.handleArtifactsCommand
	if strings.HasPrefix(text, "/save") {
		handler = b.handleSaveCommand
	}
	if err := b.guardUnauthorizedDM(false, handler)(c); err != nil {
		t.Fatal(err)
	}
	if len(c.sent) != 1 {
		t.Fatalf("%q sent %d replies: %q", text, len(c.sent), c.sent)
	}
	return c.sent[0]
}

func TestMessageLinks(t *testing.T) {
	msg := &telebot.Message{
		Text: "see (https://en.example.org/wiki/Go_(game)), https://example.com/a. again https://example.com/a; здесь",
		Entities: telebot.Entities{
			{Type: telebot.EntityTextLink, Offset: 0, Length: 3, URL: "https://hidden.example.com/x"},
			{Type: telebot.EntityTextLink, Offset: 0, Length: 3, URL: "tg://user?id=1"},
		},
	}
	want := []inboxLink{
		{url: "https://en.example.org/wiki/Go_(game)"},
		{url: "https://example.com/a"},
		{url: "https://hidden.example.com/x", title: "see"},
	}
	if got := messageLinks(msg, msg.Text); !slices.Equal(got, want) {
		t.Fatalf("messageLinks = %+v, want %+v", got, want)
	}
}

func TestSplitInboxText(t *testing.T) {
	prose, tags := splitInboxText("read later https://example.com/a#section #Go #второй C#")
	if prose != "read later C#" || !slices.Equal(tags, []string{"Go", "второй"}) {
		t.Fatalf("splitInboxText = %q, %v", prose, tags)
	}
}

func TestHandleMessageAutoFilesLinksAndStillAnswers(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, client := newChatPolicyTestBot(t, tg, "standby")

	if err := b.handleMessage(t.Context(), inboxContext(5150, "what is https://www.reddit.com/r/golang/1 about? #go")); err != nil {
		t.Fatal(err)
	}
	items := inboxItems(t, b, 5150)
	if len(items) != 1 || items[0].Source != "reddit.com" || items[0].Note != "what is about?" ||
		!slices.Equal(items[0].Tags, []string{"link", "reddit.com", "go"}) {
		t.Fatalf("auto-filed = %+v", items)
	}
	tg.waitForText(t, policyAnswer, 5*time.Second)
	waitForChatIdle(t, b, 5150, 5*time.Second)
	if !client.sawUserText("https://www.reddit.com/r/golang/1") {
		t.Fatal("the agent did not receive the message unchanged")
	}
}

// Filing must not take a bare media link away from the native workflow.
func TestHandleMessageAutoFilesBareVideoLinkWithoutChangingRouting(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, client := newChatPolicyTestBot(t, tg, "standby")

	c := inboxContext(5150, "https://youtu.be/abc123")
	if err := b.handleMessage(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if client.calls() != 0 {
		t.Fatal("a bare video link reached the agent")
	}
	if len(c.sent) == 0 {
		t.Fatal("the video workflow did not answer")
	}
	if items := inboxItems(t, b, 5150); len(items) != 1 || items[0].Source != "youtube.com" {
		t.Fatalf("auto-filed = %+v", items)
	}
}

func TestStandbyGroupTrafficIsNotFiled(t *testing.T) {
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
	if err := b.handleMessage(t.Context(), inboxContext(-77, "look https://example.com/a")); err != nil {
		t.Fatal(err)
	}
	if items := inboxItems(t, b, -77); len(items) != 0 {
		t.Fatalf("standby traffic was filed: %+v", items)
	}
}

func TestUnauthorizedUserCannotUseArtifactInbox(t *testing.T) {
	b, store, _ := newUnauthorizedDMTestBot(t)
	if err := b.handleMessage(t.Context(), inboxContext(7001, "https://example.com/a")); err != nil {
		t.Fatal(err)
	}
	for _, chatID := range []int64{7001, -77} {
		for _, text := range []string{"/artifacts", "/artifacts save https://example.com/a", "/save https://example.com/a"} {
			if reply := runArtifacts(t, b, chatID, text); !strings.Contains(reply, unauthorizedDMMessage) {
				t.Errorf("%q in chat %d = %q", text, chatID, reply)
			}
		}
	}
	assertTableCount(t, store, "artifact_inbox", 0)
}

func TestAutoFileMedia(t *testing.T) {
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
	chat := &telebot.Chat{ID: 1, Type: telebot.ChatPrivate}
	b.autoFileMedia(&telebot.Message{ID: 5, Chat: chat, Caption: "whiteboard #plan https://example.com/a", Photo: &telebot.Photo{File: telebot.File{UniqueID: "uniq"}}}, "")
	b.autoFileMedia(&telebot.Message{ID: 6, Chat: chat, Document: &telebot.Document{FileName: "report.pdf"}}, "/srv/soul/inbox/6-report.pdf")
	b.autoFileMedia(&telebot.Message{ID: 7, Chat: chat, Voice: &telebot.Voice{}}, "")

	items := inboxItems(t, b, 1)
	if len(items) != 3 {
		t.Fatalf("filed %d items: %+v", len(items), items)
	}
	file, link, image := items[0], items[1], items[2]
	if file.Kind != "file" || file.URI != "inbox/6-report.pdf" || file.Title != "report.pdf" || file.Source != "telegram" {
		t.Errorf("file = %+v", file)
	}
	if link.Kind != "link" || link.URI != "https://example.com/a" {
		t.Errorf("caption link = %+v", link)
	}
	if image.Kind != "image" || image.URI != "telegram:file/uniq" || image.Note != "whiteboard" || !slices.Contains(image.Tags, "plan") {
		t.Errorf("image = %+v", image)
	}
}

func TestPhotoAndDocumentHandlersFileArtifacts(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, _ := newChatPolicyTestBot(t, tg, "standby")

	photo := inboxContext(5150, "")
	photo.msg.Photo = &telebot.Photo{File: telebot.File{UniqueID: "photo", FileSize: maxMediaSize + 1}}
	if err := b.handlePhotoMessage(t.Context(), photo); err != nil {
		t.Fatal(err)
	}
	doc := inboxContext(5150, "")
	doc.msg.Document = &telebot.Document{FileName: "big.zip", File: telebot.File{UniqueID: "doc", FileSize: maxMediaSize + 1}}
	if err := b.handleDocumentMessage(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	tg.waitForText(t, policyAnswer, 5*time.Second)
	waitForChatIdle(t, b, 5150, 5*time.Second)

	items := inboxItems(t, b, 5150)
	if len(items) != 2 || items[0].URI != "telegram:file/doc" || items[1].URI != "telegram:file/photo" {
		t.Fatalf("filed = %+v", items)
	}
}

func TestArtifactsCommandSaveListSearch(t *testing.T) {
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")

	if reply := runArtifacts(t, b, 1, "/artifacts"); !strings.Contains(reply, "No artifacts") {
		t.Fatalf("empty list = %q", reply)
	}
	if reply := runArtifacts(t, b, 1, "/save https://www.reddit.com/r/golang/1 generics #go #reading"); !strings.Contains(reply, "✅ Saved") || !strings.Contains(reply, "tags: link, reddit.com, go, reading") {
		t.Fatalf("/save link = %q", reply)
	}
	if reply := runArtifacts(t, b, 1, "/artifacts save buy\nwalrus food #todo"); !strings.Contains(reply, "📝 buy walrus food") {
		t.Fatalf("/artifacts save note = %q", reply)
	}
	runArtifacts(t, b, 1, "/save https://github.com/example/tool")
	runArtifacts(t, b, 2, "/save https://example.com/other-chat")

	list := runArtifacts(t, b, 1, "/artifacts")
	tool, note, reddit := strings.Index(list, "github.com/example/tool"), strings.Index(list, "walrus"), strings.Index(list, "r/golang/1")
	if tool < 0 || note < tool || reddit < note {
		t.Fatalf("list is not newest first:\n%s", list)
	}
	if strings.Contains(list, "other-chat") {
		t.Fatalf("list leaks another chat:\n%s", list)
	}
	if today := time.Now().UTC().Format("2006-01"); !strings.Contains(list, today) || !strings.Contains(list, "🔗") {
		t.Fatalf("list lacks date or icon:\n%s", list)
	}

	for command, want := range map[string]string{
		"/artifacts search generics":            "r/golang/1",
		"/artifacts walrus":                     "walrus",
		"/artifacts source:reddit.com":          "r/golang/1",
		"/artifacts search kind:note":           "walrus",
		"/artifacts tag:todo":                   "walrus",
		"/artifacts #go #reading":               "r/golang/1",
		"/artifacts kind:link source:github":    "github.com/example/tool",
		"/artifacts search kind:image generics": "No artifacts match",
		"/artifacts search other-chat":          "No artifacts match",
		"/artifacts kind:movie":                 "Unknown kind",
		"/artifacts search":                     "Usage: /artifacts search",
		"/artifacts save":                       "Usage: /save",
		"/save #only":                           "Usage: /save",
	} {
		reply := runArtifacts(t, b, 1, command)
		if !strings.Contains(reply, want) {
			t.Errorf("%q = %q, want %q in it", command, reply, want)
		}
		if strings.Contains(reply, "\n\n") && strings.Count(reply, "\n\n") != 1 {
			t.Errorf("%q returned more than one item:\n%s", command, reply)
		}
	}
}

// Group members, the admin included, must not reach private items from a group.
func TestArtifactsCommandIsScopedToChat(t *testing.T) {
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
	b.authManager.config = config.AuthConfig{Mode: "allowlist", AdminID: 7}
	runArtifacts(t, b, 7, "/save https://example.com/private")
	for _, text := range []string{"/artifacts", "/artifacts private", "/artifacts source:example.com"} {
		if reply := runArtifacts(t, b, -77, text); !strings.Contains(reply, "No artifacts") {
			t.Errorf("%q in a group = %q", text, reply)
		}
	}
}

func TestArtifactListFitsTelegramMessage(t *testing.T) {
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
	for i := range 12 {
		runArtifacts(t, b, 1, "/save https://example.com/"+strings.Repeat("a", 1500+i)+" "+strings.Repeat("word ", 60))
	}
	list := runArtifacts(t, b, 1, "/artifacts")
	if len([]rune(list)) > 4096 {
		t.Fatalf("list has %d characters", len([]rune(list)))
	}
}
