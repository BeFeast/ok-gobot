//go:build !unix

package privfs

import (
	"io/fs"
	"os"
)

// ownedByCurrentUser cannot check ownership portably off unix; the mode check
// still applies.
func ownedByCurrentUser(fs.FileInfo) bool { return true }

func openForModeChange(path string) (*os.File, error) {
	return os.Open(path)
}
