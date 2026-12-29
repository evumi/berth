//go:build !unix

package cli

import "io/fs"

// ownedByUser cannot tell owners apart from a FileInfo here.
func ownedByUser(fs.FileInfo) bool { return true }
