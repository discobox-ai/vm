//go:build linux || darwin

package guest

import (
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// A signal interrupts a vsock accept with EINTR, which Accept answers by
// accepting again: returned, it ends http.Server.Serve, and the agent with it.
func TestVsockAcceptRetriesAnInterruptedAccept(t *testing.T) {
	// A Unix socket stands in for the listener's: no host these tests run on
	// need have vsock.
	path := t.TempDir() + "/s"
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fd), "listener")
	defer file.Close()
	raw, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	interrupted := 0
	orig := acceptSocket
	t.Cleanup(func() { acceptSocket = orig })
	acceptSocket = func(fd int) (int, unix.Sockaddr, error) {
		if interrupted < 2 {
			interrupted++
			return -1, nil, unix.EINTR
		}
		return orig(fd)
	}
	client, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	conn, err := (&vsockListener{file: file, raw: raw}).Accept()
	if err != nil {
		t.Fatalf("Accept after %d interruptions: %v", interrupted, err)
	}
	_ = conn.Close()
	if interrupted != 2 {
		t.Fatalf("accept was interrupted %d times, want 2", interrupted)
	}
}

// A signal interrupts a vsock connect the same way, and the dial is made
// again.
func TestDialHostRetriesAnInterruptedConnect(t *testing.T) {
	probe, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Skipf("no vsock sockets here: %v", err)
	}
	_ = unix.Close(probe)
	calls := 0
	orig := connectSocket
	t.Cleanup(func() { connectSocket = orig })
	connectSocket = func(int, unix.Sockaddr) error {
		calls++
		if calls < 3 {
			return unix.EINTR
		}
		return nil
	}
	conn, err := dialVsockHost(7500)
	if err != nil {
		t.Fatalf("dial after %d connects: %v", calls, err)
	}
	_ = conn.Close()
	if calls != 3 {
		t.Fatalf("connected %d times, want 3", calls)
	}
}
