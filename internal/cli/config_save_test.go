package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/config"
)

func TestConfigSetPreservesExample(t *testing.T) {
	original, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := writeConfigFixture(t, original)
	executeConfigCommand(t, newConfigSetCommand(loadConfigFixture(t, path)), "ai.model", "example-model")
	want := bytes.Replace(original, []byte(`  model: "moonshotai/kimi-k2.5"`), []byte(`  model: "example-model"`), 1)
	assertConfigBytes(t, path, want)
}

func TestConfigSaveCallersPreserveSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OKGOBOT_AI_API_KEY", "example-env-ai")
	t.Setenv("OKGOBOT_TELEGRAM_TOKEN", "example-env-telegram")
	t.Setenv("OKGOBOT_VIDEO_SUMMARY_API_TOKEN", "example-env-summary")
	t.Setenv("OKGOBOT_YOUTUBE_KARAOKE_API_TOKEN", "example-env-karaoke")
	const original = `# Preserve both comments and permissions.
telegram:
  token: ""
ai:
  provider: "openrouter"
  api_key: "example-file-key"
  model: "example-model"
  default_thinking: low
  routing:
    routes:
      vision: example-vision
agents:
  - name: restricted
    soul_path: ~/restricted
    allowed_tools: [read, search]
    capabilities:
      filesystem_roots: [~/restricted]
      network_allowlist: [example.org]
      memory_write: false
      file_write_scope: workspace
      allow_internal_networks: false
runtime:
  cost_tiers:
    basic:
      model: example-basic
      base_url: https://provider.example
      max_tool_calls: 7
      max_duration: 2m
  roles:
    - name: helper
      default_tier: basic
      tiers:
        basic: {model: example-helper}
browser:
  enabled: true
stt:
  provider: whisper
worktree:
  enabled: true
evolution:
  enabled: true
obsidian:
  vault_dir: ~/vault
  read_only: true
video_summary:
  api_token: ""
  vault_notes: false
  handoff_chat: summaries
  summary_skill: example-summary
youtube_karaoke:
  api_token: ""
t3_pager:
  title_patterns: [example]
  token_file: ~/pager-token
gmail_triage:
  gog_binary: ~/bin/gog
future_section: {keep: true} # Unknown, but not disposable.
log_level: "info" # Keep this comment.
`
	path := writeConfigFixture(t, []byte(original))
	before := loadConfigFixture(t, path)
	if before.AI.APIKey != "example-env-ai" || before.Telegram.Token != "example-env-telegram" ||
		before.VideoSummary.APIToken != "example-env-summary" || before.YouTubeKaraoke.APIToken != "example-env-karaoke" {
		t.Fatal("fixture did not load all four environment overrides")
	}
	if len(before.Agents) != 1 || len(before.Agents[0].AllowedTools) != 2 || len(before.Agents[0].Capabilities.FilesystemRoots) != 1 ||
		before.Runtime.CostTiers["basic"].MaxToolCalls != 7 || len(before.Runtime.Roles) != 1 || before.Runtime.Roles[0].DefaultTier != "basic" ||
		!before.Obsidian.ReadOnly || before.VideoSummary.HandoffChat != "summaries" || len(before.T3Pager.TitlePatterns) != 1 {
		t.Fatal("fixture did not load the settings under test")
	}
	executeConfigCommand(t, newConfigSetCommand(before), "log_level", "debug")
	want := strings.Replace(original, `log_level: "info"`, `log_level: "debug"`, 1)
	assertConfigBytes(t, path, []byte(want))
	before.LogLevel = "debug"
	assertConfigUnchanged(t, path, before)

	if err := saveAnthropicLogin(before); err != nil {
		t.Fatal(err)
	}
	want = strings.Replace(want, `provider: "openrouter"`, `provider: "anthropic"`, 1)
	assertConfigBytes(t, path, []byte(want))
	before.AI.Provider = "anthropic"
	assertConfigUnchanged(t, path, before)

	legacy := strings.Replace(want, `api_key: "example-file-key"`, `api_key: "oauth:example-old-access"`, 1)
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyConfig := loadConfigFixture(t, path)
	if err := ai.SaveAnthropicOAuthCredentials("", &ai.AnthropicOAuthCredentials{AccessToken: "example-store-access"}); err != nil {
		t.Fatal(err)
	}
	executeConfigCommand(t, newAuthAnthropicLogoutCommand(legacyConfig))
	want = strings.Replace(want, `api_key: "example-file-key"`, `api_key: ""`, 1)
	assertConfigBytes(t, path, []byte(want))
	assertConfigUnchanged(t, path, before)
	store, err := ai.DefaultAnthropicOAuthStorePath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("credential store was not removed: %v", err)
	}
}

func TestAnthropicLoginOnlyClearsOnDiskLegacyKey(t *testing.T) {
	t.Setenv("OKGOBOT_AI_API_KEY", "example-env-key")
	for _, test := range []struct{ name, key, wantKey string }{
		{"absent", "", ""},
		{"non-OAuth", "    api_key: example-file-key\n", "    api_key: example-file-key\n"},
		{"legacy OAuth", "    api_key: 'oauth:example-legacy-key'\n", "    api_key: ''\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const original = "ai:\n    provider: openrouter  # Keep the layout.\n    model: example-model\n"
			path := writeConfigFixture(t, []byte(original+test.key))
			cfg := loadConfigFixture(t, path)
			if cfg.AI.APIKey != "example-env-key" {
				t.Fatal("fixture did not load the environment override")
			}
			if err := saveAnthropicLogin(cfg); err != nil {
				t.Fatal(err)
			}
			want := strings.Replace(original, "openrouter", "anthropic", 1) + test.wantKey
			assertConfigBytes(t, path, []byte(want))
		})
	}
}

