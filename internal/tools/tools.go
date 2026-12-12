package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/browser"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/messages"
	"ok-gobot/internal/recommend"
	"ok-gobot/internal/shellcmd"
	"ok-gobot/internal/untrusted"
)

// ImageGenSettings carries the native image_gen defaults as one typed blob.
// It mirrors config.ImageGenConfig field-for-field (convert with a plain
// type conversion); importing config here would cycle through bootstrap.
type ImageGenSettings struct {
	Model   string
	Size    string
	Quality string
}

// Tool represents an executable tool
type Tool interface {
	Name() string
	Description() string
	Execute(ctx context.Context, args ...string) (string, error)
}

// ToolSchema defines the JSON Schema interface for tools that support it
type ToolSchema interface {
	Tool
	// GetSchema returns the JSON Schema for the tool's parameters
	GetSchema() map[string]interface{}
}

// EmergencyStopProvider reports whether dangerous tool families are disabled.
type EmergencyStopProvider interface {
	IsEmergencyStopEnabled() (bool, error)
}

type jsonExecutor interface {
	ExecuteJSON(ctx context.Context, params map[string]string) (string, error)
}

// ChatScoped is implemented by tools whose output is directed at the current
// chat and therefore need a per-chat binding at resolve time.
type ChatScoped interface {
	Tool
	// BindChat returns a copy of the tool bound to the given chat.
	BindChat(sender MediaSender, chatID int64) Tool
}

// AsChatScoped unwraps registry decorators until a ChatScoped tool is found.
func AsChatScoped(tool Tool) (ChatScoped, bool) {
	unwrapped := tool
	for {
		if cs, ok := unwrapped.(ChatScoped); ok {
			return cs, true
		}
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			return nil, false
		}
		unwrapped = wrapped.Unwrap()
	}
}

// OwnsTimeout reports whether the tool manages its own execution deadline
// (unwrapping registry decorators). Such tools are exempt from the generic
// per-tool timeout.
func OwnsTimeout(tool Tool) bool {
	unwrapped := tool
	for {
		if sb, ok := unwrapped.(interface{ OwnsTimeout() bool }); ok {
			return sb.OwnsTimeout()
		}
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			return false
		}
		unwrapped = wrapped.Unwrap()
	}
}

var dangerousToolFamilyNames = []string{"local", "exec", "ssh", "browser", "cron", "message"}

var dangerousToolFamiliesByTool = map[string]string{
	"local":           "local",
	"exec":            "exec",
	"host_task":       "exec",
	"ssh":             "ssh",
	"browser":         "browser",
	"browser_task":    "browser",
	"frontend_verify": "browser",
	"cron":            "cron",
	"message":         "message",
}

// DangerousToolFamilies returns the operator-controlled tool families covered by estop.
func DangerousToolFamilies() []string {
	out := make([]string, len(dangerousToolFamilyNames))
	copy(out, dangerousToolFamilyNames)
	return out
}

// DangerousToolFamily returns the dangerous family for a tool name, if any.
func DangerousToolFamily(toolName string) (string, bool) {
	family, ok := dangerousToolFamiliesByTool[toolName]
	return family, ok
}

// SSHTool executes commands on remote hosts via SSH
type SSHTool struct {
	Host     string
	User     string
	Password string // Optional, prefer key-based auth
	KeyPath  string // SSH key path
}

// NewSSHTool creates a new SSH tool from TOOLS.md configuration
func NewSSHTool(host, user string) *SSHTool {
	return &SSHTool{
		Host: host,
		User: user,
	}
}

func (s *SSHTool) Name() string {
	return "ssh"
}

func (s *SSHTool) Description() string {
	return fmt.Sprintf("Execute commands on %s@%s", s.User, s.Host)
}

