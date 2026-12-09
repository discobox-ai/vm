package archil

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"runtime"
	"testing"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// createDisk makes a disk of a name, or answers the one of that name, which
// Archil does rather than refuse it: made is whether it made it (201, not
// 200; seen 2026-11-24).
func (a *api) createDisk(ctx context.Context, name string) (id string, made bool, err error) {
	var out struct {
		DiskID string `json:"diskId"`
	}
	_, code, err := a.do(ctx, http.MethodPost, "/api/disks", nil, map[string]string{"name": name}, &out)
	return out.DiskID, code == http.StatusCreated, err
}

func (a *api) deleteDisk(ctx context.Context, id string) error {
	err := a.call(ctx, http.MethodDelete, "/api/disks/"+url.PathEscape(id), nil, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

// A sandbox created with a reused name has no relationship to the old disk.
func TestRootBackedVMLeavesRetainedDiskAlone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil guest runs on Linux")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "debian:sid")
	exerciseRetainedDisk(t, d)
}

func exerciseRetainedDisk(t *testing.T, d *Driver) {
	t.Helper()
	ctx := t.Context()
	name := "retained-workspace-" + fsutil.RandomHex(4)
	diskName := d.dataDiskName(name)
	id, fresh, err := d.api.createDisk(ctx, diskName)
	if err != nil || !fresh {
		t.Fatalf("seed a retained disk: id=%q, fresh=%t, %v", id, fresh, err)
	}
	t.Cleanup(func() {
		if err := d.api.deleteDisk(context.Background(), id); err != nil {
			t.Errorf("delete seeded disk: %v", err)
		}
	})
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Destroy(context.Background(), inst); err != nil {
			t.Errorf("clean up sandbox: %v", err)
		}
	})
	check := func() {
		t.Helper()
		sb, err := d.api.sandbox(ctx, inst.ID)
		if err != nil || len(sb.Mounts) != 0 {
			t.Fatalf("sandbox mounts: %+v, %v", sb.Mounts, err)
		}
		disks, err := d.api.disks(ctx, diskName)
		if err != nil || len(disks) != 1 || disks[0].ID != id {
			t.Fatalf("retained disk changed: %+v, %v", disks, err)
		}
	}
	check()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	check()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	disks, err := d.api.disks(ctx, diskName)
	if err != nil || len(disks) != 1 || disks[0].ID != id {
		t.Fatalf("destroy changed retained disk: %+v, %v", disks, err)
	}
}

func TestLegacyStorageBlocksArchilLifecycle(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		name := "disk-only"
		if mounted {
			name = "reported mount"
		}
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "p", "debian:sid")
			ctx := t.Context()
			labels := d.labels(machine.InstanceSpec{Name: "legacy"})
			delete(labels, labelRootOnly)
			diskName := d.dataDiskName("legacy")
			if mounted {
				// A mounted disk is recognized independently from its name.
				diskName = "imported-disk"
			}
			id, fresh, err := d.api.createDisk(ctx, diskName)
			if err != nil || !fresh {
				t.Fatalf("legacy disk %q, fresh=%t: %v", id, fresh, err)
			}
			spec := createSandbox{Name: d.sandboxName("legacy"), Labels: labels}
			if mounted {
				spec.Mounts = []mount{{DiskID: id, Path: legacyWorkspaceMount}}
			}
			sb, err := d.api.createSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.stopAndWait(ctx, sb.ID); err != nil {
				t.Fatal(err)
			}
			inst := machine.Instance{Name: "legacy", ID: sb.ID}
			_, serviceErr := d.Service(ctx, inst)
			_, startErr := d.Start(ctx, inst, machine.BootOptions{})
			_, bootErr := d.Boot(ctx, inst, machine.BootOptions{})
			_, commitErr := d.Commit(ctx, inst)
			_, cloneErr := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &inst})
			destroyErr := d.Destroy(ctx, inst)
			for name, err := range map[string]error{
				"service": serviceErr, "start": startErr, "boot": bootErr,
				"commit": commitErr, "clone": cloneErr, "destroy": destroyErr,
			} {
				if !errors.Is(err, machine.ErrUnsupported) {
					t.Errorf("%s: %v, want ErrUnsupported", name, err)
				}
			}
			if after, err := d.api.sandbox(ctx, sb.ID); err != nil || !stopped(after) || len(after.Mounts) != len(spec.Mounts) {
				t.Fatalf("legacy sandbox changed: %+v, %v", after, err)
			}
			if disks, err := d.api.disks(ctx, diskName); err != nil || len(disks) != 1 || disks[0].ID != id {
				t.Fatalf("legacy disk changed: %+v, %v", disks, err)
			}
			if tokens, err := d.api.portTokens(ctx, sb.ID); err != nil || len(tokens) != 0 {
				t.Fatalf("legacy service tokens: %+v, %v", tokens, err)
			}
		})
	}
}
