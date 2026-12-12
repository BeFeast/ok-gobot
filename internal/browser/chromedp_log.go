package browser

import (
	"log"

	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/chromedp"
)

// chromedpContextOpts applies logging policy for a new chromedp browser context.
func chromedpContextOpts() chromedp.ContextOption {
	return chromedp.WithErrorf(chromedpErrorf)
}

// chromedpBrowserErrorOpt applies the same policy when a browser is allocated explicitly.
func chromedpBrowserErrorOpt() chromedp.BrowserOption {
	return chromedp.WithBrowserErrorf(chromedpErrorf)
}

// chromedpErrorf mirrors chromedp's default error logger except known-benign CDP DOM
// events chromedp does not handle are demoted so journal ERROR greps stay actionable.
func chromedpErrorf(format string, args ...any) {
	if benignChromedpErrorf(format, args...) {
		log.Printf("[browser.cdp] debug: "+format, args...)
		return
	}
	log.Printf("ERROR: "+format, args...)
}

func benignChromedpErrorf(format string, args ...any) bool {
	// This format comes from chromedp/target.go. If it changes, keep logging
	// the event as an error until the new format has been checked.
	if format != "unhandled node event %T" || len(args) != 1 {
		return false
	}
	switch args[0].(type) {
	case *dom.EventAdRelatedStateUpdated, *dom.EventAdoptedStyleSheetsModified:
		return true
	default:
		return false
	}
}