func (s *SSHTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("no command specified")
	}
	if err := confirmUntrustedAction(ctx, s.Name(), fmt.Sprintf("run %q on %q", strings.Join(args, " "), s.User+"@"+s.Host)); err != nil {
		return "", err
	}

	cmdArgs := []string{
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=10",
	}

	if s.KeyPath != "" {
		cmdArgs = append(cmdArgs, "-i", s.KeyPath)
	}

	cmdArgs = append(cmdArgs, fmt.Sprintf("%s@%s", s.User, s.Host))
	cmdArgs = append(cmdArgs, args...)

	cmd := exec.CommandContext(ctx, "ssh", cmdArgs...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// LocalCommand executes local shell commands
type LocalCommand struct {
	WorkDir      string
	ApprovalFunc func(ctx context.Context, chatID int64, command string) (bool, error)
	boundChatID  int64
}

func (l *LocalCommand) Name() string {
	return "local"
}

func (l *LocalCommand) Description() string {
	return "Execute local shell commands"
}

func (l *LocalCommand) BindChat(_ MediaSender, chatID int64) Tool {
	bound := *l
	bound.boundChatID = chatID
	return &bound
}

func (l *LocalCommand) OwnsTimeout() bool { return true }

func (l *LocalCommand) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("no command specified")
	}

	command := strings.Join(args, " ")

	// Fail closed: a local shell command must never run unless an approval
	// policy has been explicitly wired by the runtime.
	if l.ApprovalFunc == nil {
		return "", fmt.Errorf("local command approval is not configured")
	}
	if needsUntrustedApproval(ctx) {
		if err := confirmUntrustedAction(ctx, l.Name(), fmt.Sprintf("run %q (working directory %q)", command, l.WorkDir)); err != nil {
			return "", err
		}
		return l.run(ctx, command, 60*time.Second)
	}

	approved, err := l.ApprovalFunc(ctx, l.boundChatID, command)
	if err != nil {
		return "", fmt.Errorf("approval check failed: %w", err)
	}
	if !approved {
		return "Command denied by user", nil
	}

	return l.run(ctx, command, 60*time.Second)
}

func (l *LocalCommand) run(ctx context.Context, command string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := shellcmd.New(ctx, "bash", "-c", command)

	if l.WorkDir != "" {
		cmd.Dir = l.WorkDir
	}

	output, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		return strings.TrimSuffix(string(output), "\n") + "\n[local] background process detached (output stopped)", nil
	}
	if ctx.Err() != nil {
		return string(output), fmt.Errorf("local command interrupted: %w", ctx.Err())
	}
	return string(output), err
}

// FileTool provides file operations
type FileTool struct {
	BasePath        string
	VersionSaveFunc func(root *os.Root, path string) error // optional hook: called before writing SKILL.md
}

func (f *FileTool) Name() string {
	return "file"
}

func (f *FileTool) Description() string {
	return "Read and write files"
}

func (f *FileTool) Read(path string) (string, error) {
	return f.read(context.Background(), path)
}

func (f *FileTool) read(ctx context.Context, path string) (string, error) {
	root, rel, err := openWorkspacePath(ctx, f.Name(), f.BasePath, path, false)
	if err != nil {
		return "", err
	}
	defer root.Close()
	content, err := root.ReadFile(rel)
	if err == nil && f.BasePath != "" {
		inbox, resolveErr := resolveExistingPrefix(filepath.Join(f.BasePath, "inbox"))
		if resolveErr == nil && pathWithin(filepath.Join(root.Name(), rel), inbox) {
			untrusted.Mark(ctx)
			return untrusted.Wrap("attachment file", string(content)), nil
		}
	}
	return string(content), err
}

func (f *FileTool) Write(path string, content string) error {
	return f.write(context.Background(), path, content)
}

func (f *FileTool) write(ctx context.Context, path, content string) error {
	root, rel, err := openWorkspaceWritePath(ctx, f.Name(), f.BasePath, path, true)
	if err != nil {
		return err
	}
	defer root.Close()

	if filepath.Base(path) == "SKILL.md" && f.VersionSaveFunc != nil {
		_ = f.VersionSaveFunc(root, rel)
	}
	if untrusted.Seen(ctx) {
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return err
		}
		file, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := guardPromptWriteHandle(root, rel, file, f.Name()); err != nil {
			return err
		}
		if _, err := file.WriteString(content); err != nil {
			return err
		}
		return file.Truncate(int64(len(content)))
	}
	return writeRootFile(root, rel, []byte(content))
}

