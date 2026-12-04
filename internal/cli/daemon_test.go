package cli

import (
	"strings"
	"testing"
)

// The unit sets no UMask: exec, local and host_task children inherit the
// service umask, and files a host task writes (for example under /etc) must
// keep their usual modes. Bot-private state gets explicit 0600/0700 modes in
// code instead.
func TestSystemdUnitLeavesUMaskToChildren(t *testing.T) {
	content, err := renderServiceFile("linux", &serviceConfig{
		BinaryPath: "/usr/local/bin/ok-gobot",
		HomeDir:    "/home/bot",
		LogPath:    "/home/bot/.local/state/ok-gobot",
		Path:       "/usr/bin:/bin",
	})
	if err != nil {
		t.Fatalf("renderServiceFile: %v", err)
	}
	if strings.Contains(string(content), "UMask=") {
		t.Fatalf("systemd unit sets a UMask that host-task children would inherit:\n%s", content)
	}
}
