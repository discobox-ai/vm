//go:build linux || darwin

package guest

import (
	"errors"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// unixAsVsock is a vsockListener on a Unix socket, which stands in for a
// vsock one: no host these tests run on need have vsock. A client dials path.
func unixAsVsock(t *testing.T) (listener *vsockListener, path string) {
	t.Helper()
	// Not t.TempDir, whose path is too long for a Unix socket on macOS.
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path = dir + "/s"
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
	t.Cleanup(func() { _ = file.Close() })
	raw, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	return &vsockListener{file: file, raw: raw}, path
}

// A signal interrupts a vsock accept with EINTR, which Accept answers by
// accepting again: returned, it ends http.Server.Serve, and the agent with it.
func TestVsockAcceptRetriesAnInterruptedAccept(t *testing.T) {
	listener, path := unixAsVsock(t)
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

	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("Accept after %d interruptions: %v", interrupted, err)
	}
	_ = conn.Close()
	if interrupted != 2 {
		t.Fatalf("accept was interrupted %d times, want 2", interrupted)
	}
}

// An accept that fails for a moment is temporary to http.Server.Serve, which
// accepts again only for a net.Error that says so, and else ends.
func TestVsockAcceptFailureThatPassesIsTemporary(t *testing.T) {
	listener, path := unixAsVsock(t)
	orig := acceptSocket
	t.Cleanup(func() { acceptSocket = orig })
	acceptSocket = func(int) (int, unix.Sockaddr, error) { return -1, nil, unix.EMFILE }
	client, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	_, err = listener.Accept()
	netErr, ok := err.(net.Error)   //nolint:errorlint // Serve asserts, and does not unwrap
	if !ok || !netErr.Temporary() { //nolint:staticcheck // what Serve calls
		t.Fatalf("Accept: %#v, want a temporary net.Error", err)
	}
	if !errors.Is(err, unix.EMFILE) {
		t.Fatalf("Accept: %v, want EMFILE", err)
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