// resolvePath resolves a path against the workspace root with traversal protection.
// Relative paths are joined with workspaceRoot. Absolute paths are validated to
// be within workspaceRoot. Symlinks are resolved to prevent sandbox escapes.
// Returns the cleaned absolute path, or an error if the path escapes the workspace.
func resolvePath(workspaceRoot, path string) (string, error) {
	var fullPath string
	if filepath.IsAbs(path) {
		fullPath = filepath.Clean(path)
	} else {
		if workspaceRoot == "" {
			return path, nil
		}
		fullPath = filepath.Join(workspaceRoot, path)
	}

	if workspaceRoot == "" {
		return fullPath, nil
	}

	cleanRoot := filepath.Clean(workspaceRoot)

	// First do the fast string-prefix check on cleaned (but not symlink-resolved) paths.
	rootWithSep := cleanRoot + string(os.PathSeparator)
	if fullPath != cleanRoot && !strings.HasPrefix(fullPath, rootWithSep) {
		return "", fmt.Errorf("path %q is outside allowed directory %q", path, workspaceRoot)
	}

	// Then resolve symlinks to catch symlink-based escapes: the longest
	// existing ancestor is resolved and the missing components appended, so
	// link/newdir/file is caught too. Any other resolution error fails closed.
	resolvedRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Root doesn't exist yet: nothing inside it can be a symlink.
			return fullPath, nil
		}
		return "", fmt.Errorf("cannot resolve allowed directory %q: %w", workspaceRoot, err)
	}

	resolvedPath, err := resolveExistingPrefix(fullPath)
	if err != nil {
		return "", fmt.Errorf("path %q cannot be resolved safely: %w", path, err)
	}

	if !pathWithin(resolvedPath, resolvedRoot) {
		return "", fmt.Errorf("path %q resolves outside allowed directory %q (symlink escape)", path, workspaceRoot)
	}

	return fullPath, nil
}

func (f *FileTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("usage: file <read|write> <path> [content]")
	}

	operation := args[0]
	path := args[1]

	switch operation {
	case "read":
		return f.read(ctx, path)
	case "write":
		if len(args) < 3 {
			return "", fmt.Errorf("content required for write")
		}
		return "", f.write(ctx, path, strings.Join(args[2:], " "))
	default:
		return "", fmt.Errorf("unknown operation: %s", operation)
	}
}

// Registry holds all available tools
type Registry struct {
	tools             map[string]Tool
	stopStateProvider EmergencyStopProvider
}

// NewRegistry creates a new tool registry
func NewRegistry() *Registry {
	return NewRegistryWithEmergencyStop(nil)
}

// NewRegistryWithEmergencyStop creates a registry that auto-guards dangerous tools.
func NewRegistryWithEmergencyStop(provider EmergencyStopProvider) *Registry {
	return &Registry{
		tools:             make(map[string]Tool),
		stopStateProvider: provider,
	}
}

// Register adds a tool to the registry
func (r *Registry) Register(tool Tool) {
	if r.stopStateProvider != nil {
		if _, ok := tool.(estopGuarded); !ok {
			if family, dangerous := DangerousToolFamily(tool.Name()); dangerous {
				tool = wrapToolWithEmergencyStop(tool, family, r.stopStateProvider)
			}
		}
	}
	r.tools[tool.Name()] = tool
}

// Get retrieves a tool by name
func (r *Registry) Get(name string) (Tool, bool) {
	tool, ok := r.tools[name]
	return tool, ok
}

// List returns all registered tools
func (r *Registry) List() []Tool {
	var list []Tool
	for _, tool := range r.tools {
		list = append(list, tool)
	}
	return list
}

// Child creates an empty registry that preserves the same runtime guard policy.
func (r *Registry) Child() *Registry {
	if r == nil {
		return NewRegistry()
	}
	return NewRegistryWithEmergencyStop(r.stopStateProvider)
}

// AsLocalCommand unwraps registry decorators until a LocalCommand is found.
func AsLocalCommand(tool Tool) (*LocalCommand, bool) {
	unwrapped := tool
	for {
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			break
		}
		unwrapped = wrapped.Unwrap()
	}

	localCmd, ok := unwrapped.(*LocalCommand)
	return localCmd, ok
}

// AsExecTool unwraps registry decorators until an ExecTool is found.
func AsExecTool(tool Tool) (*ExecTool, bool) {
	unwrapped := tool
	for {
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			break
		}
		unwrapped = wrapped.Unwrap()
	}

	execTool, ok := unwrapped.(*ExecTool)
	return execTool, ok
}

// AsFrontendVerifyTool unwraps registry decorators until a FrontendVerifyTool is found.
func AsFrontendVerifyTool(tool Tool) (*FrontendVerifyTool, bool) {
	unwrapped := tool
	for {
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			break
		}
		unwrapped = wrapped.Unwrap()
	}

	frontendVerify, ok := unwrapped.(*FrontendVerifyTool)
	return frontendVerify, ok
}

