package guest

import (
	"os"

	"golang.org/x/sys/windows"
)

// exited reports whether p exited though a kill of it failed: Windows
// refuses to terminate a process that exited and is not reaped yet. Until
// it is reaped the session holds its handle, so its PID is not reused; once
// it is, killSession answers from the session's own reaping instead.
func exited(p *os.Process) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(p.Pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h) //nolint:errcheck // a handle only read
	event, err := windows.WaitForSingleObject(h, 0)
	return err == nil && event == windows.WAIT_OBJECT_0
}
