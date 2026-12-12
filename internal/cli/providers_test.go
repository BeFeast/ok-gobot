package cli

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ok-gobot/internal/config"
)

func TestProviderStatus_ActiveWithKey(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "openrouter",
			APIKey:   "sk-test",
		},
	}
	if got := providerStatus(cfg, "openrouter"); got != "ok" {
		t.Errorf("expected ok, got %s", got)
	}
}

func TestProviderStatus_ActiveNoKey(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "openai",
		},
	}
	if got := providerStatus(cfg, "openai"); got != "no-key" {
		t.Errorf("expected no-key, got %s", got)
	}
}

func TestProviderStatus_Inactive(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "openrouter",
			APIKey:   "sk-test",
		},
	}
	if got := providerStatus(cfg, "openai"); got != "-" {
		t.Errorf("expected -, got %s", got)
	}
}

func TestProviderStatus_DroidAlwaysReady(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "openrouter",
		},
	}
	if got := providerStatus(cfg, "droid"); got != "ready" {
		t.Errorf("expected ready, got %s", got)
	}
}

func TestProviderStatus_DroidActiveOk(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "droid",
		},
	}
	if got := providerStatus(cfg, "droid"); got != "ok" {
		t.Errorf("expected ok, got %s", got)
	}
}

func TestProviderStatus_CustomNoURL(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "custom",
			APIKey:   "key",
		},
	}
	if got := providerStatus(cfg, "custom"); got != "no-url" {
		t.Errorf("expected no-url, got %s", got)
	}
}

func TestProviderStatus_CustomOk(t *testing.T) {
	cfg := &config.Config{
		AI: config.AIConfig{
			Provider: "custom",
			APIKey:   "key",
			BaseURL:  "http://localhost:8080",
		},
	}
	if got := providerStatus(cfg, "custom"); got != "ok" {
		t.Errorf("expected ok, got %s", got)
	}
}

func TestStatusColorCode(t *testing.T) {
	tests := []struct {
		status string
		want   string
	}{
		{"ok", colorGreen},
		{"ready", colorGreen},
		{"no-key", colorRed},
		{"no-url", colorRed},
		{"error", colorRed},
		{"-", colorYellow},
	}
	for _, tt := range tests {
		if got := statusColorCode(tt.status); got != tt.want {
			t.Errorf("statusColorCode(%q) = %q, want %q", tt.status, got, tt.want)
		}
	}
}

func TestChatGPTProviderStatus(t *testing.T) {
	payload := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())
	token := "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
	validCache := fmt.Sprintf(`{"tokens":{"access_token":%q}}`, token)

	for _, tt := range []struct {
		name     string
		provider string
		apiKey   string
		cache    string
		location string
		want     string
	}{
		{name: "active OAuth", provider: "chatgpt", cache: validCache, want: "ok"},
		{name: "inactive OAuth", provider: "openai", cache: validCache, want: "ready"},
		{name: "default home", provider: "chatgpt", cache: validCache, location: "home", want: "ok"},
		{name: "configured Codex home", provider: "chatgpt", cache: validCache, location: "codex home", want: "ok"},
		{name: "explicit auth file", provider: "chatgpt", cache: validCache, location: "auth file", want: "ok"},
		{name: "missing cache", provider: "chatgpt", want: "no-key"},
		{name: "malformed cache", provider: "chatgpt", cache: `{`, want: "no-key"},
		{name: "missing token", provider: "chatgpt", cache: `{"tokens":{}}`, want: "no-key"},
		{name: "malformed token", provider: "chatgpt", cache: `{"tokens":{"access_token":"invalid"}}`, want: "no-key"},
		{name: "other provider's key", provider: "openai", apiKey: "test-key", want: "no-key"},
		{name: "active static token", provider: "chatgpt", apiKey: "test-key", want: "ok"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg config.Config
			cfg.AI.Provider = tt.provider
			cfg.AI.APIKey = tt.apiKey
			codexHome := t.TempDir()
			t.Setenv("CODEX_HOME", codexHome)
			authPath := filepath.Join(codexHome, "auth.json")

			switch tt.location {
			case "home":
				home := t.TempDir()
				t.Setenv("CODEX_HOME", "")
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				authPath = filepath.Join(home, ".codex", "auth.json")
			case "codex home":
				cfg.AI.ChatGPT.CodexHome = t.TempDir()
				authPath = filepath.Join(cfg.AI.ChatGPT.CodexHome, "auth.json")
			case "auth file":
				cfg.AI.ChatGPT.CodexHome = t.TempDir()
				authPath = filepath.Join(t.TempDir(), "custom-auth.json")
				cfg.AI.ChatGPT.AuthFile = authPath
			}
			if tt.cache != "" {
				if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(authPath, []byte(tt.cache), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if got := providerStatus(&cfg, "chatgpt"); got != tt.want {
				t.Errorf("providerStatus(chatgpt) = %q, want %q", got, tt.want)
			}
		})
	}
}