// ConfigureFrontendVerifyArtifactRoots updates the registered frontend_verify
// tool, if present, to write screenshots under configured artifact roots.
func ConfigureFrontendVerifyArtifactRoots(registry *Registry, roots []string) {
	if registry == nil {
		return
	}
	tool, ok := registry.Get("frontend_verify")
	if !ok {
		return
	}
	frontendVerify, ok := AsFrontendVerifyTool(tool)
	if !ok {
		return
	}
	frontendVerify.SetArtifactRoots(roots)
}

type estopGuarded interface {
	isEstopGuarded()
}

type emergencyStopGuard struct {
	tool     Tool
	family   string
	provider EmergencyStopProvider
}

func (g *emergencyStopGuard) isEstopGuarded() {}

func (g *emergencyStopGuard) Name() string {
	return g.tool.Name()
}

func (g *emergencyStopGuard) Description() string {
	return g.tool.Description()
}

func (g *emergencyStopGuard) Unwrap() Tool {
	return g.tool
}

func (g *emergencyStopGuard) Execute(ctx context.Context, args ...string) (string, error) {
	var allowed bool
	if len(args) > 0 {
		var state string
		if len(args) > 2 {
			state = args[2]
		}
		allowed = g.allowsCronOperation(args[0], state)
	}
	if err := g.check(allowed); err != nil {
		return "", err
	}
	return g.tool.Execute(ctx, args...)
}

func (g *emergencyStopGuard) allowsCronOperation(command, state string) bool {
	if _, ok := g.tool.(*CronTool); !ok {
		return false
	}
	switch command {
	case "list", "remove", "delete":
		return true
	case "toggle":
		enabled, err := parseToggleState(state)
		return err == nil && !enabled
	default:
		return false
	}
}

func (g *emergencyStopGuard) checkJSON(params map[string]string) error {
	command, state := cronJSONCommandAndState(params)
	return g.check(g.allowsCronOperation(command, state))
}

func (g *emergencyStopGuard) check(allowedDuringStop bool) error {
	enabled, err := g.provider.IsEmergencyStopEnabled()
	if err != nil {
		return fmt.Errorf("failed to read estop state: %w", err)
	}
	if enabled && !allowedDuringStop {
		return &ToolDenial{
			ToolName:    g.tool.Name(),
			Family:      g.family,
			Reason:      "estop active",
			Remediation: "Run `/estop off` or `ok-gobot estop off` to re-enable.",
		}
	}
	return nil
}

type emergencyStopGuardWithSchema struct {
	*emergencyStopGuard
	schema ToolSchema
}

func (g *emergencyStopGuardWithSchema) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

type emergencyStopGuardWithJSON struct {
	*emergencyStopGuard
	json jsonExecutor
}

func (g *emergencyStopGuardWithJSON) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	if err := g.checkJSON(params); err != nil {
		return "", err
	}
	return g.json.ExecuteJSON(ctx, params)
}

type emergencyStopGuardWithSchemaAndJSON struct {
	*emergencyStopGuard
	schema ToolSchema
	json   jsonExecutor
}

func (g *emergencyStopGuardWithSchemaAndJSON) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

func (g *emergencyStopGuardWithSchemaAndJSON) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	if err := g.checkJSON(params); err != nil {
		return "", err
	}
	return g.json.ExecuteJSON(ctx, params)
}

func wrapToolWithEmergencyStop(tool Tool, family string, provider EmergencyStopProvider) Tool {
	base := &emergencyStopGuard{
		tool:     tool,
		family:   family,
		provider: provider,
	}

	schema, hasSchema := tool.(ToolSchema)
	jsonExec, hasJSON := tool.(jsonExecutor)

	switch {
	case hasSchema && hasJSON:
		return &emergencyStopGuardWithSchemaAndJSON{
			emergencyStopGuard: base,
			schema:             schema,
			json:               jsonExec,
		}
	case hasSchema:
		return &emergencyStopGuardWithSchema{
			emergencyStopGuard: base,
			schema:             schema,
		}
	case hasJSON:
		return &emergencyStopGuardWithJSON{
			emergencyStopGuard: base,
			json:               jsonExec,
		}
	default:
		return base
	}
}

