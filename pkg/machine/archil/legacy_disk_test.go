package archil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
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

// dataDiskVM makes a stopped VM as the driver made one with a data disk
// before they were removed: a sandbox without the root-only label that has
// mounted the disk of its name.
func dataDiskVM(t *testing.T, d *Driver, name string) (machine.Instance, string) {
	t.Helper()
	ctx := t.Context()
	disk, fresh, err := d.api.createDisk(ctx, d.dataDiskName(name))
	if err != nil || !fresh {
		t.Fatalf("seed a data disk: %q, fresh=%t, %v", disk, fresh, err)
	}
	spec := machine.InstanceSpec{Name: name}
	labels := d.labels(spec)
	delete(labels, labelRootOnly)
	sb, _, err := d.makeSandbox(ctx, spec, d.sandboxName(name), labels, nil, nil, false, &made{d: d})
	if err != nil {
		t.Fatal(err)
	}
	if err := mountOnce(ctx, d, sb.ID, name, disk); err != nil {
		t.Fatal(err)
	}
	inst := d.instance(name, sb)
	t.Cleanup(func() {
		// What a test that failed left: a VM, or its disk alone.
		_ = d.Destroy(context.Background(), inst)
		if err := d.api.deleteDisk(context.Background(), disk); err != nil {
			t.Errorf("delete the data disk: %v", err)
		}
	})
	return inst, disk
}

// mountOnce starts a stopped sandbox with the data disk mounted and stops it,
// as the driver did when it made a VM with a data disk. Archil's fork takes
// no mounts, and a sandbox keeps those of its last start, so a request that
// wakes it later finds the disk there.
func mountOnce(ctx context.Context, d *Driver, id, name, disk string) error {
	if err := d.api.start(ctx, id, dataMount(disk)); err != nil {
		return fmt.Errorf("start with the data disk %s: %w", disk, err)
	}
	if _, err := d.api.waitFor(ctx, id, "running"); err != nil {
		return err
	}
	if err := newMachine(d.api, id, name).waitReady(ctx); err != nil {
		return err
	}
	return d.stopAndWait(ctx, id)
}

func fakeDriver(t *testing.T, pool string) (*fakeAPI, *Driver) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil guest runs on Linux")
	}
	f := newFakeAPI(t, t.TempDir())
	return f, f.driver(t, pool, "debian:sid")
}

// sh runs a script in a VM's guest, from its root, and returns its output.
func sh(t *testing.T, m machine.Machine, script string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", script}}, nil, &out, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("%s: exit %d, %v: %s", script, code, err, stderr.String())
	}
	return out.String()
}

// startDataDiskVM starts inst and checks its data disk is mounted.
func startDataDiskVM(t *testing.T, d *Driver, inst machine.Instance, disk string) machine.Machine {
	t.Helper()
	m, err := d.Start(t.Context(), inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sb, err := d.sandboxOf(t.Context(), inst)
	if err != nil || len(sb.Mounts) != 1 || sb.Mounts[0] != dataMount(disk)[0] {
		t.Fatalf("mounts %+v, %v; want %s at %s", sb.Mounts, err, disk, dataDiskPath)
	}
	return m
}

func shutdown(t *testing.T, m machine.Machine) {
	t.Helper()
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
}

func wantDisk(t *testing.T, d *Driver, name, disk string) {
	t.Helper()
	got, err := d.dataDisk(t.Context(), name)
	if err != nil || got != disk {
		t.Fatalf("the data disk of %s: %q, %v; want %q", name, got, err, disk)
	}
}

// A VM that has a data disk keeps working with it, and is destroyed with it
// (ADRs 26-12-09-454 and 26-12-17-654).
func TestAVMWithADataDiskKeepsWorking(t *testing.T) {
	_, d := fakeDriver(t, "p")
	exerciseDataDiskVM(t, d)
}

func exerciseDataDiskVM(t *testing.T, d *Driver) {
	t.Helper()
	ctx := t.Context()
	name := "data-" + fsutil.RandomHex(4)
	inst, disk := dataDiskVM(t, d, name)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })

	m := startDataDiskVM(t, d, inst, disk)
	sh(t, m, "echo kept > .discobox/data/file")
	if _, err := d.Service(ctx, inst); err != nil {
		t.Fatalf("service: %v", err)
	}
	// The fence such a VM may have, an older release's allowlist, is kept
	// and names nothing.
	fence := egressPolicy{Egress: &egressRules{Default: "deny", Allow: []any{"example.com"}, Deny: resolvers}}
	if err := d.api.setNetwork(ctx, inst.ID, fence); err != nil {
		t.Fatalf("fence it as an older release did: %v", err)
	}
	shutdown(t, m)

	m, err := d.Boot(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := sh(t, m, "cat .discobox/data/file"); got != "kept\n" {
		t.Fatalf("after a stop: %q", got)
	}
	shutdown(t, m)

	_, commitErr := d.Commit(ctx, inst)
	_, cloneErr := d.Create(ctx, machine.InstanceSpec{Name: name + "-copy", From: &inst})
	for op, err := range map[string]error{"commit": commitErr, "clone": cloneErr} {
		if !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", op, err)
		}
	}

	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, name, "")
	if _, err := d.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("destroyed VM: %v", err)
	}
}

