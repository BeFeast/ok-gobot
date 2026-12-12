package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ObsidianTool provides access to Obsidian vault
type ObsidianTool struct {
	VaultPath string

	// ReadOnly removes the write operation: the schema stops offering it and
	// WriteNote refuses. Vault writes then go through the service that owns
	// the vault.
	ReadOnly bool

	// index is the retrieval store backing the search operation. When nil,
	// search falls back to a term-decomposed filesystem scan.
	index VaultIndex
	// indexPrefix scopes index hits to the collection holding this vault.
	indexPrefix string
}

// NewObsidianTool creates a new Obsidian tool
func NewObsidianTool(vaultPath string) *ObsidianTool {
	vaultPath = strings.TrimSpace(vaultPath)
	if vaultPath != "" {
		vaultPath = filepath.Clean(vaultPath)
	}
	return &ObsidianTool{VaultPath: vaultPath}
}

func (o *ObsidianTool) Name() string {
	return "obsidian"
}

func (o *ObsidianTool) Description() string {
	if o.ReadOnly {
		return "Read, list and search Obsidian vault notes (read-only: this tool cannot write)"
	}
	return "Read, write, list and search Obsidian vault notes"
}

// operations lists the operations this tool accepts.
func (o *ObsidianTool) operations() []string {
	if o.ReadOnly {
		return []string{"read", "list", "search"}
	}
	return []string{"read", "write", "list", "search"}
}

// ErrObsidianReadOnly is returned for a write when the tool is read-only.
var ErrObsidianReadOnly = errors.New("obsidian tool is read-only: this bot does not write vault notes; hand the content to the configured capture channel instead")

func (o *ObsidianTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return o.ExecuteJSON(ctx, nil)
	}

	operation := strings.TrimSpace(args[0])
	params := map[string]string{"operation": operation}
	switch operation {
	case "read", "list", "search":
		field := "path"
		if operation == "search" {
			field = "term"
		}
		if len(args) > 2 {
			return "", fmt.Errorf("obsidian %s: pass '%s' as a single argument", operation, field)
		}
		if len(args) == 2 {
			params[field] = args[1]
		}
	case "write":
		if len(args) > 1 {
			params["path"] = args[1]
		}
		if len(args) > 2 {
			params["content"] = strings.Join(args[2:], " ")
		}
		_, err := o.ExecuteJSON(ctx, params)
		return "", err
	}
	return o.ExecuteJSON(ctx, params)
}

func (o *ObsidianTool) openVaultPath(relativePath string, create bool) (*os.Root, string, error) {
	if o == nil || strings.TrimSpace(o.VaultPath) == "" {
		return nil, "", fmt.Errorf("Obsidian vault directory is not configured")
	}
	return openWorkspacePath(context.Background(), o.Name(), o.VaultPath, relativePath, create)
}

// notePath adds the default extension before the resulting path is opened.
// Explicit extensions such as .yaml are kept.
func notePath(path string) string {
	path = filepath.Clean(path)
	if filepath.Ext(path) == "" {
		return path + ".md"
	}
	return path
}

// ReadNote reads a note from the vault
func (o *ObsidianTool) ReadNote(relativePath string) (string, error) {
	root, rel, err := o.openVaultPath(notePath(relativePath), false)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("note not found: %s", relativePath)
	}
	if err != nil {
		return "", err
	}
	defer root.Close()
	content, err := root.ReadFile(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("note not found: %s", relativePath)
		}
		return "", err
	}

	return string(content), nil
}

// WriteNote writes a note to the vault
func (o *ObsidianTool) WriteNote(relativePath string, content string) error {
	if o.ReadOnly {
		return ErrObsidianReadOnly
	}
	path := notePath(relativePath)
	if err := o.checkFixedLayout(relativePath); err != nil {
		return err
	}
	root, rel, err := o.openVaultPath(path, true)
	if err != nil {
		return err
	}
	defer root.Close()

	// Markdown notes receive creation frontmatter; explicit non-Markdown files
	// such as routing YAML are written byte-for-byte.
	if strings.EqualFold(filepath.Ext(path), ".md") && !strings.HasPrefix(content, "---") {
		frontmatter := fmt.Sprintf("---\ncreated: %s\n---\n\n",
			time.Now().Format("2006-01-02 15:04"))
		content = frontmatter + content
	}

	// Write through os.Root at the vault so a symlink cannot redirect the
	// directory creation or the write outside the vault.
	if err := writeRootFile(root, rel, []byte(content)); err != nil {
		return fmt.Errorf("failed to write note: %w", err)
	}
	return nil
}

// layoutContract marks a vault whose top-level folders are fixed by a
// placement contract. In such a vault a write must never invent a new
// top-level folder: the model tends to reuse folder names from older notes
// or chat history (e.g. a retired "AI/Resources/Topics" tree).
const layoutContract = "@Schema/layout.yaml"

