package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/browser"
	"ok-gobot/internal/config"
	"ok-gobot/internal/control"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/version"
)

// ANSI color codes
const (
	colorReset  = "\033[0m"
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorCyan   = "\033[36m"
)

type checkResult struct {
	name     string
	passed   bool
	required bool
	warning  bool // true = non-fatal issue (⚠️ instead of ❌)
	message  string
}

func newDoctorCommand(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run diagnostics to check system health",
		Long:  `Verify that all required dependencies and configurations are properly set up.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "🦞 ok-gobot diagnostics")
			fmt.Fprintln(out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			fmt.Fprintln(out)

			var hasFailures bool
			report := func(results ...checkResult) {
				for _, result := range results {
					printResult(out, result)
					if result.required && !result.passed && !result.warning {
						hasFailures = true
					}
				}
			}
			report(checkConfigFile(cfg))
			report(checkTelegramToken(cfg))
			report(checkProvider(cfg)...)
			report(checkStorage(cmd.Context(), cfg))
			report(checkSecuritySettings(cfg)...)
			report(checkPDFToText())
			report(checkWhisper())
			report(checkFFmpeg())
			report(checkBrowser(cmd.Context(), cfg, runRemoteBrowserCheck)...)
			report(checkReleaseProvenance(cmd.Context(), releaseProvenance))

			fmt.Fprintln(out)
			fmt.Fprintln(out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

			if hasFailures {
				fmt.Fprintf(out, "%s✗ Some required checks failed%s\n", colorRed, colorReset)
				return fmt.Errorf("diagnostics failed")
			}

			fmt.Fprintf(out, "%s✓ All required checks passed%s\n", colorGreen, colorReset)
			return nil
		},
	}
}

// checkReleaseProvenance reports whether the running binary is a published
// Release. It never fails doctor: an unpublished build or an unavailable
// lookup is a warning, so hotfix and offline installs keep a passing doctor
// while saying plainly what they are.
func checkReleaseProvenance(ctx context.Context, lookup func(context.Context) version.Provenance) checkResult {
	result := checkResult{name: "Release provenance"}
	if ctx == nil {
		ctx = context.Background()
	}
	p := lookup(ctx)
	switch p.Status {
	case version.ReleasePublished:
		result.passed = true
		result.message = p.Detail
	case version.ReleaseUnpublished:
		result.warning = true
		result.message = "NOT a published release: " + p.Detail
	default:
		result.warning = true
		result.message = "Not verified: " + p.Detail
	}
	return result
}

func printResult(out io.Writer, result checkResult) {
	var symbol, color, typeLabel string

	switch {
	case result.passed:
		symbol = "✓"
		color = colorGreen
	case result.warning:
		symbol = "⚠"
		color = colorYellow
	default:
		symbol = "✗"
		if result.required {
			color = colorRed
		} else {
			color = colorYellow
		}
	}

	if result.required {
		typeLabel = ""
	} else {
		typeLabel = fmt.Sprintf(" %s[optional]%s", colorCyan, colorReset)
	}

	fmt.Fprintf(out, "%s%s%s %s%s", color, symbol, colorReset, result.name, typeLabel)

	if result.message != "" {
		fmt.Fprintf(out, "\n  %s%s%s", color, result.message, colorReset)
	}

	fmt.Fprintln(out)
}

func checkConfigFile(cfg *config.Config) checkResult {
	result := checkResult{
		name:     "Config file exists",
		required: true,
	}

	if cfg.ConfigPath == "" {
		result.passed = false
		result.message = "No config file found. Run 'ok-gobot config init' to create one."
		return result
	}

	// Check if file exists
	if _, err := os.Stat(cfg.ConfigPath); os.IsNotExist(err) {
		result.passed = false
		result.message = fmt.Sprintf("Config file not found: %s", cfg.ConfigPath)
		return result
	}

	// Validate YAML
	data, err := os.ReadFile(cfg.ConfigPath)
	if err != nil {
		result.passed = false
		result.message = fmt.Sprintf("Failed to read config file: %v", err)
		return result
	}

	var yamlData map[string]interface{}
	if err := yaml.Unmarshal(data, &yamlData); err != nil {
		result.passed = false
		result.message = "Invalid YAML configuration: " + SafeConfigError(err)
		return result
	}

	result.passed = true
	result.message = fmt.Sprintf("Found: %s", cfg.ConfigPath)
	return result
}

func checkTelegramToken(cfg *config.Config) checkResult {
	result := checkResult{
		name:     "Telegram bot token",
		required: true,
	}

	if cfg.Telegram.Token == "" {
		result.passed = false
		result.message = "Not set. Get token from @BotFather and run: ok-gobot config set telegram.token <token>"
		return result
	}

	// Basic validation: Telegram tokens are typically in format 123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11
	if len(cfg.Telegram.Token) < 30 {
		result.passed = false
		result.message = "Token appears invalid (too short)"
		return result
	}

	result.passed = true
	result.message = "Set"
	return result
}

// checkProvider probes the configured AI provider, returning one or more
// checkResults that distinguish auth, endpoint, and model failures.
func checkProvider(cfg *config.Config) []checkResult {
	provider := cfg.AI.Provider
	if provider == "" {
		provider = "openrouter"
	}

	label := fmt.Sprintf("Provider %s", provider)

	// Build ProviderConfig from the app config.
	pcfg := ai.ProviderConfig{
		Name:               provider,
		APIKey:             cfg.AI.APIKey,
		BaseURL:            cfg.AI.BaseURL,
		Model:              cfg.AI.Model,
		ChatGPTAuthFile:    cfg.AI.ChatGPT.AuthFile,
		ChatGPTCodexHome:   cfg.AI.ChatGPT.CodexHome,
		ChatGPTCodexBinary: cfg.AI.ChatGPT.BinaryPath,
	}

	// Quick pre-check: API key must be set unless the provider owns its auth source.
	normalizedProvider := strings.ToLower(strings.TrimSpace(provider))
	if pcfg.APIKey == "" && normalizedProvider != "anthropic" && normalizedProvider != "droid" && normalizedProvider != "chatgpt" && normalizedProvider != "openai-codex" {
		return []checkResult{{
			name:     label,
			required: true,
			message:  "API key not set. Configure with `ok-gobot config set ai.api_key <key>`",
		}}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	droidCfg := ai.DroidConfig{
		BinaryPath: cfg.AI.Droid.BinaryPath,
	}
	probe := ai.ProbeProvider(ctx, pcfg, droidCfg)

	result := checkResult{name: label, required: true}
	switch probe.Status {
	case ai.ProbeOK:
		result.passed = true
		result.message = fmt.Sprintf("OK (model %s, latency %dms)", probe.Model, probe.Latency.Milliseconds())
	case ai.ProbeAuthFailed:
		result.message = "Authentication failed (check provider credentials)"
	case ai.ProbeEndpointUnreachable:
		if provider == "droid" {
			result.message = fmt.Sprintf("%s executable not found", probe.Backend)
		} else {
			result.message = fmt.Sprintf("Endpoint unreachable or invalid response (check base_url: %s)", doctorEndpoint(probe.BaseURL))
		}
	case ai.ProbeModelNotFound:
		result.warning = true
		result.message = fmt.Sprintf("Model %s not found", probe.Model)
	case ai.ProbeQuotaFailed:
		result.message = "Provider quota exhausted"
	case ai.ProbeRateLimited:
		result.message = "Provider rate limit reached"
	case ai.ProbeToolMissing:
		result.message = "Required provider tool is unavailable"
	case ai.ProbeSkipped:
		result.message = "Provider check skipped (configure base_url for custom providers)"
	default:
		result.message = "Provider check failed"
	}
	// Probe details and model lists can contain arbitrary provider responses.
	if !result.passed && probe.HTTPStatus != 0 {
		result.message += fmt.Sprintf(" (HTTP %d)", probe.HTTPStatus)
	}
	return []checkResult{result}
}

func checkStorage(ctx context.Context, cfg *config.Config) checkResult {
	result := checkResult{
		name:     "SQLite storage",
		required: true,
	}

	if cfg.StoragePath == "" {
		result.message = "Storage path not configured"
		return result
	}

	// storage_path may be a SQLite DSN (file: prefix, ?params); the bot passes
	// it to the driver unchanged, so check the file it names.
	dbPath := sqliteFilePath(cfg.StoragePath)

	// A fresh install has no database until the first start creates it.
	// Report that as a warning so the documented doctor-then-start flow works,
	// and leave the path untouched. Deploy gates set requireStorageEnv: there a
	// missing database means doctor is looking at a different path than the
	// running service, which must fail.
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		if os.Getenv(requireStorageEnv) == "1" {
			result.message = fmt.Sprintf("Database does not exist: %s", dbPath)
			return result
		}
		if dir := nearestExistingDir(filepath.Dir(dbPath)); dir == "" || syscall.Access(dir, accessWriteOK) != nil {
			result.message = fmt.Sprintf("Database does not exist and cannot be created (no writable parent directory): %s", dbPath)
			return result
		}
		result.warning = true
		result.message = fmt.Sprintf("Not created yet (the first start creates it): %s", dbPath)
		return result
	}

	store, err := storage.OpenReadOnly(dbPath)
	if err != nil {
		result.message = err.Error()
		return result
	}
	defer store.Close()

	// Ping opens a connection. Read the schema version as well to verify
	// that SQLite can read the database without depending on its schema age.
	var schemaVersion int
	if err := store.DB().QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion); err != nil {
		result.message = fmt.Sprintf("Could not read database: %v", err)
		return result
	}

	result.passed = true
	result.message = fmt.Sprintf("Readable: %s", dbPath)
	return result
}

// yamlLinePattern matches only the line prefix of a YAML diagnostic: a syntax
// error ("yaml: line N: ...") or the first entry of an unmarshal error list
// ("yaml: unmarshal errors:\n  line N: ..."). Text elsewhere in an error can
// come from the file, so it is never searched.
var yamlLinePattern = regexp.MustCompile(`yaml: (?:unmarshal errors:\n\s*)?line (\d+):`)

// SafeConfigError describes a configuration load or parse error without
// echoing values from the file: YAML and decoder errors can quote them, so
// only the error class and the line number are kept.
func SafeConfigError(err error) string {
	switch {
	case err == nil:
		return "no error"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "file not found"
	}
	text := err.Error()
	// Decoder errors name fields and values from the file; classify them
	// before looking for a YAML line number.
	if strings.Contains(text, "decoding") || strings.Contains(text, "cannot parse") {
		return "a field has the wrong type"
	}
	if m := yamlLinePattern.FindStringSubmatch(text); m != nil {
		return "YAML error at line " + m[1] + " (syntax, or a value of the wrong kind)"
	}
	return "unreadable or invalid (check readability, syntax and field types)"
}

// sqliteFilePath returns the filesystem path of a storage_path that may be
// written as a SQLite DSN.
func sqliteFilePath(path string) string {
	if rest, ok := strings.CutPrefix(path, "file:"); ok {
		// SQLite URI: drop query and fragment, an empty or localhost
		// authority, and decode %XX escapes the way SQLite does.
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		if after, ok := strings.CutPrefix(rest, "//"); ok {
			if i := strings.IndexByte(after, '/'); i >= 0 {
				rest = after[i:]
			} else {
				rest = ""
			}
		}
		if decoded, err := url.PathUnescape(rest); err == nil {
			rest = decoded
		}
		return rest
	}
	// Plain path: the driver strips ?params and uses the rest literally.
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	return path
}

// requireStorageEnv makes a missing database a failure instead of a warning.
// The production installer sets it; older binaries ignore it.
const requireStorageEnv = "OKGOBOT_DOCTOR_REQUIRE_STORAGE"

// accessWriteOK is W_OK for access(2).
const accessWriteOK = 0x2

// nearestExistingDir returns dir or its closest existing ancestor when that is
// a directory, and "" otherwise.
func nearestExistingDir(dir string) string {
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if info.IsDir() {
				return dir
			}
			return ""
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func doctorEndpoint(rawURL string) string {
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return "(invalid or unset URL)"
	}
	// Display the origin only. Credentials may occur in any other component.
	return (&url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host}).String()
}

func checkPDFToText() checkResult {
	result := checkResult{
		name:     "pdftotext binary",
		required: false,
	}

	path, err := exec.LookPath("pdftotext")
	if err != nil {
		result.passed = false
		result.message = "Not found. Install poppler-utils for PDF support."
		return result
	}

	result.passed = true
	result.message = fmt.Sprintf("Found: %s", path)
	return result
}

func checkWhisper() checkResult {
	result := checkResult{
		name:     "whisper binary",
		required: false,
	}

	path, err := exec.LookPath("whisper")
	if err != nil {
		result.passed = false
		result.message = "Not found. Install openai-whisper for audio transcription."
		return result
	}

	result.passed = true
	result.message = fmt.Sprintf("Found: %s", path)
	return result
}

func checkFFmpeg() checkResult {
	result := checkResult{
		name:     "ffmpeg binary",
		required: false,
	}

	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		result.passed = false
		result.message = "Not found. Install ffmpeg for media processing."
		return result
	}

	result.passed = true
	result.message = fmt.Sprintf("Found: %s", path)
	return result
}

func checkChrome() checkResult {
	result := checkResult{
		name:     "Chrome/Chromium browser",
		required: false,
	}

	// Common Chrome/Chromium locations
	chromePaths := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/usr/bin/google-chrome",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/snap/bin/chromium",
	}

	// Also check PATH
	if path, err := exec.LookPath("google-chrome"); err == nil {
		result.passed = true
		result.message = fmt.Sprintf("Found: %s", path)
		return result
	}

	if path, err := exec.LookPath("chromium"); err == nil {
		result.passed = true
		result.message = fmt.Sprintf("Found: %s", path)
		return result
	}

	if path, err := exec.LookPath("chromium-browser"); err == nil {
		result.passed = true
		result.message = fmt.Sprintf("Found: %s", path)
		return result
	}

	// Check known paths
	for _, chromePath := range chromePaths {
		if _, err := os.Stat(chromePath); err == nil {
			result.passed = true
			result.message = fmt.Sprintf("Found: %s", chromePath)
			return result
		}
	}

	result.passed = false
	result.message = "Not found. Install Chrome or Chromium for browser automation."
	return result
}

// checkBrowser reports one result per configured remote profile so a dead
// endpoint never hides a healthy one. Without remote endpoints it falls back
// to the local Chrome check.
func checkBrowser(ctx context.Context, cfg *config.Config, checkRemote remoteBrowserCheckFunc) []checkResult {
	profiles, err := configuredBrowserProfiles(cfg)
	if err != nil {
		return []checkResult{{name: "Remote browser CDP", required: true, message: "Invalid browser profiles (check names, accounts, debug_url, and default_profile)"}}
	}
	if !profiles.UsesRemoteCDP() {
		return []checkResult{checkChrome()}
	}

	all := profiles.All()
	results := make([]checkResult, 0, len(all))
	for _, profile := range all {
		name := "Remote browser CDP"
		if len(all) > 1 || profile.Name != browser.LegacyAccountProfileName {
			name = fmt.Sprintf("Remote browser CDP (%s)", profile.String())
		}
		result := checkResult{name: name, required: true}
		diagnostic, err := checkRemote(ctx, cfg, profile)
		endpoint := diagnostic.Endpoint
		if endpoint == "" {
			endpoint = profile.DebugURL
		}
		if err != nil {
			reason := "CDP check"
			var stageErr *browser.RemoteCheckError
			if errors.As(err, &stageErr) {
				reason = string(stageErr.Stage) + " stage"
			}
			result.message = fmt.Sprintf("Endpoint: %s\n  %s failed%s", doctorEndpoint(endpoint), reason, doctorBrowserError(err))
			results = append(results, result)
			continue
		}

		result.passed = true
		result.message = fmt.Sprintf("Endpoint: %s\n  discovery, WebSocket, target, evaluation and cleanup passed", doctorEndpoint(endpoint))
		results = append(results, result)
	}
	return results
}

func doctorBrowserError(err error) string {
	// Browser errors can include URLs with credentials and remote CDP payloads.
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ": timed out"
	case errors.Is(err, context.Canceled):
		return ": canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return ": connection refused"
	case errors.As(err, &dnsErr):
		return ": DNS lookup failed"
	default:
		return ""
	}
}

// checkSecuritySettings warns about risky auth, control, and API configurations.
func checkSecuritySettings(cfg *config.Config) []checkResult {
	var results []checkResult

	hasRemoteSurface := cfg.API.Enabled || cfg.Control.Enabled

	if err := cfg.Auth.Validate(); err != nil {
		results = append(results, checkResult{
			name:     "Auth mode",
			required: true,
			message:  err.Error(),
		})
	} else if cfg.Auth.Mode == "open" && hasRemoteSurface {
		results = append(results, checkResult{
			name:     "Auth mode with remote surfaces",
			required: true,
			warning:  true,
			message: "auth.mode is \"open\" while API or control server is enabled. " +
				"Any Telegram user can interact with the bot.\n" +
				"  Harden: set auth.mode to \"allowlist\" or \"pairing\" and configure auth.admin_id.",
		})
	} else if cfg.Auth.Mode == "open" {
		results = append(results, checkResult{
			name:     "Auth mode",
			required: true,
			warning:  true,
			message: "auth.mode is \"open\" -- any Telegram user can interact.\n" +
				"  Harden: set auth.mode to \"allowlist\" or \"pairing\".",
		})
	} else {
		results = append(results, checkResult{
			name:    "Auth mode",
			passed:  true,
			message: fmt.Sprintf("auth.mode is %q", cfg.Auth.Mode),
		})
	}

	// API server checks.
	if cfg.API.Enabled {
		if cfg.API.APIKey == "" {
			results = append(results, checkResult{
				name:     "API server authentication",
				required: true,
				warning:  true,
				message: "api.enabled is true but api.api_key is empty -- API is unauthenticated.\n" +
					"  Harden: set a strong api.api_key.",
			})
		} else {
			results = append(results, checkResult{
				name:    "API server authentication",
				passed:  true,
				message: "api.api_key is set",
			})
		}

		bindAddr := cfg.API.BindAddr
		if bindAddr == "" {
			bindAddr = "127.0.0.1" // matches documented default; treat as loopback
		}
		if bindAddr != "127.0.0.1" && bindAddr != "localhost" && bindAddr != "::1" {
			results = append(results, checkResult{
				name:     "API server bind address",
				required: true,
				warning:  true,
				message: fmt.Sprintf("api.bind_addr is %q -- API is reachable beyond loopback.\n"+
					"  Harden: set api.bind_addr to \"127.0.0.1\" unless a reverse proxy is in front.", cfg.API.BindAddr),
			})
		}
	}

	// Control server checks.
	if cfg.Control.Enabled {
		if _, err := control.ResolveToken(cfg.Control.Token, cfg.ConfigPath, false); err != nil {
			results = append(results, checkResult{
				name:     "Control server token",
				required: true,
				warning:  true,
				message:  "Control token unavailable; start the server to provision it or set control.token.",
			})
		} else {
			results = append(results, checkResult{
				name:    "Control server token",
				passed:  true,
				message: "Control token is available",
			})
		}

	}
	if cfg.Memory.MCP.Enabled {
		host := cfg.Memory.MCP.Host
		ip, _ := netip.ParseAddr(host)
		if host != "" && host != "localhost" && !ip.Unmap().IsLoopback() {
			results = append(results, checkResult{
				name:     "Memory MCP bind address",
				required: true,
				warning:  true,
				message:  "memory.mcp.host is not loopback; keep the MCP bearer token off untrusted networks.",
			})
		}
	}

	return results
}