// A destroy whose delete is taken but answered with an error still removes
// the disk: no retry would find it.
func TestDestroyTakesTheDiskWithADeleteItLost(t *testing.T) {
	f, d := fakeDriver(t, "p")
	inst, _ := dataDiskVM(t, d, "dev")
	f.mu.Lock()
	f.lostDeletes = 1
	f.mu.Unlock()
	if err := d.Destroy(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, "dev", "")
}

// Once the VM's sandbox is gone, its disk is deleted even if the caller has
// given up: no retry would find it.
func TestDestroyTakesTheDiskThoughItsCallerGaveUp(t *testing.T) {
	_, d := fakeDriver(t, "p")
	inst, _ := dataDiskVM(t, d, "dev")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Once the delete has been answered, so it is not what fails.
	next := d.api.http.Transport
	d.api.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusNoContent && r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/sandboxes/"+inst.ID) {
			cancel()
		}
		return resp, err
	})
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, "dev", "")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A VM whose sandbox Archil will not delete keeps its disk.
func TestARefusedDestroyKeepsTheDataDisk(t *testing.T) {
	f, d := fakeDriver(t, "p")
	inst, disk := dataDiskVM(t, d, "dev")
	f.mu.Lock()
	fork := &fakeSandbox{id: "fork", forkOf: inst.ID, status: "stopped"}
	f.sandboxes = append(f.sandboxes, fork)
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sandboxes = slices.DeleteFunc(f.sandboxes, func(s *fakeSandbox) bool { return s == fork })
	})
	if err := d.Destroy(t.Context(), inst); !errors.Is(err, machine.ErrInUse) {
		t.Fatalf("destroy of a VM with a fork: %v", err)
	}
	if sb, err := d.api.sandbox(t.Context(), inst.ID); err != nil || !live(sb) {
		t.Fatalf("after a refused destroy: %+v, %v", sb, err)
	}
	wantDisk(t, d, "dev", disk)
}

// A disk with no sandbox left is nothing to say a VM had, and is kept.
func TestDestroyKeepsADiskWithNoSandbox(t *testing.T) {
	_, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	if err := d.removeSandbox(ctx, sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, "dev", disk)
}

// A VM whose recorded disk is gone is not started without its workspace, and
// can be destroyed.
func TestAVMThatLostItsDataDiskIsNotStarted(t *testing.T) {
	_, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	if err := d.api.deleteDisk(ctx, disk); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("start: %v", err)
	}
	if sb, err := d.api.sandbox(ctx, inst.ID); err != nil || !stopped(sb) {
		t.Fatalf("after a refused start: %+v, %v", sb, err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
}

// An upgrade an older release stopped after it deleted the old root, and
// before it mounted the disk on the new one, left a sandbox without the
// root-only label, labeled as replacing the deleted one: that sandbox is the
// VM, an Instance from before the upgrade still names it, its start mounts
// the disk with the workspace on it, and its destroy deletes the disk (ADR
// 26-12-17-654 §4).
func TestAnUpgradesNewRootLeftWithoutItsDiskMountsItAtStart(t *testing.T) {
	_, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	m := startDataDiskVM(t, d, inst, disk)
	sh(t, m, "echo kept > .discobox/data/file")
	shutdown(t, m)

	// The end state that upgrade left: the old root deleted, and the new
	// one made as the driver made it then, with systemd registered.
	if err := d.removeSandbox(ctx, sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
		t.Fatal(err)
	}
	spec := machine.InstanceSpec{Name: "dev"}
	labels := d.labels(spec)
	delete(labels, labelRootOnly)
	labels[labelReplaces] = inst.ID
	root, _, err := d.makeSandbox(ctx, spec, d.upgradeLeftover("dev"), labels, nil, nil, false, &made{d: d})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.Instance(ctx, "dev"); err != nil || got.ID != root.ID {
		t.Fatalf("the VM: %+v, %v; want %s", got, err, root.ID)
	}
	m = startDataDiskVM(t, d, inst, disk)
	if got := sh(t, m, "cat .discobox/data/file"); got != "kept\n" {
		t.Fatalf("the workspace on the new root: %q", got)
	}
	shutdown(t, m)
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, "dev", "")
	if all, err := d.api.sandboxes(ctx, d.filter("dev")); err != nil || len(all) != 0 {
		t.Fatalf("sandboxes after a destroy: %+v, %v", all, err)
	}
}
