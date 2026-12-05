//go:build unix

package tools

import (
	"io/fs"
	"syscall"
)

func singleLink(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