// ToolsConfig holds configuration for optional tools
type ToolsConfig struct {
	OpenAIAPIKey         string
	OpenAIBaseURL        string
	BraveAPIKey          string
	ExaAPIKey            string
	SearchEngine         string                   // "brave" or "exa"
	TTSProvider          string                   // "openai" or "edge"
	TTSVoice             string                   // Default TTS voice
	ChromePath           string                   // explicit path to Chrome/Chromium binary
	BrowserProfile       string                   // user data directory for browser profiles
	BrowserProfiles      *browser.AccountProfiles // remote CDP profiles keyed by account; nil = local Chrome
	ObsidianVaultDir     string                   // explicit Obsidian vault root; empty disables the tool
	ObsidianReadOnly     bool                     // obsidian tool without the write operation
	ArtifactRoots        []string
	CronScheduler        CronScheduler
	MessageSender        MessageSender
	Contacts             map[string]int64 // alias -> chatID for message tool allowlist
	CurrentChatID        int64
	MemoryManager        *memory.MemoryManager
	MemoryExtraPaths     []memory.ExtraPath          // Additional named markdown collections exposed to memory_get
	MemoryStore          *memory.MemoryStore         // shared sqlite-backed memory index
	MemoryEmbedder       memory.EmbeddingQueryClient // used by session_search to embed queries
	SessionMemoryEnabled bool                        // when true, session_search/session_get are registered
	SessionTranscriptsDB *sql.DB                     // sqlite DB providing access to session_messages_v2
	PatternStore         recommend.PatternStore
	EmergencyStop        EmergencyStopProvider
	AIClient             ai.Client                              // used by frontend_verify for LLM-based visual comparison
	SkillVersionSaveFunc func(root *os.Root, path string) error // optional: called before SKILL.md is written or patched
	Messages             *messages.Catalog
	ImageGen             ImageGenSettings // native image_gen defaults (model/size/quality)
}

// LoadFromConfig loads tools from TOOLS.md
func LoadFromConfig(basePath string) (*Registry, error) {
	return LoadFromConfigWithOptions(basePath, nil)
}

