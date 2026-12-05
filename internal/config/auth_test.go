package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateOpenAuthRequiresOptIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("telegram: {token: test-token}\nai: {provider: chatgpt}\nauth: {mode: open}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Auth.Validate(); err == nil || !strings.Contains(err.Error(), "auth.allow_open") {
		t.Fatalf("Auth.Validate() = %v, want error naming auth.allow_open", err)
	}
	// The general config check accepts the mode; only the startup gate refuses.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Config.Validate() rejected a known auth mode: %v", err)
	}
	cfg.Auth.AllowOpen = true
	if err := cfg.Auth.Validate(); err != nil {
		t.Fatalf("explicit opt-in rejected: %v", err)
	}
	if err := cfg.Save(Edit{Key: "auth.allow_open", Value: true}); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadFrom(cfg.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Auth.Mode != "open" || !loaded.Auth.AllowOpen {
		t.Fatalf("explicit opt-in did not survive save/load: %+v", loaded.Auth)
	}
}

func TestValidateModeRejectsUnknownModes(t *testing.T) {
	for _, mode := range []string{"", "Allowlist", "allowlist ", "everyone"} {
		if err := (AuthConfig{Mode: mode}).ValidateMode(); err == nil {
			t.Errorf("ValidateMode(%q) accepted an unknown mode", mode)
		}
	}
	for _, mode := range []string{"open", "allowlist", "pairing"} {
		if err := (AuthConfig{Mode: mode}).ValidateMode(); err != nil {
			t.Errorf("ValidateMode(%q) = %v", mode, err)
		}
	}
}
