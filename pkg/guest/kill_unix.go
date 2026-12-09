//go:build !windows

package guest

import "os"

// exited reports whether p exited though a kill of it failed. On Unix a
// kill of a process that exited and is not reaped succeeds, and one reaped
// is os.ErrProcessDone, so a failed kill is never of an exited process.
func exited(*os.Process) bool { return false }
