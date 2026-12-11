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
	"time"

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
	// The leftover disk is not this VM's: an upgrade is refused, as for any
	// root-only VM.
	if _, err := d.Upgrade(ctx, inst, nil); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("upgrade of a root-only VM beside a disk of its name: %v", err)
	}
	if sb, err := d.sandboxOf(ctx, inst); err != nil || sb.ID != inst.ID {
		t.Fatalf("after a refused upgrade: %+v, %v", sb, err)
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
	sb, _, err := d.makeSandbox(ctx, spec, d.sandboxName(name), labels, nil, false, &made{d: d})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.mountOnce(ctx, sb.ID, name, disk); err != nil {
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

// A VM that has a data disk keeps working with it, keeps it through a new
// root, and is destroyed with it (ADR 26-12-09-454).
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
	fence := machine.Egress{Allow: []string{"example.com"}}
	if _, err := d.SetEgress(ctx, inst, fence); err != nil {
		t.Fatalf("set egress: %v", err)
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

	source, err := d.Create(ctx, machine.InstanceSpec{Name: name + "-source", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), source) })
	sm, err := d.Attach(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	sh(t, sm, "echo from > root-file")
	shutdown(t, sm)

	old := inst.ID
	for _, from := range []*machine.Instance{nil, &source} {
		upgraded, err := d.Upgrade(ctx, inst, from)
		if err != nil {
			t.Fatalf("upgrade from %v: %v", from, err)
		}
		if upgraded.ID == old {
			t.Fatal("the upgrade kept the old root")
		}
		old = upgraded.ID
		wantDisk(t, d, name, disk)
		sb, err := d.api.sandbox(ctx, upgraded.ID)
		if err != nil || !stopped(sb) || sb.Labels[labelRootOnly] != "" || len(sb.Mounts) != 1 || sb.Mounts[0].DiskID != disk {
			t.Fatalf("upgraded sandbox: %+v, %v; want it stopped, with %s mounted and no root-only label", sb, err, disk)
		}
		// The Instance from before the upgrade still names the VM.
		m = startDataDiskVM(t, d, inst, disk)
		if got := sh(t, m, "cat .discobox/data/file"); got != "kept\n" {
			t.Fatalf("after an upgrade: %q", got)
		}
		if from != nil {
			if got := sh(t, m, "cat root-file"); got != "from\n" {
				t.Fatalf("the new root: %q", got)
			}
		}
		shutdown(t, m)
	}

	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, d, name, "")
	if _, err := d.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("destroyed VM: %v", err)
	}
}

// An upgrade that fails before the old root is deleted leaves the VM as it
// was; one whose disk won't mount on the new root keeps the root and the disk,
// and the next start mounts it.
func TestAFailedUpgradeKeepsTheDataDisk(t *testing.T) {
	f, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	set := func(v *bool, to bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		*v = to
	}
	only := func() sandbox {
		t.Helper()
		all, err := d.api.sandboxes(ctx, d.filter("dev"))
		if err != nil || len(all) != 1 {
			t.Fatalf("sandboxes: %+v, %v", all, err)
		}
		wantDisk(t, d, "dev", disk)
		return all[0]
	}

	set(&f.refuseCreate, true)
	if _, err := d.Upgrade(ctx, inst, nil); err == nil {
		t.Fatal("the upgrade succeeded")
	}
	if got := only(); got.ID != inst.ID {
		t.Fatalf("after a failed upgrade: %s, want %s", got.ID, inst.ID)
	}
	set(&f.refuseCreate, false)

	set(&f.refuseMounts, true)
	if _, err := d.Upgrade(ctx, inst, nil); err == nil {
		t.Fatal("the upgrade succeeded")
	}
	if got := only(); got.ID == inst.ID || !stopped(got) {
		t.Fatalf("after a failed mount: %+v, want the new root, stopped", got)
	}
	set(&f.refuseMounts, false)
	shutdown(t, startDataDiskVM(t, d, inst, disk))
}

