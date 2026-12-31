//go:build unix

package fake

import (
	"io/fs"
	"os"
	"syscall"
)

// private reports a file this user owns that no other can write.
func private(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0o022 == 0
}
