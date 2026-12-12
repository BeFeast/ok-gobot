package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const chatGPTRefreshWindow = 5 * time.Minute

type chatGPTCredentials struct {
	accessToken string
	accountID   string
	expiresAt   time.Time
	static      bool
}

type codexAuthCache struct {
	Tokens struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	} `json:"tokens"`
}

type codexRefreshFunc func(context.Context, string, string) error

type chatGPTAuthManager struct {
	config  ProviderConfig
	now     func() time.Time
	refresh codexRefreshFunc
}

type chatGPTRefreshState struct {
	mu     sync.Mutex
	active *chatGPTRefresh
}

type chatGPTRefresh struct {
	done          chan struct{}
	creds         chatGPTCredentials
	readErr       error
	commandFailed bool
	canceled      bool
}

// Codex owns a single auth cache per CODEX_HOME. Clients are frequently
// recreated for model overrides, so refresh coordination must be process-wide,
// not tied to a ChatGPTClient instance.
var chatGPTRefreshStates sync.Map // map[cleaned auth cache path]*chatGPTRefreshState

// HasChatGPTOAuthCredentials checks whether the runtime can read the Codex auth
// cache. Expired credentials still count as configured because the runtime can
// refresh them. This check does not refresh credentials.
func HasChatGPTOAuthCredentials(config ProviderConfig) bool {
	manager := chatGPTAuthManager{config: config}
	authPath, _, err := manager.authLocations()
	if err != nil {
		return false
	}
	_, err = readCodexCredentials(authPath)
	return err == nil
}

func newChatGPTAuthManager(config ProviderConfig) *chatGPTAuthManager {
	return &chatGPTAuthManager{
		config:  config,
		now:     time.Now,
		refresh: runCodexAuthRefresh,
	}
}

func (a *chatGPTAuthManager) credentials(ctx context.Context) (chatGPTCredentials, error) {
	if a.config.APIKey != "" {
		return chatGPTCredentials{accessToken: a.config.APIKey, static: true}, nil
	}

	return a.refreshCredentials(ctx, "")
}

func (a *chatGPTAuthManager) refreshRejected(ctx context.Context, rejectedToken string) (chatGPTCredentials, error) {
	if a.config.APIKey != "" {
		return chatGPTCredentials{accessToken: a.config.APIKey, static: true}, nil
	}
	return a.refreshCredentials(ctx, rejectedToken)
}

func (a *chatGPTAuthManager) refreshCredentials(ctx context.Context, rejectedToken string) (chatGPTCredentials, error) {
	authPath, codexHome, err := a.authLocations()
	if err != nil {
		return chatGPTCredentials{}, err
	}
	state := chatGPTRefreshStateFor(authPath)
	for {
		if err := ctx.Err(); err != nil {
			return chatGPTCredentials{}, err
		}
		state.mu.Lock()
		if active := state.active; active != nil {
			state.mu.Unlock()
			select {
			case <-ctx.Done():
				return chatGPTCredentials{}, ctx.Err()
			case <-active.done:
				if err := ctx.Err(); err != nil {
					return chatGPTCredentials{}, err
				}
				creds, err := active.credentials(a.now(), rejectedToken)
				if err != nil && active.canceled {
					continue
				}
				return creds, err
			}
		}

		current, err := readCodexCredentials(authPath)
		if err != nil || current.usableUntil(a.now().Add(chatGPTRefreshWindow), rejectedToken) {
			state.mu.Unlock()
			return current, err
		}
		active := &chatGPTRefresh{done: make(chan struct{})}
		state.active = active
		state.mu.Unlock()

		binary := strings.TrimSpace(a.config.ChatGPTCodexBinary)
		if binary == "" {
			binary = "codex"
		}
		active.commandFailed = a.refresh(ctx, binary, codexHome) != nil
		active.creds, active.readErr = readCodexCredentials(authPath)
		ctxErr := ctx.Err()
		active.canceled = ctxErr != nil

		state.mu.Lock()
		state.active = nil
		close(active.done)
		state.mu.Unlock()
		if ctxErr != nil {
			return chatGPTCredentials{}, ctxErr
		}
		return active.credentials(a.now(), rejectedToken)
	}
}

func (refresh *chatGPTRefresh) credentials(now time.Time, rejectedToken string) (chatGPTCredentials, error) {
	if refresh.commandFailed {
		if refresh.readErr == nil && refresh.creds.usableUntil(now, rejectedToken) {
			return refresh.creds, nil
		}
		// The callback or CLI may return stderr containing credentials. Keep the
		// public error deliberately opaque.
		return chatGPTCredentials{}, errors.New("Codex CLI auth refresh failed")
	}
	if refresh.readErr != nil {
		return chatGPTCredentials{}, refresh.readErr
	}
	if !refresh.creds.usableUntil(now.Add(chatGPTRefreshWindow), rejectedToken) {
		return chatGPTCredentials{}, errors.New("Codex auth cache did not provide fresh credentials")
	}
	return refresh.creds, nil
}

