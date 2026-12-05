//go:build !unix

package tools

import "io/fs"

func singleLink(_ fs.FileInfo) bool { return false }
