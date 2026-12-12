package browser

import (
	"bytes"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/dom"
)

func TestChromedpErrorfMirrorsDefaultForOperationalErrors(t *testing.T) {
	var logs bytes.Buffer
	restore := redirectLog(&logs)
	defer restore()

	chromedpErrorf("could not unmarshal event: %v", "bad frame")
	if got := logs.String(); !strings.Contains(got, "ERROR: could not unmarshal event") {
		t.Fatalf("operational chromedp error not logged at ERROR:\n%s", got)
	}
}

func TestChromedpErrorfDemotesBenignUnhandledNodeEvents(t *testing.T) {
	cases := []any{
		&dom.EventAdRelatedStateUpdated{},
		&dom.EventAdoptedStyleSheetsModified{},
	}
	for _, ev := range cases {
		ev := ev
		t.Run(fmt.Sprintf("%T", ev), func(t *testing.T) {
			var logs bytes.Buffer
			restore := redirectLog(&logs)
			defer restore()

			chromedpErrorf("unhandled node event %T", ev)
			got := logs.String()
			if strings.Contains(got, "ERROR:") {
				t.Fatalf("benign unhandled node event logged at ERROR:\n%s", got)
			}
			if !strings.Contains(got, "[browser.cdp] debug: unhandled node event") {
				t.Fatalf("benign unhandled node event not demoted:\n%s", got)
			}
		})
	}
}

func TestChromedpErrorfKeepsUnhandledNodeEventsAtError(t *testing.T) {
	var logs bytes.Buffer
	restore := redirectLog(&logs)
	defer restore()

	chromedpErrorf("unhandled node event %T", &dom.EventScrollableFlagUpdated{})
	got := logs.String()
	if !strings.Contains(got, "ERROR: unhandled node event") {
		t.Fatalf("unexpected unhandled node event not logged at ERROR:\n%s", got)
	}
}

func redirectLog(buf *bytes.Buffer) func() {
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	oldPrefix := log.Prefix()
	log.SetOutput(buf)
	log.SetFlags(0)
	log.SetPrefix("")
	return func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	}
}