// An upgrade whose one mounted start will not stop says the VM may still be
// running with its disk, and asks no third stop.
func TestAnUpgradeWhoseMountWillNotStopSaysSo(t *testing.T) {
	f, d := fakeDriver(t, "p")
	d.stopLimit = time.Second
	inst, disk := dataDiskVM(t, d, "dev")
	f.mu.Lock()
	f.hangMountedStops = 3
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			s.status = "stopped"
		}
	})
	_, err := d.Upgrade(t.Context(), inst, nil)
	if !errors.Is(err, errNotStopped) || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("upgrade: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hangMountedStops != 1 {
		t.Fatalf("stops asked: %d, want 2", 3-f.hangMountedStops)
	}
	mounted := 0
	for _, s := range f.sandboxes {
		for _, m := range s.mounts {
			if m.DiskID == disk && s.status == "running" {
				mounted++
			}
		}
	}
	if mounted != 1 {
		t.Fatalf("running sandboxes mounting %s: %d", disk, mounted)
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

// Of two upgrades of a VM at once, the one whose new root is not the VM
// leaves it without mounting the disk, and the next upgrade removes it.
func TestAnUpgradeThatRacesGivesWay(t *testing.T) {
	f, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	var won machine.Instance
	var wonErr error
	f.beforeCreate = func(createSandbox) {
		// The whole other upgrade runs between this one's checks and
		// its create.
		f.beforeCreate = nil
		won, wonErr = d.Upgrade(ctx, inst, nil)
	}
	_, err := d.Upgrade(ctx, inst, nil)
	if wonErr != nil {
		t.Fatalf("the other upgrade: %v", wonErr)
	}
	if err == nil || !strings.Contains(err.Error(), "at the same time") {
		t.Fatalf("the upgrade that lost: %v", err)
	}
	all, err := d.api.sandboxes(ctx, d.filter("dev"))
	if err != nil || len(all) != 2 || d.vms(all)["dev"].ID != won.ID {
		t.Fatalf("sandboxes after a race: %+v, %v; want %s the VM beside one left", all, err, won.ID)
	}
	for _, sb := range all {
		if sb.ID != won.ID && (len(sb.Mounts) != 0 || !stopped(sb)) {
			t.Fatalf("the root left: %+v, want it stopped, with no mount", sb)
		}
	}
	next, err := d.Upgrade(ctx, won, nil)
	if err != nil {
		t.Fatal(err)
	}
	all, err = d.api.sandboxes(ctx, d.filter("dev"))
	if err != nil || len(all) != 1 || all[0].ID != next.ID {
		t.Fatalf("sandboxes after the next upgrade: %+v, %v; want %s alone", all, err, next.ID)
	}
	wantDisk(t, d, "dev", disk)
}

// A failed upgrade whose new root is the VM's only sandbox, another upgrade
// having removed the rest, keeps it, so the disk is still the VM's. One
// whose disk is gone too, as a destroy leaves it, is removed.
func TestAFailedUpgradeKeepsTheVMsLastSandbox(t *testing.T) {
	for _, destroyed := range []bool{false, true} {
		t.Run(fmt.Sprintf("destroyed=%t", destroyed), func(t *testing.T) {
			f, d := fakeDriver(t, "p")
			inst, disk := dataDiskVM(t, d, "dev")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.beforeCreate = func(createSandbox) {
				f.beforeCreate = nil
				if err := d.removeSandbox(t.Context(), sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
					t.Error(err)
				}
				if destroyed {
					if err := d.api.deleteDisk(t.Context(), disk); err != nil {
						t.Error(err)
					}
				}
				// This upgrade fails once its new root is made.
				f.afterNetwork = func() {
					f.afterNetwork = nil
					cancel()
				}
			}
			_, err := d.Upgrade(ctx, inst, nil)
			if err == nil {
				t.Fatal("the upgrade succeeded")
			}
			all, listErr := d.api.sandboxes(t.Context(), d.filter("dev"))
			if listErr != nil {
				t.Fatal(listErr)
			}
			if strings.Contains(err.Error(), "left as it was") {
				t.Fatalf("an upgrade of a VM whose old root is gone says it is as it was: %v", err)
			}
			if destroyed {
				if len(all) != 0 {
					t.Fatalf("sandboxes of a destroyed VM: %+v", all)
				}
				return
			}
			if len(all) != 1 || !stopped(all[0]) || !strings.Contains(err.Error(), "is kept as the VM") {
				t.Fatalf("after %v: %+v, want the new root kept, stopped", err, all)
			}
			wantDisk(t, d, "dev", disk)
			vm, err := d.Instance(t.Context(), "dev")
			if err != nil {
				t.Fatal(err)
			}
			next, err := d.Upgrade(t.Context(), vm, nil)
			if err != nil {
				t.Fatal(err)
			}
			shutdown(t, startDataDiskVM(t, d, next, disk))
		})
	}
}

// An upgrade that listed another's new root as a leftover does not remove it
// once the other has deleted the old one: it is the VM by then.
func TestAnUpgradeLeavesAnothersNewRoot(t *testing.T) {
	f, d := fakeDriver(t, "p")
	ctx := t.Context()
	inst, disk := dataDiskVM(t, d, "dev")
	// The other upgrade's new root, made and not yet the VM.
	labels := d.labels(machine.InstanceSpec{Name: "dev"})
	delete(labels, labelRootOnly)
	labels[labelReplaces] = inst.ID
	other, _, err := d.makeSandbox(ctx, machine.InstanceSpec{Name: "dev"}, d.upgradeName("dev"), labels, nil, false, &made{d: d})
	if err != nil {
		t.Fatal(err)
	}
	f.afterNetwork = func() {
		// The other deletes the old root once this upgrade has listed.
		f.afterNetwork = nil
		if err := d.removeSandbox(ctx, sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
			t.Error(err)
		}
	}
	if _, err := d.Upgrade(ctx, inst, nil); err == nil || !strings.Contains(err.Error(), "at the same time") {
		t.Fatalf("upgrade: %v", err)
	}
	all, err := d.api.sandboxes(ctx, d.filter("dev"))
	if err != nil || len(all) != 1 || all[0].ID != other.ID {
		t.Fatalf("sandboxes: %+v, %v; want %s alone", all, err, other.ID)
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

// A pool's host may have a data disk; a member may not.
func TestADataDiskVMAsHostAndMember(t *testing.T) {
	f, provider := fakeDriver(t, "provider")
	ctx := t.Context()
	host, _ := dataDiskVM(t, provider, "pool1")
	t.Cleanup(func() { _ = provider.Destroy(context.Background(), host) })
	d := f.memberDriver(t, "pool1", machine.PoolHost{Pool: "provider", Name: "pool1"})
	m, err := d.Create(ctx, machine.InstanceSpec{Name: "m1"})
	if err != nil {
		t.Fatalf("a member of a host with a data disk: %v", err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), m) })
	if _, err := d.Reach(ctx, m); err != nil {
		t.Fatalf("reach: %v", err)
	}
	legacy, _ := dataDiskVM(t, d, "m2")
	t.Cleanup(func() { _ = d.Destroy(context.Background(), legacy) })
	// The text, since a member with ingress on is refused all the same.
	if _, err := d.Reach(ctx, legacy); !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "has a data disk") {
		t.Fatalf("reach of a member with a data disk: %v", err)
	}
}

