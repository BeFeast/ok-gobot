package cli

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"ok-gobot/internal/config"
)

func TestGeneratedConfigsUseAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
		id   int64
	}{
		{name: "onboard with admin", cmd: newOnboardCommand, args: []string{"--admin-id", "42"}, id: 42},
		{name: "config init", cmd: newConfigInitCommand},
		{name: "config init with admin", cmd: newConfigInitCommand, args: []string{"--admin-id", "42"}, id: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			cmd := tc.cmd()
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Auth.Mode != "allowlist" || cfg.Auth.AdminID != tc.id || cfg.Auth.AllowOpen {
				t.Fatalf("unexpected auth config: %+v", cfg.Auth)
			}
		})
	}
}

func TestStartAuthGateUsesSelectedConfig(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authYAML string
		fallback bool
		open     bool
		blocked  bool
	}{
		{name: "missing auth", authYAML: "{}\n", blocked: true},
		{name: "implicit open", authYAML: "auth: {mode: open}\n", blocked: true},
		{name: "explicit open", authYAML: "auth: {mode: open, allow_open: true}\n", open: true},
		{name: "existing allowlist", authYAML: "auth: {mode: allowlist, admin_id: 42, allowed_users: [42]}\n"},
		{name: "fallback missing auth", authYAML: "{}\n", fallback: true, blocked: true},
		{name: "fallback implicit open", authYAML: "auth: {mode: open}\n", fallback: true, blocked: true},
		{name: "fallback explicit open", authYAML: "auth: {mode: open, allow_open: true}\n", fallback: true, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("OKGOBOT_TELEGRAM_TOKEN", "")
			path := config.DefaultConfigPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			primary := tc.authYAML
			if tc.fallback {
				primary = "auth: [invalid YAML\n"
				if err := os.WriteFile(config.LastGoodPath(path), []byte(tc.authYAML), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte(primary), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, fallback, err := config.LoadWithLastGoodFallback()
			if err != nil || fallback != tc.fallback {
				t.Fatalf("load: fallback=%t, error=%v", fallback, err)
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			cmd := newStartCommand(cfg, nil)
			cmd.SetArgs([]string{})
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			err = cmd.Execute()
			want := "telegram token not configured"
			if tc.blocked {
				want = "requires auth.allow_open: true"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("startup error = %v, want %q", err, want)
			}
			if warning := strings.Contains(logs.String(), "WARNING: auth.mode is open"); warning != tc.open {
				t.Fatalf("open-mode warning=%t, want %t, logs: %s", warning, tc.open, &logs)
			}
		})
	}
}