// LoadFromConfigWithOptions loads tools with additional configuration
func LoadFromConfigWithOptions(basePath string, cfg *ToolsConfig) (*Registry, error) {
	var provider EmergencyStopProvider
	if cfg != nil {
		provider = cfg.EmergencyStop
	}
	registry := NewRegistryWithEmergencyStop(provider)

	// Always register local command
	registry.Register(&LocalCommand{})

	// Register exec in the base registry. The runtime restricts it to
	// authorized workers and wires its audit sink and snapshotter, not approval.
	execHome, _ := os.UserHomeDir()
	registry.Register(NewExecTool(execHome))

	// Try to load TOOLS.md
	toolsPath := filepath.Join(basePath, "TOOLS.md")
	content, err := os.ReadFile(toolsPath)
	if err == nil {
		// Parse SSH hosts from TOOLS.md
		lines := strings.Split(string(content), "\n")
		inSSHTable := false
		for _, line := range lines {
			line = strings.TrimSpace(line)

			// Look for SSH section
			if strings.Contains(line, "## SSH") {
				inSSHTable = true
				continue
			}

			if inSSHTable && strings.HasPrefix(line, "|") && strings.Contains(line, "ssh") {
				// Parse table row: | Alias | Host | User | Notes |
				parts := strings.Split(line, "|")
				if len(parts) >= 4 {
					host := strings.TrimSpace(parts[2])
					user := strings.TrimSpace(parts[3])
					if host != "" && user != "" && host != "Host" {
						sshTool := NewSSHTool(host, user)
						registry.Register(sshTool)
					}
				}
			}

			// Exit SSH section on empty line or new header
			if inSSHTable && (line == "" || strings.HasPrefix(line, "## ")) {
				inSSHTable = false
			}
		}
	}

	// Register file tool with soul directory
	if basePath != "" {
		fileTool := &FileTool{BasePath: basePath}
		patchTool := NewPatchTool(basePath)
		if cfg != nil && cfg.SkillVersionSaveFunc != nil {
			fileTool.VersionSaveFunc = cfg.SkillVersionSaveFunc
			patchTool.VersionSaveFunc = cfg.SkillVersionSaveFunc
		}
		registry.Register(fileTool)
		registry.Register(patchTool)
		registry.Register(NewSearchFileTool(basePath))
	}

	// Register the Obsidian tool only when an explicit vault root exists.
	homeDir, _ := os.UserHomeDir()
	obsidianVault := ""
	if cfg != nil {
		obsidianVault = strings.TrimSpace(cfg.ObsidianVaultDir)
	}
	if strings.HasPrefix(obsidianVault, "~/") {
		obsidianVault = filepath.Join(homeDir, obsidianVault[2:])
	}
	if info, err := os.Stat(obsidianVault); err == nil && info.IsDir() {
		obsidianTool := NewObsidianTool(obsidianVault)
		obsidianTool.ReadOnly = cfg != nil && cfg.ObsidianReadOnly
		// Search the retrieval index the indexer already maintains rather than
		// re-walking the vault on every query. Scope hits to the collection
		// that holds this vault when one is configured.
		if cfg != nil && cfg.MemoryManager != nil {
			obsidianTool = obsidianTool.WithIndex(cfg.MemoryManager, vaultIndexPrefixFor(cfg.MemoryExtraPaths, obsidianVault))
		}
		registry.Register(obsidianTool)
	}

	// Register web fetch tool (no config needed)
	registry.Register(NewWebFetchTool())

	// Register browser tool (Chrome automation via CDP)
	browserProfile := filepath.Join(homeDir, ".ok-gobot", "chrome-profile")
	var chromePath string
	var browserProfiles *browser.AccountProfiles
	if cfg != nil {
		if cfg.BrowserProfile != "" {
			browserProfile = cfg.BrowserProfile
		}
		chromePath = cfg.ChromePath
		browserProfiles = cfg.BrowserProfiles
	}
	registry.Register(NewBrowserToolWithProfiles(browserProfile, chromePath, browserProfiles))

	// Register frontend verification tool (screenshot + LLM visual comparison for local dev servers).
	// Uses its own browser.Manager instance with the ephemeral profile so screenshots are isolated.
	var aiClientForVerify ai.Client
	if cfg != nil {
		aiClientForVerify = cfg.AIClient
	}
	frontendVerify := NewFrontendVerifyToolWithProfiles(browserProfile, chromePath, browserProfiles, aiClientForVerify)
	if cfg != nil {
		frontendVerify.SetArtifactRoots(cfg.ArtifactRoots)
	}
	registry.Register(frontendVerify)

	// Register optional tools based on config
	if cfg != nil {
		// Search tool. Explicit runtime options win; documented environment
		// variables make search available to Telegram and every other runtime
		// that builds the standard registry.
		braveAPIKey := strings.TrimSpace(cfg.BraveAPIKey)
		if braveAPIKey == "" {
			braveAPIKey = strings.TrimSpace(os.Getenv("BRAVE_API_KEY"))
		}
		exaAPIKey := strings.TrimSpace(cfg.ExaAPIKey)
		if exaAPIKey == "" {
			exaAPIKey = strings.TrimSpace(os.Getenv("EXA_API_KEY"))
		}
		searchEngine := strings.TrimSpace(cfg.SearchEngine)
		if searchEngine == "" {
			searchEngine = strings.TrimSpace(os.Getenv("OKGOBOT_SEARCH_ENGINE"))
		}
		if searchTool := NewSearchToolChain(braveAPIKey, exaAPIKey, searchEngine); searchTool != nil {
			registry.Register(searchTool)
		}

		// Image generation tool: prefer the AI backend's native capability
		// (ChatGPT subscription OAuth); fall back to the DALL-E API key path.
		if igc, ok := ai.AsImageGenerator(cfg.AIClient); ok {
			tool := NewNativeImageTool(igc, cfg.ImageGen.Model, cfg.ImageGen.Size, cfg.ImageGen.Quality)
			tool.messages = cfg.Messages
			registry.Register(tool)
		} else if cfg.OpenAIAPIKey != "" {
			tool := NewImageTool(cfg.OpenAIAPIKey, cfg.OpenAIBaseURL)
			tool.messages = cfg.Messages
			registry.Register(tool)
		}

		// TTS tool
		if cfg.OpenAIAPIKey != "" {
			ttsProvider := cfg.TTSProvider
			if ttsProvider == "" {
				ttsProvider = "openai"
			}
			ttsVoice := cfg.TTSVoice
			registry.Register(NewTTSTool(cfg.OpenAIAPIKey, cfg.OpenAIBaseURL, ttsProvider, ttsVoice))
		}

		// Cron tool
		if cfg.CronScheduler != nil {
			registry.Register(NewCronTool(cfg.CronScheduler, cfg.CurrentChatID))
		}

		// Message tool
		if cfg.MessageSender != nil {
			msgTool := NewMessageTool(cfg.MessageSender)
			for alias, chatID := range cfg.Contacts {
				msgTool.AddAllowedChat(chatID, alias)
			}
			registry.Register(msgTool)
		}

		// Memory tools
		if cfg.MemoryManager != nil {
			registry.Register(NewMemorySearchTool(cfg.MemoryManager))
			getTool := NewMemoryGetTool(basePath)
			if len(cfg.MemoryExtraPaths) > 0 {
				getTool = getTool.WithExtraPaths(cfg.MemoryExtraPaths)
			}
			registry.Register(getTool)
		}

		// Session memory tools (off by default; opt-in via cfg.SessionMemoryEnabled).
		if cfg.SessionMemoryEnabled {
			if cfg.MemoryStore != nil && cfg.MemoryEmbedder != nil {
				registry.Register(NewSessionSearchTool(cfg.MemoryEmbedder, cfg.MemoryStore, cfg.SessionTranscriptsDB))
			}
			if cfg.SessionTranscriptsDB != nil {
				registry.Register(NewSessionGetTool(cfg.SessionTranscriptsDB))
			}
		}

		// Role recommendation tool
		if cfg.PatternStore != nil {
			registry.Register(NewRecommendRolesTool(cfg.PatternStore))
		}
	}

	return registry, nil
}

