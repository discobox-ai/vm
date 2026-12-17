package archil

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// liveSandboxes are the fake's sandboxes not deleted, by name.
func (f *fakeAPI) liveSandboxes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, s := range f.sandboxes {
		if s.status != "deleted" {
			names = append(names, s.name)
		}
	}
	return names
}

// upgradeLeftover is the name an older release's upgrade gave the new
// sandbox of VM name: its sandbox's name, cut to fit, and a random end after
// "--", which no VM name has.
func (d *Driver) upgradeLeftover(name string) string {
	end := "--" + fsutil.RandomHex(2)
	base := d.sandboxName(name)
	if len(base)+len(end) > maxSandboxName {
		base = base[:maxSandboxName-len(end)]
	}
	return base + end
}

// TestAnInterruptedUpgradeIsNoVM: a new sandbox an older release's upgrade
// left, labeled as replacing the VM's, which still lives, is not the VM, and
// a destroy removes every sandbox of the VM (ADRs 26-11-24-905 §3 and
// 26-12-17-654 §4).
func TestAnInterruptedUpgradeIsNoVM(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "p", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	leftover := func() {
		t.Helper()
		labels := d.labels(machine.InstanceSpec{Name: "dev"})
		labels[labelReplaces] = inst.ID
		if _, err := d.api.createSandbox(ctx, createSandbox{Name: d.upgradeLeftover("dev"), Labels: labels}); err != nil {
			t.Fatal(err)
		}
	}
	leftover()
	if got, err := d.Instance(ctx, "dev"); err != nil || got.ID != inst.ID {
		t.Fatalf("a VM with an upgrade's leftover: %+v, %v; want %s", got, err, inst.ID)
	}
	if all, err := d.Instances(ctx); err != nil || len(all) != 1 {
		t.Fatalf("instances with an upgrade's leftover: %+v, %v; want the one VM", all, err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if live := f.liveSandboxes(); len(live) != 0 {
		t.Fatalf("sandboxes after a destroy: %q; want none", live)
	}
}

// TestACreateThatRacesGivesWay: of two creates of a name that both passed
// their checks, the one whose sandbox is younger removes it and is
// ErrExists, and leaves the other's VM (ADR 26-11-24-905 §3).
func TestACreateThatRacesGivesWay(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "p", "debian:sid")
	// The other create's sandbox lands first, under the name an older
	// release's upgrade gave a VM's new sandbox, once this create has
	// checked.
	f.beforeCreate = func(body createSandbox) {
		if body.Name != d.sandboxName("dev") {
			return
		}
		f.beforeCreate = nil
		if _, err := d.api.createSandbox(ctx, createSandbox{Name: d.upgradeLeftover("dev"), Labels: d.labels(machine.InstanceSpec{Name: "dev"})}); err != nil {
			t.Error(err)
		}
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a create that lost its race: %v, want ErrExists", err)
	}
	live := f.liveSandboxes()
	if len(live) != 1 || live[0] == d.sandboxName("dev") {
		t.Fatalf("sandboxes after a lost race: %q; want the other's alone", live)
	}
}
