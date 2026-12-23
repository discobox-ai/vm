//go:build !unix

package fake

import "io/fs"

// private is true: Windows' temporary directory is the user's own, and it
// keeps no Unix owner or permission bits to check.
func private(fs.FileInfo) bool { return true }
