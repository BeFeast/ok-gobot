package bootstrap

import (
	_ "embed"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	harnessFile     = "HARNESS.md"
	maxHarnessBytes = 32 * 1024
)

//go:embed HARNESS.md
var defaultHarness string

var appendedSections = []string{"Verification", "Failure recovery", "Retry discipline"}

// ValidateHarnessDoc checks the complete proposed workspace document before use.
func ValidateHarnessDoc(doc string) error {
	_, err := parseHarness(doc)
	return err
}

func parseHarness(doc string) (map[string]string, error) {
	if len(doc) > maxHarnessBytes || !utf8.ValidString(doc) {
		return nil, fmt.Errorf("expected UTF-8 text of at most %d bytes", maxHarnessBytes)
	}
	sections := map[string]string{"Execution": "", "Output discipline": ""}
	for _, name := range appendedSections {
		sections[name] = ""
	}
	var current string
	var body strings.Builder
	for i, line := range strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n") {
		heading := strings.TrimSpace(line)
		if strings.HasPrefix(heading, "## ") {
			name := strings.TrimPrefix(heading, "## ")
			if _, ok := sections[name]; !ok {
				return nil, fmt.Errorf("unknown section at line %d", i+1)
			}
			if current != "" {
				sections[current] = strings.TrimSpace(body.String())
				body.Reset()
				if sections[current] == "" {
					return nil, fmt.Errorf("empty section %s", current)
				}
			}
			if sections[name] != "" {
				return nil, fmt.Errorf("duplicate section %s", name)
			}
			current = name
			continue
		}
		if current == "" && heading != "" {
			return nil, fmt.Errorf("unexpected preamble at line %d", i+1)
		}
		if strings.HasPrefix(heading, "#") {
			// These legacy labels are nested in the file but rendered at level two.
			switch current + "/" + heading {
			case "Execution/### Tool Usage Guidelines", "Execution/### Tool Call Style",
				"Output discipline/### Silent Replies", "Output discipline/### Reply Tags":
				line = heading[1:]
			default:
				return nil, fmt.Errorf("unexpected heading at line %d", i+1)
			}
		}
		body.WriteString(line + "\n")
	}
	if current != "" {
		sections[current] = strings.TrimSpace(body.String())
	}
	for name, text := range sections {
		if text == "" {
			return nil, fmt.Errorf("missing or empty section %s", name)
		}
	}
	return sections, nil
}

func loadHarness(dir string) string {
	f, err := os.Open(filepath.Join(dir, harnessFile))
	if err == nil {
		defer f.Close()
		var data []byte
		data, err = io.ReadAll(io.LimitReader(f, maxHarnessBytes+1))
		if err == nil {
			doc := string(data)
			if err = ValidateHarnessDoc(doc); err == nil {
				return doc
			}
		}
	}
	log.Printf("WARNING: %s unavailable or invalid (%v), using embedded default", harnessFile, err)
	return defaultHarness
}

// Personality snapshots carry the raw document in Files. Hand-built loaders
// may have no workspace at all.
func (l *Loader) promptHarness() map[string]string {
	if l != nil {
		if sections, err := parseHarness(l.Files[harnessFile]); err == nil {
			return sections
		}
	}
	sections, err := parseHarness(defaultHarness)
	if err != nil {
		panic(err)
	}
	return sections
}

// DefaultHarness returns the effective document when the workspace has no HARNESS.md.
func DefaultHarness() string { return defaultHarness }
