package cli

import (
	"strings"
	"testing"
)

// The systemd unit sets UMask=0077 so runtime state is created owner-only.
func TestSystemdUnitSetsUMask(t *testing.T) {
	content, err := renderServiceFile("linux", &serviceConfig{
		BinaryPath: "/usr/local/bin/ok-gobot",
		HomeDir:    "/home/bot",
		LogPath:    "/home/bot/.local/state/ok-gobot",
		Path:       "/usr/bin:/bin",
	})
	if err != nil {
		t.Fatalf("renderServiceFile: %v", err)
	}
	if !strings.Contains(string(content), "\nUMask=0077\n") {
		t.Fatalf("systemd unit has no UMask=0077:\n%s", content)
	}
}