// Execute runs a tool by name with given arguments
func (r *Registry) Execute(ctx context.Context, toolName string, args ...string) (string, error) {
	tool, ok := r.Get(toolName)
	if !ok {
		return "", fmt.Errorf("tool not found: %s", toolName)
	}

	return tool.Execute(ctx, args...)
}

// SafeExecute runs a tool with safety checks
func (r *Registry) SafeExecute(ctx context.Context, toolName string, requiresApproval bool, args ...string) (string, error) {
	// If tool requires approval, we'd check here
	// For now, just execute
	return r.Execute(ctx, toolName, args...)
}

// formatDuration formats a duration in a human-readable way
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%.0fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fh", d.Hours())
}

// ToOpenAITools converts a list of tools to OpenAI tool definitions
func ToOpenAITools(tools []Tool) []ai.ToolDefinition {
	definitions := make([]ai.ToolDefinition, 0, len(tools))

	for _, tool := range tools {
		// Check if tool provides custom schema
		var parameters json.RawMessage
		if schemaTool, ok := tool.(ToolSchema); ok {
			schema := schemaTool.GetSchema()
			parametersBytes, _ := json.Marshal(schema)
			parameters = parametersBytes
		} else {
			// Default schema: single "input" string parameter
			defaultSchema := map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"input": map[string]interface{}{
						"type":        "string",
						"description": "Input for the tool",
					},
				},
				"required": []string{"input"},
			}
			parametersBytes, _ := json.Marshal(defaultSchema)
			parameters = parametersBytes
		}

		definitions = append(definitions, ai.ToolDefinition{
			Type: "function",
			Function: ai.FunctionDefinition{
				Name:        tool.Name(),
				Description: tool.Description(),
				Parameters:  parameters,
			},
		})
	}

	return definitions
}

// GetSchema returns the JSON Schema for file tool parameters
func (f *FileTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "Operation: read or write",
				"enum":        []string{"read", "write"},
			},
			"path": map[string]interface{}{
				"type":        "string",
				"description": "File path (relative to base directory)",
			},
			"content": map[string]interface{}{
				"type":        "string",
				"description": "Content to write (for write command)",
			},
		},
		"required": []string{"command", "path"},
	}
}

// GetSchema returns the JSON Schema for local command parameters
func (l *LocalCommand) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"input": map[string]interface{}{
				"type":        "string",
				"description": "Shell command to execute",
			},
		},
		"required": []string{"input"},
	}
}

// GetSchema returns the JSON Schema for SSH tool parameters
func (s *SSHTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"input": map[string]interface{}{
				"type":        "string",
				"description": "Command to execute on remote host",
			},
		},
		"required": []string{"input"},
	}
}
