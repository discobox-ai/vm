package boxd

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	boxdapi "github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// TestGuestCopiesWithItsOwnMethods checks that a caller copies with the
// guest's CopyTo and CopyFrom, with no temporary directory on its host.
func TestGuestCopiesWithItsOwnMethods(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, _ := fakeDriver(t, t.TempDir())
	api, _ := d.api.API(context.Background())
	ctx := context.Background()
	created, err := api.CreateVm(ctx, &boxdapi.CreateVmRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
	defer m.stop()

	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	if err := tw.WriteHeader(&tar.Header{Name: "f", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte("x"))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	// A copy in writes nothing on the caller's host, so it needs no TMPDIR.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	var g machine.Guest = m
	if err := g.CopyTo(ctx, "/scratch", &in); err != nil {
		t.Fatalf("CopyTo: %v", err)
	}
	rc, err := g.CopyFrom(ctx, "/scratch/f")
	if err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	defer rc.Close()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
}
