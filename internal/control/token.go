package control

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveToken returns the configured token or reads the token sidecar. Only
// server startup may create it; a client cannot accidentally rotate it.
func ResolveToken(configured, configPath string, create bool) (string, error) {
	if configured != "" {
		return configured, nil
	}
	if configPath == "" {
		return "", fmt.Errorf("cannot locate the control token without a config path")
	}
	dir := filepath.Dir(configPath)
	path := filepath.Join(dir, "control-token")
	token, err := readToken(path)
	if !create || !errors.Is(err, os.ErrNotExist) {
		return token, err
	}
	file, err := os.CreateTemp(dir, ".control-token-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(rand.Text() + "\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return readToken(path)
}

func readToken(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("control token sidecar must be a regular file with no group or other permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("control token sidecar is empty")
	}
	return token, nil
}