func TestAnthropicLogoutDeletesStoreWithUneditableConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OKGOBOT_AI_API_KEY", "example-env-key")
	store, err := ai.DefaultAnthropicOAuthStorePath()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, file, contents, warning string }{
		{"last-good", "config.last-good.yaml", "ai: {api_key: KEY}\n", "last-good config snapshot"},
		{"JSON", "config.json", `{"ai":{"api_key":"KEY"}}`, "require a YAML file"},
		{"multi-document YAML", "config.yaml", "ai: {api_key: KEY}\n---\nextra: true\n", "exactly one YAML document"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, key := range []string{"example-file-key", "oauth:example-legacy-key"} {
				contents := []byte(strings.Replace(test.contents, "KEY", key, 1))
				path := filepath.Join(t.TempDir(), test.file)
				if err := os.WriteFile(path, contents, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := ai.SaveAnthropicOAuthCredentials(store, &ai.AnthropicOAuthCredentials{AccessToken: "example-store-access"}); err != nil {
					t.Fatal(err)
				}
				command := newAuthAnthropicLogoutCommand(loadConfigFixture(t, path))
				var stderr bytes.Buffer
				command.SetErr(&stderr)
				executeConfigCommand(t, command)
				if _, err := os.Stat(store); !os.IsNotExist(err) {
					t.Fatalf("credential store was not removed: %v", err)
				}
				assertConfigBytes(t, path, contents)
				if strings.HasPrefix(key, "oauth:") {
					if !strings.Contains(stderr.String(), "Warning:") || !strings.Contains(stderr.String(), test.warning) {
						t.Fatalf("expected a config warning, got %q", stderr.String())
					}
				} else if stderr.Len() != 0 {
					t.Fatalf("unexpected warning without a legacy OAuth key: %q", stderr.String())
				}
			}
		})
	}
}

func TestConfigSetRefusesLastGood(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	primary := config.DefaultConfigPath()
	if err := os.MkdirAll(filepath.Dir(primary), 0o700); err != nil {
		t.Fatal(err)
	}
	broken, snapshot := []byte("log_level: [\n"), []byte("log_level: info\n")
	if err := os.WriteFile(primary, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	lastGood := config.LastGoodPath(primary)
	if err := os.WriteFile(lastGood, snapshot, 0o600); err != nil {
		t.Fatal(err)
	}
	command := newConfigSetCommand(loadConfigFixture(t, lastGood))
	command.SetArgs([]string{"log_level", "debug"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "last-good config snapshot") {
		t.Fatalf("config set = %v, want a last-good error", err)
	}
	assertConfigBytes(t, lastGood, snapshot)
	assertConfigBytes(t, primary, broken)
}

func TestAnthropicCLIUsesStoredOAuthWithoutConfigKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OKGOBOT_AI_API_KEY", "")
	const accessToken = "example-stored-access"
	if err := ai.SaveAnthropicOAuthCredentials("", &ai.AnthropicOAuthCredentials{
		AccessToken: accessToken,
		ExpiresAt:   time.Now().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 5)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+accessToken {
			t.Error("Anthropic request did not use the stored OAuth credential")
		}
		select {
		case requests <- request.URL.Path:
		default:
			t.Error("unexpected extra Anthropic request")
		}
		if request.URL.Path == "/v1/messages" {
			http.Error(response, "stop before worker launch", http.StatusUnauthorized)
			return
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	path := writeConfigFixture(t, []byte("telegram: {token: example-bot}\nai:\n  model: \"\"\n  base_url: "+server.URL+"\nopenai: {api_key: example-legacy-key}\n"))
	before := loadConfigFixture(t, path)
	if err := saveAnthropicLogin(before); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfigFixture(t, path)
	if cfg.AI.Provider != "anthropic" || cfg.AI.APIKey != "" || cfg.AI.Model != "claude-sonnet-4-5-20250929" {
		t.Fatal("login did not select store-backed Anthropic")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if results := checkProvider(cfg); len(results) != 1 || !results[0].passed {
		t.Fatalf("doctor provider check failed: %+v", results)
	}
	executeConfigCommand(t, newModelsRefreshCommand(cfg))
	command := newBatchCommand(cfg)
	command.SetArgs([]string{"--worker", "test-no-worker", "example task"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "unknown worker type") {
		t.Fatalf("batch did not reach the provider: %v", err)
	}
	if len(requests) != 2 || <-requests != "/v1/models" || <-requests != "/v1/messages" {
		t.Fatal("expected a doctor probe and a batch request; models refresh should use the static catalog")
	}
}

func writeConfigFixture(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadConfigFixture(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func executeConfigCommand(t *testing.T, cmd *cobra.Command, args ...string) {
	t.Helper()
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

func assertConfigBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("unexpected written config:\n%s\nwant:\n%s", got, want)
	}
}

func assertConfigUnchanged(t *testing.T, path string, want *config.Config) {
	t.Helper()
	if got := loadConfigFixture(t, path); !reflect.DeepEqual(got, want) {
		t.Fatal("reloading the config changed settings outside the requested edits")
	}
}
