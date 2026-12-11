package daytona

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestAStagedCopyOutlivesA502 copies more than two parts (machine.CopyPart)
// into a sandbox through the fake's process API, with one write of part 1's
// stdin answered 502, as Daytona's gateway failed a 170 MB copy whole on
// Dec 10, 2026: the driver's process reports the write ErrUnavailable, the
// core writes the part again, and the copy comes in whole, with no stage
// left in the guest's /var/tmp.
func TestAStagedCopyOutlivesA502(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 2*machine.CopyPart+100)
	_, _ = rand.Read(data)
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	if err := tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(data)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.stdinCalls = 0
	f.mu.Unlock()
	// Part 0 is CopyPart in stdinChunk writes; the write after it and two
	// more is part 1's third.
	at := int64(machine.CopyPart/stdinChunk + 3)
	f.failStdinAt.Store(at)
	if err := machine.CopyTo(t.Context(), d.Capabilities(), m, "/srv/in", &in); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	calls := int64(f.stdinCalls)
	var root string
	for _, s := range f.sandboxes {
		if s.id == inst.ID {
			root = s.root
		}
	}
	f.mu.Unlock()
	if calls <= at {
		t.Fatalf("the copy made %d writes of stdin, so the 502 at %d was never answered", calls, at)
	}
	got, err := os.ReadFile(filepath.Join(root, "srv/in/big"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the copy in the guest: %d bytes, %v; want the %d sent", len(got), err, len(data))
	}
	left, _ := filepath.Glob(filepath.Join(root, "var/tmp/disco-vm-copy.*"))
	if len(left) != 0 {
		t.Errorf("the copy left %v in the guest's /var/tmp", left)
	}
}
