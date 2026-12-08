package archil

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestLeaseExpiresWithStdinStillOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// The pipe stays open after renewals stop, as on Archil when the
	// process's socket disappears. Isolate the shell's process group.
	cmd := exec.CommandContext(ctx, "sh", "-c", leaseScript, "sh", "test-lease", "0.1", "10", "sh", "-c", "read -r line; echo unexpected")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopDeadline := context.AfterFunc(ctx, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	defer stopDeadline()
	defer func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}()
	header := make([]byte, len(leaseMarker)+len(strconv.Itoa(cmd.Process.Pid))+1)
	if _, err := io.ReadFull(out, header); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%s%d\x00", leaseMarker, cmd.Process.Pid); string(header) != want {
		t.Fatalf("lease marker = %q, want %q", header, want)
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for range 15 {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
			renew := exec.CommandContext(ctx, "sh", "-c", renewLeaseScript, "sh", pid, "test-lease") //nolint:gosec // G204: the test process PID
			if out, err := renew.CombinedOutput(); err != nil {
				t.Fatalf("renewing lease: %v: %s", err, out)
			}
		}
	}
	wrongToken := exec.CommandContext(ctx, "sh", "-c", renewLeaseScript, "sh", pid, "wrong-token") //nolint:gosec // G204: the test process PID
	if err := wrongToken.Run(); err == nil {
		t.Fatal("renewed with the wrong token")
	}
	rest, err := io.ReadAll(out)
	if err != nil || len(rest) != 0 {
		t.Fatalf("read after marker = %q, %v", rest, err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("wait = %v, want the watchdog's SIGKILL", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("watchdog did not kill the process group: %v", ctx.Err())
	}
}
