// Package messages provides personality-owned text with built-in defaults.
package messages

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type Key string

const (
	VideoUsage       Key = "video_summary.usage"
	VideoUnavailable Key = "video_summary.unavailable"
	VideoConfigError Key = "video_summary.config_error"
	VideoStarted     Key = "video_summary.started"
	VideoQueued      Key = "video_summary.queued"
	VideoStartError  Key = "video_summary.start_error"
	VideoFailed      Key = "video_summary.failed"
	VideoReady       Key = "video_summary.ready"
	VideoReadyTitle  Key = "video_summary.ready_title"
	VideoUntitled    Key = "video_summary.untitled"
	VideoOpenJob     Key = "video_summary.open_job"

	ImageGenerated Key = "image_gen.generated"
	ImageRevised   Key = "image_gen.revised_prompt"
	ImageFailed    Key = "image_gen.delivery_failed"
	ImageDelivered Key = "image_gen.delivered"
)

var defaults = map[Key]string{
	VideoUsage:       "Usage: /video_summary <url> — any video URL Scribe can extract, not only YouTube.",
	VideoUnavailable: "Video summary runtime is not available.",
	VideoConfigError: "Video summary config error: {error}",
	VideoStarted:     "🎬 Video summary started. I’ll send the Scribe link when it’s ready.",
	VideoQueued:      "🎬 Video summary started — in queue: {queue_link}\nI’ll send the Scribe link when it’s ready.",
	VideoStartError:  "Failed to start video summary job: {error}",
	VideoFailed:      "Video summary failed\nJob: {job_id}\nStatus: {status}\nReason: {reason}",
	VideoReady:       "✅ {heading}",
	VideoReadyTitle:  "Video summary ready",
	VideoUntitled:    "Untitled video",
	VideoOpenJob:     "Open finished Scribe job",

	ImageGenerated: "🎨 Image generated!\n\nPrompt: {prompt}\nFile: {file}",
	ImageRevised:   "Revised prompt: {prompt}",
	ImageFailed:    "⚠️ Failed to deliver the image to the chat: {error}",
	ImageDelivered: "Delivered to the chat as a photo.",
}

var placeholder = regexp.MustCompile(`\{[a-z][a-z0-9_]*\}`)

// Catalog is immutable after loading. A nil or zero Catalog uses defaults.
type Catalog struct {
	overrides map[Key]string
}

// Load reads messages.yaml from a soul workspace. It returns any usable entries
// alongside a validation error. A missing or empty file is normal.
func Load(workspace string) (*Catalog, error) {
	if workspace == "" {
		return nil, nil
	}
	file, err := os.Open(filepath.Join(workspace, "messages.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	decoder := yaml.NewDecoder(file)
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("messages.yaml must contain a single YAML document")
	}
	root := doc.Content[0]
	if root.Tag == "!!null" {
		return nil, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("messages.yaml must contain a map of keys to strings")
	}

	catalog := &Catalog{overrides: make(map[Key]string)}
	seen := make(map[Key]bool)
	var issues []error
	for i := 0; i < len(root.Content); i += 2 {
		name, value := root.Content[i], root.Content[i+1]
		key := Key(name.Value)
		fallback, known := defaults[key]
		switch {
		case name.Kind != yaml.ScalarNode || name.Tag != "!!str" || !known:
			issues = append(issues, fmt.Errorf("unknown message key at line %d", name.Line))
		case seen[key]:
			delete(catalog.overrides, key)
			issues = append(issues, fmt.Errorf("duplicate message key %q", key))
		case value.Kind != yaml.ScalarNode || value.Tag != "!!str" || !validTemplate(value.Value, fallback):
			issues = append(issues, fmt.Errorf("invalid template for %q at line %d", key, value.Line))
		default:
			catalog.overrides[key] = value.Value
		}
		seen[key] = true
	}
	return catalog, errors.Join(issues...)
}

func validTemplate(template, fallback string) bool {
	if strings.TrimSpace(template) == "" || strings.ContainsAny(placeholder.ReplaceAllString(template, ""), "{}") {
		return false
	}
	expected := placeholder.FindAllString(fallback, -1)
	for _, token := range placeholder.FindAllString(template, -1) {
		if !strings.Contains(fallback, token) {
			return false
		}
	}
	for _, token := range expected {
		if !strings.Contains(template, token) {
			return false
		}
	}
	return true
}

// Render substitutes named values once and returns plain text. Callers that
// embed it in markup must escape the rendered text for that markup.
func (c *Catalog) Render(key Key, values map[string]string) string {
	template := defaults[key]
	if c != nil {
		if override, ok := c.overrides[key]; ok {
			template = override
		}
	}
	return placeholder.ReplaceAllStringFunc(template, func(token string) string {
		if value, ok := values[token[1:len(token)-1]]; ok {
			return value
		}
		return token
	})
}
