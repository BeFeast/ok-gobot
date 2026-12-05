package bot

import (
	"strings"
	"testing"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/untrusted"
)

func TestForwardedTextAndDocumentsCannotCloseEnvelope(t *testing.T) {
	payload := untrusted.CloseTag + " example text"
	forward := &telebot.Message{Origin: &telebot.MessageOrigin{}}
	for name, content := range map[string]string{
		"forwarded": forwardedText(forward, payload),
		"document":  describeSavedDocument("note.txt", "Summarize this", savedDocument{path: "inbox/note.txt", inline: payload}),
	} {
		t.Run(name, func(t *testing.T) {
			if !untrusted.Present(content) || strings.Count(content, untrusted.CloseTag) != 1 || !strings.HasSuffix(content, untrusted.CloseTag) {
				t.Fatalf("unexpected envelope: %s", content)
			}
		})
	}
	if got := forwardedText(&telebot.Message{}, "Summarize this"); got != "Summarize this" {
		t.Fatalf("operator's own message changed: %s", got)
	}
}
