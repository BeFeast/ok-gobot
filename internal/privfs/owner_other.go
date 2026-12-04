//go:build !unix

package privfs

import "io/fs"

// ownedByCurrentUser cannot check ownership portably off unix; the mode check
// still applies.
func ownedByCurrentUser(fs.FileInfo) bool { return true }