// A failed upgrade whose old root another process deleted removes its new root
// when the VM has another sandbox, keeps it, fenced and stopped, when the VM
// can't be read, and removes it when a destroy takes the disk meanwhile.
func TestAFailedUpgradeKeepsOrDropsItsRootByWhatTheVMHasLeft(t *testing.T) {
	for _, tc := range []string{"another sandbox", "unreadable", "disk taken"} {
		t.Run(tc, func(t *testing.T) {
			f, d := fakeDriver(t, "p")
			inst, disk := dataDiskVM(t, d, "dev")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var other sandbox
			failList := false
			next := d.api.http.Transport
			d.api.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if failList && r.Method == http.MethodGet && r.URL.Path == "/api/sandboxes" {
					return nil, errors.New("listing refused")
				}
				return next.RoundTrip(r)
			})
			f.beforeCreate = func(createSandbox) {
				f.beforeCreate = nil
				if err := d.removeSandbox(t.Context(), sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
					t.Error(err)
				}
				switch tc {
				case "another sandbox":
					labels := d.labels(machine.InstanceSpec{Name: "dev"})
					delete(labels, labelRootOnly)
					labels[labelReplaces] = inst.ID
					var err error
					if other, _, err = d.makeSandbox(t.Context(), machine.InstanceSpec{Name: "dev"}, d.upgradeName("dev"), labels, nil, false, &made{d: d}); err != nil {
						t.Error(err)
					}
				case "unreadable":
					failList = true
				}
				// This upgrade fails once its new root is made.
				f.afterNetwork = func() {
					f.afterNetwork = nil
					cancel()
					if tc == "disk taken" {
						// The next policy read is the kept root's fence.
						f.afterNetwork = func() {
							f.afterNetwork = nil
							if err := d.api.deleteDisk(t.Context(), disk); err != nil {
								t.Error(err)
							}
						}
					}
				}
			}
			_, err := d.Upgrade(ctx, inst, nil)
			if err == nil {
				t.Fatal("the upgrade succeeded")
			}
			failList = false
			all, listErr := d.api.sandboxes(t.Context(), d.filter("dev"))
			if listErr != nil {
				t.Fatal(listErr)
			}
			switch tc {
			case "another sandbox":
				if len(all) != 1 || all[0].ID != other.ID {
					t.Fatalf("after %v: %+v, want %s alone", err, all, other.ID)
				}
				wantDisk(t, d, "dev", disk)
			case "unreadable":
				if len(all) != 1 || !stopped(all[0]) || !strings.Contains(err.Error(), "could not be read") {
					t.Fatalf("after %v: %+v, want the new root kept, stopped", err, all)
				}
				wantDisk(t, d, "dev", disk)
			case "disk taken":
				if len(all) != 0 {
					t.Fatalf("after %v: %+v, want no sandbox of a VM with no disk", err, all)
				}
			}
		})
	}
}

// A kept root whose stop was taken and not carried out says it may still be
// running.
func TestAKeptRootThatWillNotStopSaysSo(t *testing.T) {
	f, d := fakeDriver(t, "p")
	d.stopLimit = time.Second
	inst, _ := dataDiskVM(t, d, "dev")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.beforeCreate = func(createSandbox) {
		f.beforeCreate = nil
		if err := d.removeSandbox(t.Context(), sandbox{ID: inst.ID, Name: d.sandboxName("dev")}); err != nil {
			t.Error(err)
		}
		f.afterNetwork = func() {
			f.afterNetwork = nil
			f.mu.Lock()
			f.hangStops = 3
			f.mu.Unlock()
			cancel()
		}
	}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			s.status = "stopped"
		}
	})
	_, err := d.Upgrade(ctx, inst, nil)
	if err == nil || !strings.Contains(err.Error(), "may still be running: stop it") {
		t.Fatalf("upgrade: %v", err)
	}
}
