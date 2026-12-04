package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

// otherOS is a driver that reports the VM name as a guest of another OS
// than it is.
type otherOS struct {
	machine.Driver
	name string
}

func (o otherOS) Instance(ctx context.Context, name string) (machine.Instance, error) {
	inst, err := o.Driver.Instance(ctx, name)
	if name == o.name {
		inst.GuestOS = "plan9"
	}
	return inst, err
}

// An upgrade needs a VM with a data volume or a driver that attaches one
// (a VM made with one is upgraded on a driver that no longer attaches
// any, ADR 26-11-28-860 §3), a VM of the pool, and a committed VM other than itself, of its guest OS; one from a committed VM
// keeps the VM's name and settings and records where its root is from; a
// fresh one needs a base; and a driver that does not commit upgrades only
// to a fresh root. (internal/e2e refuses a running one.)
func TestUpgrade(t *testing.T) {
	ctx := context.Background()
	driver := fakeDriver(t, t.TempDir(), "")
	e, err := engine.Open(driver, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Install(ctx, "base", engine.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	dev, err := e.Create(ctx, engine.CreateOptions{From: "base", Name: "dev", CPUs: 3, Data: &machine.DataVolume{}})
	if err != nil {
		t.Fatal(err)
	}
	bare, err := engine.Open(noVolumes{driver.(*local.Driver)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Create(ctx, engine.CreateOptions{From: "base", Name: "rooted"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Upgrade(ctx, "rooted", engine.UpgradeOptions{From: "base"}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("an upgrade of a VM with no data volume on a driver that attaches none: %v, want ErrUnsupported", err)
	}
	if _, err := e.Upgrade(ctx, "nothing", engine.UpgradeOptions{From: "base"}); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("an upgrade of no VM: %v, want ErrNotFound", err)
	}
	if _, err := e.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "nothing"}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("an upgrade from no VM: %v, want ErrNotFound", err)
	}
	if _, err := e.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "dev"}); err == nil {
		t.Fatal("upgraded a VM from itself")
	}
	other, err := engine.Open(otherOS{driver, "base"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "base"}); err == nil || !strings.Contains(err.Error(), "guest") {
		t.Fatalf("an upgrade from a committed VM of another guest OS: %v", err)
	}
	if _, err := e.Upgrade(ctx, "dev", engine.UpgradeOptions{}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a fresh root with no base: %v, want ErrUnsupported", err)
	}
	noCommit, err := local.New(machine.Config{Dir: t.TempDir()}, &fake.Hypervisor{BaseName: "stock", NoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := engine.Open(noCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Create(ctx, engine.CreateOptions{Name: "dev", Data: &machine.DataVolume{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "dev"}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("an upgrade from a committed VM on a driver that does not commit: %v, want ErrUnsupported", err)
	}
	if got, err := fresh.Upgrade(ctx, "dev", engine.UpgradeOptions{}); err != nil || got.Data == nil {
		t.Fatalf("a fresh root on a driver that does not commit: %+v, %v", got, err)
	}
	two, err := e.Create(ctx, engine.CreateOptions{From: "base", Name: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Commit(ctx, two); err != nil {
		t.Fatal(err)
	}
	upgraded, err := e.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.Name != "dev" || upgraded.From != "two" || upgraded.CPUs != 3 || upgraded.Data == nil {
		t.Fatalf("upgraded %+v from %+v", upgraded, dev)
	}
	if got, err := e.Get(ctx, "dev"); err != nil || got.From != "two" {
		t.Fatalf("the upgraded VM is found as %+v, %v", got, err)
	}
	if got, err := bare.Upgrade(ctx, "dev", engine.UpgradeOptions{From: "base"}); err != nil || got.From != "base" || got.Data == nil {
		t.Fatalf("an upgrade of a VM with a data volume on a driver that attaches none: %+v, %v", got, err)
	}
}
