package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfirmAfterUntrustedConfig(t *testing.T) {
	if !(SecurityConfig{}).RequiresUntrustedApproval() {
		t.Fatal("the zero value must require approval")
	}
	for _, test := range []struct {
		name string
		yaml string
		want bool
	}{
		{"omitted", "{}\n", true},
		{"enabled", "security:\n  confirm_after_untrusted: true\n", true},
		{"disabled", "security:\n  confirm_after_untrusted: false\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(test.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := loaded.Security.RequiresUntrustedApproval(); got != test.want {
				t.Fatalf("requires approval = %v, want %v", got, test.want)
			}
		})
	}
}
