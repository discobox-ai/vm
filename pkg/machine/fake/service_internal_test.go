package fake

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

// serveAndDial listens where the instance's service does, and reaches it as the
// shim does.
func serveAndDial(t *testing.T, inst local.InstanceSpec) {
	t.Helper()
	address, port, err := (&Hypervisor{}).Service(inst)
	if err != nil {
		t.Fatal(err)
	}
	l, err := guest.Listen(address)
	if err != nil {
		t.Fatalf("listen on %q: %v", address, err)
	}
	defer func() { _ = l.Close() }()
	m := &proc{dir: inst.Dir, done: make(chan struct{})}
	conn, err := m.Dial(context.Background(), port)
	if err != nil {
		t.Fatalf("dial the service at %q: %v", address, err)
	}
	_ = conn.Close()
}

// A VM whose directory is too long for a socket's path keeps its socket in a
// temporary directory of its own, at the same path after the host clears it,
// and removes it with the VM.
func TestServiceSocketOfALongDirectory(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", maxSocketPath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	inst := local.InstanceSpec{ID: "long", Dir: dir}
	if err := pickServiceSocket(dir); err != nil {
		t.Fatal(err)
	}
	path, outside, err := serviceSocket(dir)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Dir(path)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if !outside || len(path) > maxSocketPath {
		t.Fatalf("socket %q, of a directory too long for one", path)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the socket's directory %s of a VM that never booted: %v", tmp, err)
	}
	if err := makeServiceDir(dir); err != nil {
		t.Fatal(err)
	}
	serveAndDial(t, inst)
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	if err := makeServiceDir(dir); err != nil {
		t.Fatal(err)
	}
	serveAndDial(t, inst)
	if err := (&Hypervisor{}).Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the socket's directory %s of a destroyed VM: %v", tmp, err)
	}
}

// A VM made with a service port keeps it.
func TestServicePortOfAnEarlierVM(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, servicePortName), []byte("4321"), 0o600); err != nil {
		t.Fatal(err)
	}
	address, port, err := (&Hypervisor{}).Service(local.InstanceSpec{Dir: dir})
	if err != nil || address != "tcp:127.0.0.1:4321" || port != 4321 {
		t.Fatalf("service %q port %d, %v", address, port, err)
	}
}

// A VM's socket is in its directory however the directory is spelled.
func TestServiceSocketFollowsItsDirectory(t *testing.T) {
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	before, after := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.Mkdir(before, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := pickServiceSocket(before); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	path, outside, err := serviceSocket(after)
	if err != nil || outside || path != filepath.Join(after, socketName) {
		t.Fatalf("socket %q, outside %t, %v", path, outside, err)
	}
}