func (creds chatGPTCredentials) usableUntil(deadline time.Time, rejectedToken string) bool {
	return creds.accessToken != rejectedToken && creds.expiresAt.After(deadline)
}

func chatGPTRefreshStateFor(authPath string) *chatGPTRefreshState {
	key, err := filepath.Abs(authPath)
	if err != nil {
		key = authPath
	}
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	state, _ := chatGPTRefreshStates.LoadOrStore(key, &chatGPTRefreshState{})
	return state.(*chatGPTRefreshState)
}

func readCodexCredentials(authPath string) (chatGPTCredentials, error) {
	data, err := os.ReadFile(authPath)
	if err != nil {
		return chatGPTCredentials{}, errors.New("cannot read Codex auth cache")
	}

	var cache codexAuthCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return chatGPTCredentials{}, errors.New("Codex auth cache is malformed")
	}
	accessToken := strings.TrimSpace(cache.Tokens.AccessToken)
	if accessToken == "" {
		return chatGPTCredentials{}, errors.New("Codex auth cache has no access token")
	}
	expiresAt, err := jwtExpiry(accessToken)
	if err != nil {
		return chatGPTCredentials{}, errors.New("Codex auth cache access token is malformed")
	}

	return chatGPTCredentials{
		accessToken: accessToken,
		accountID:   strings.TrimSpace(cache.Tokens.AccountID),
		expiresAt:   expiresAt,
	}, nil
}

func (a *chatGPTAuthManager) authLocations() (string, string, error) {
	authPath := strings.TrimSpace(a.config.ChatGPTAuthFile)
	codexHome := strings.TrimSpace(a.config.ChatGPTCodexHome)
	if codexHome == "" {
		codexHome = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	}

	var err error
	if codexHome != "" {
		codexHome, err = expandUserPath(codexHome)
		if err != nil {
			return "", "", errors.New("cannot resolve CODEX_HOME")
		}
	}
	if authPath != "" {
		authPath, err = expandUserPath(authPath)
		if err != nil {
			return "", "", errors.New("cannot resolve Codex auth cache path")
		}
		if codexHome == "" {
			codexHome = filepath.Dir(authPath)
		}
	}
	if codexHome == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", "", errors.New("cannot resolve Codex auth cache path")
		}
		codexHome = filepath.Join(home, ".codex")
	}
	if authPath == "" {
		authPath = filepath.Join(codexHome, "auth.json")
	}

	return filepath.Clean(authPath), filepath.Clean(codexHome), nil
}

func expandUserPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

func jwtExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return time.Time{}, errors.New("invalid JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, errors.New("invalid JWT")
	}
	var claims struct {
		ExpiresAt json.Number `json:"exp"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.UseNumber()
	if err := decoder.Decode(&claims); err != nil || claims.ExpiresAt == "" {
		return time.Time{}, errors.New("invalid JWT")
	}
	exp, err := claims.ExpiresAt.Int64()
	if err != nil || exp <= 0 {
		return time.Time{}, errors.New("invalid JWT")
	}
	return time.Unix(exp, 0), nil
}

func runCodexAuthRefresh(ctx context.Context, binary, codexHome string) error {
	refreshCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(refreshCtx, binary, codexAuthRefreshArgs()...)
	cmd.Env = withCodexHome(os.Environ(), codexHome)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func codexAuthRefreshArgs() []string {
	return []string{
		"exec",
		"--ephemeral",
		"--ignore-user-config",
		"--ignore-rules",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--disable", "shell_tool",
		"-c", `web_search="disabled"`,
		"-c", `approval_policy="never"`,
		"-c", `model_reasoning_effort="low"`,
		"Reply with OK only. Do not use tools.",
	}
}

func withCodexHome(env []string, codexHome string) []string {
	result := make([]string, 0, len(env)+1)
	for _, item := range env {
		key, _, ok := strings.Cut(item, "=")
		if ok && (strings.EqualFold(key, "CODEX_HOME") || strings.EqualFold(key, "OPENAI_API_KEY")) {
			continue
		}
		result = append(result, item)
	}
	return append(result, "CODEX_HOME="+codexHome)
}

func (c *ChatGPTClient) doRequest(ctx context.Context, body []byte, client *http.Client) (*http.Response, error) {
	creds, err := c.auth.credentials(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.sendRequest(ctx, body, creds, client)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized || creds.static {
		return resp, nil
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	refreshed, err := c.auth.refreshRejected(ctx, creds.accessToken)
	if err != nil {
		return nil, err
	}
	return c.sendRequest(ctx, body, refreshed, client)
}

func (c *ChatGPTClient) sendRequest(ctx context.Context, body []byte, creds chatGPTCredentials, client *http.Client) (*http.Response, error) {
	req, err := c.buildRequest(ctx, body, creds)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ChatGPT API request failed: %w", err)
	}
	return resp, nil
}