// checkFixedLayout refuses a write that would create a new top-level folder
// in a vault that carries a layout contract. Vaults without the contract
// keep the permissive behavior.
func (o *ObsidianTool) checkFixedLayout(relativePath string) error {
	rel := strings.TrimLeft(filepath.ToSlash(filepath.Clean(relativePath)), "/")
	top, rest, nested := strings.Cut(rel, "/")
	if !nested || top == "" || rest == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(o.VaultPath, filepath.FromSlash(layoutContract))); err != nil {
		return nil
	}
	if info, err := os.Stat(filepath.Join(o.VaultPath, top)); err == nil && info.IsDir() {
		return nil
	}
	return fmt.Errorf("refusing to create top-level folder %q: this vault has a fixed layout (%s); "+
		"read that file and write under an existing top-level folder such as inbox/ or state/<domain>/", top, layoutContract)
}

// ListNotes lists notes in a directory
func (o *ObsidianTool) ListNotes(relativePath string) (string, error) {
	if strings.TrimSpace(relativePath) == "" {
		relativePath = "."
	}
	root, rel, err := o.openVaultPath(relativePath, false)
	if err != nil {
		return "", err
	}

	defer root.Close()

	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
	if err != nil {
		return "", err
	}

	var result strings.Builder
	if relativePath == "." {
		result.WriteString("Notes in vault root:\n\n")
	} else {
		fmt.Fprintf(&result, "Notes in %s:\n\n", relativePath)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			result.WriteString(fmt.Sprintf("📁 %s/\n", entry.Name()))
		} else if strings.HasSuffix(entry.Name(), ".md") {
			result.WriteString(fmt.Sprintf("📝 %s\n", strings.TrimSuffix(entry.Name(), ".md")))
		}
	}

	return result.String(), nil
}

// GetSchema exposes named arguments and their operation-specific requirements.
func (o *ObsidianTool) GetSchema() map[string]interface{} {
	pathDescription := "Vault-relative note path required for read. Optional directory path for list, where omission or '.' lists the vault root."
	if !o.ReadOnly {
		pathDescription = "Vault-relative note path required for read and write. Optional directory path for list, where omission or '.' lists the vault root."
	}
	properties := map[string]interface{}{
		"operation": map[string]interface{}{
			"type":        "string",
			"description": "Vault operation. Supply its arguments as separate fields.",
			"enum":        o.operations(),
		},
		"path": map[string]interface{}{
			"type":        "string",
			"description": pathDescription,
		},
		"term": map[string]interface{}{
			"type":        "string",
			"description": "Non-empty search query required for search. Pass the natural-language question as-is.",
		},
		"limit": map[string]interface{}{
			"type":        "integer",
			"description": "Optional maximum number of notes to return for search.",
			"minimum":     1,
			"default":     DefaultVaultSearchLimit,
		},
	}
	if !o.ReadOnly {
		properties["content"] = map[string]interface{}{
			"type":        "string",
			"description": "Non-empty full note content required for write.",
		}
	}
	return map[string]interface{}{
		"type":       "object",
		"properties": properties,
		"required":   []string{"operation"},
	}
}

// ExecuteJSON accepts named parameters directly, avoiding positional conversion.
func (o *ObsidianTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	op := strings.TrimSpace(firstNonEmpty(params["operation"], params["command"], params["action"]))
	if op == "write" && o.ReadOnly {
		return "", ErrObsidianReadOnly
	}
	operations := o.operations()
	if op == "" {
		return "", fmt.Errorf("obsidian: 'operation' is required; choose %s", strings.Join(operations, ", "))
	}
	if !slices.Contains(operations, op) {
		return "", fmt.Errorf("obsidian: unknown operation %q; choose %s", op, strings.Join(operations, ", "))
	}
	for _, name := range slices.Sorted(maps.Keys(params)) {
		switch name {
		case "operation", "command", "action", "path", "note", "file", "content", "text", "body", "term", "query", "search", "limit", "top_k", "topk":
		default:
			fields := "operation, path, term, limit"
			if !o.ReadOnly {
				fields += ", content"
			}
			return "", fmt.Errorf("obsidian %s: unknown argument %q; use %s", op, name, fields)
		}
	}

	path := firstNonEmpty(params["path"], params["note"], params["file"])
	if (op == "read" || op == "write") && path == "" {
		return "", fmt.Errorf("obsidian %s: 'path' is required; provide a vault-relative note path", op)
	}

	switch op {
	case "read":
		return o.ReadNote(path)
	case "write":
		content := firstNonEmpty(params["content"], params["text"], params["body"])
		if content == "" {
			return "", fmt.Errorf("obsidian write: 'content' is required; provide the full note text")
		}
		if err := o.WriteNote(path, content); err != nil {
			return "", err
		}
		return fmt.Sprintf("Note written: %s (%d bytes)", path, len(content)), nil
	case "list":
		return o.ListNotes(path)
	default: // search
		term := firstNonEmpty(params["term"], params["query"], params["search"], path)
		if term == "" {
			return "", fmt.Errorf("obsidian search: 'term' is required; provide a non-empty search query")
		}
		limit := DefaultVaultSearchLimit
		if raw := firstNonEmpty(params["limit"], params["top_k"], params["topk"]); raw != "" {
			n, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil || n < 1 {
				return "", fmt.Errorf("obsidian search: invalid 'limit' %q; provide a positive integer or omit it for the default of %d", raw, DefaultVaultSearchLimit)
			}
			limit = n
		}
		result, err := o.SearchNotes(ctx, term, limit)
		if err != nil {
			return "", err
		}
		return result.Format(), nil
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
