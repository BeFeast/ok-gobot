package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// VoiceCallTool places outbound voice reminder calls via the voice-call-reminder HTTP API.
type VoiceCallTool struct {
	baseURL        string
	apiToken       string
	sourceBot      string
	telegramUserID int64
	httpClient     *http.Client
}

// NewVoiceCallTool constructs a native voice_call tool.
func NewVoiceCallTool(baseURL, apiToken, sourceBot string, telegramUserID int64) *VoiceCallTool {
	return &VoiceCallTool{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiToken:       strings.TrimSpace(apiToken),
		sourceBot:      strings.TrimSpace(sourceBot),
		telegramUserID: telegramUserID,
		httpClient:     &http.Client{Timeout: 20 * time.Second},
	}
}

func (t *VoiceCallTool) Name() string {
	return "voice_call"
}

func (t *VoiceCallTool) Description() string {
	return "Place an outbound phone call reminder using a cloned ElevenLabs voice via Twilio, with DTMF confirmation and automatic retries."
}

// GetSchema returns the JSON schema for structured tool calling.
func (t *VoiceCallTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"to": map[string]interface{}{
				"type":        "string",
				"description": "Target alias from allowlist (e.g. 'home', 'backup') or E.164 phone number",
			},
			"text": map[string]interface{}{
				"type":        "string",
				"description": "Spoken message text; include prompt to press 1 to confirm",
			},
			"cache_key": map[string]interface{}{
				"type":        "string",
				"description": "Optional stable cache key for recurring alarms to reuse synthesized audio",
			},
			"max_attempts": map[string]interface{}{
				"type":        "string",
				"description": "Optional maximum call attempts (integer, e.g. '4')",
			},
			"retry_interval_sec": map[string]interface{}{
				"type":        "string",
				"description": "Optional seconds between retry attempts (integer, e.g. '120')",
			},
			"confirm_digit": map[string]interface{}{
				"type":        "string",
				"description": "Optional DTMF digit required to confirm (default '1')",
			},
			"require_confirm": map[string]interface{}{
				"type":        "string",
				"description": "Set to 'false' to play message and hang up without waiting for DTMF confirmation (default 'true')",
			},
		},
		"required": []string{"to", "text"},
	}
}

// Execute supports positional fallback: voice_call <to> <text...>
func (t *VoiceCallTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("usage: voice_call <to> <text>")
	}
	return t.ExecuteJSON(ctx, map[string]string{
		"to":   args[0],
		"text": strings.Join(args[1:], " "),
	})
}

// ExecuteJSON invokes POST /api/v1/calls on the configured voice-call-reminder service.
func (t *VoiceCallTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	if t.baseURL == "" || t.apiToken == "" {
		return "", fmt.Errorf("voice_call is not configured (missing base_url or api_token)")
	}
	to := strings.TrimSpace(params["to"])
	text := strings.TrimSpace(params["text"])
	if to == "" || text == "" {
		return "", fmt.Errorf("both 'to' and 'text' are required")
	}

	payload := map[string]any{
		"telegram_user_id": t.telegramUserID,
		"source_bot":       t.sourceBot,
		"target":           to,
		"text":             text,
	}
	if ck := strings.TrimSpace(params["cache_key"]); ck != "" {
		payload["cache_key"] = ck
	}
	if ma := strings.TrimSpace(params["max_attempts"]); ma != "" {
		n, err := strconv.Atoi(ma)
		if err != nil || n <= 0 {
			return "", fmt.Errorf("invalid max_attempts %q", ma)
		}
		payload["max_attempts"] = n
	}
	if ri := strings.TrimSpace(params["retry_interval_sec"]); ri != "" {
		n, err := strconv.Atoi(ri)
		if err != nil || n <= 0 {
			return "", fmt.Errorf("invalid retry_interval_sec %q", ri)
		}
		payload["retry_interval_sec"] = n
	}
	if cd := strings.TrimSpace(params["confirm_digit"]); cd != "" {
		payload["confirm_digit"] = cd
	}
	if rc := strings.TrimSpace(params["require_confirm"]); rc != "" {
		b, err := strconv.ParseBool(rc)
		if err != nil {
			return "", fmt.Errorf("invalid require_confirm %q", rc)
		}
		payload["require_confirm"] = b
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal voice_call request: %w", err)
	}

	client := t.httpClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/api/v1/calls", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("create voice_call request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+t.apiToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("voice_call request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read voice_call response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("voice_call status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return strings.TrimSpace(string(respBody)), nil
}
