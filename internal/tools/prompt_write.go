package tools

import (
	"os"
	"path/filepath"
	"strings"
)

var promptFiles = [...]string{"SOUL.md", "IDENTITY.md", "USER.md", "AGENTS.md", "TOOLS.md", "MEMORY.md", "HEARTBEAT.md"}

func protectedPromptPath(base, path, resolvedBase, resolvedPath string) bool {
	for _, name := range promptFiles {
		if strings.EqualFold(path, filepath.Join(base, name)) || strings.EqualFold(resolvedPath, filepath.Join(resolvedBase, name)) {
			return true
		}
		if resolvesTo(filepath.Join(resolvedBase, name), resolvedPath) {
			return true
		}
	}
	if strings.EqualFold(filepath.Base(path), "SKILL.md") || strings.EqualFold(filepath.Base(resolvedPath), "SKILL.md") {
		return true
	}
	for _, name := range []string{"memory", "skills"} {
		if pathWithin(strings.ToLower(path), strings.ToLower(filepath.Join(base, name))) ||
			pathWithin(strings.ToLower(resolvedPath), strings.ToLower(filepath.Join(resolvedBase, name))) {
			return true
		}
		directory := filepath.Join(resolvedBase, name)
		if target, err := filepath.EvalSymlinks(directory); err == nil && pathWithin(resolvedPath, target) {
			return true
		}
		entries, _ := os.ReadDir(directory)
		for _, entry := range entries {
			if name == "memory" && entry.Type()&os.ModeSymlink != 0 && resolvesTo(filepath.Join(directory, entry.Name()), resolvedPath) {
				return true
			}
			if name == "skills" && entry.IsDir() && resolvesTo(filepath.Join(directory, entry.Name(), "SKILL.md"), resolvedPath) {
				return true
			}
		}
	}
	return false
}

func resolvesTo(path, resolvedPath string) bool {
	target, err := filepath.EvalSymlinks(path)
	return err == nil && strings.EqualFold(resolvedPath, target)
}

func promptWriteDenial(tool string) error {
	return &ToolDenial{ToolName: tool, Family: "filesystem", Reason: "cannot write prompt files or aliases after reading untrusted content",
		Remediation: "Edit the file directly or start a clean session without the untrusted source."}
}

func guardPromptWriteHandle(root *os.Root, rel string, file *os.File, tool string) error {
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	entry, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if !entry.Mode().IsRegular() || !os.SameFile(entry, opened) || !singleLink(opened) {
		return promptWriteDenial(tool)
	}
	return nil
}
