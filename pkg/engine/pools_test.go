package engine_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

// A pool's instance fenced to an instance of another pool, the shape of
// discobox's boxes and their pool machine (its ADR 26-11-11-963 §9), is found
// with its target, and the pool's requests name no VM of another pool: a
// From is always the pool's own, whoever sets it.
func TestAnInstanceIsFencedToAnotherPools(t *testing.T) {
	ctx := context.Background()
	open, _ := fakeRoot(t)

	provider := open("provider")
	if _, err := provider.Install(ctx, "machine", engine.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	server := open("server")
	base, err := server.Install(ctx, "server-base", engine.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pool := open("pool-a")
	if _, err := pool.Install(ctx, "base", engine.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	want := machine.EgressTo{Pool: "provider", Instance: "machine"}
	if _, err := pool.Create(ctx, engine.CreateOptions{From: "base", Name: "box", Egress: &want}); err != nil {
		t.Fatal(err)
	}
	if found, err := pool.Get(ctx, "box"); err != nil || found.Egress == nil || *found.Egress != want {
		t.Fatalf("a box fenced to %s is found %+v: %v", want, found.Egress, err)
	}
	// A list reports no fence, so a lookup by ID, or by the start of one,
	// reads the VM it matched again.
	box, err := pool.Get(ctx, "box")
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{box.ID, box.ID[:len(box.ID)-1]} {
		if found, err := pool.Get(ctx, ref); err != nil || found.Egress == nil || *found.Egress != want {
			t.Fatalf("a box fenced to %s, looked up by %q, is found %+v: %v", want, ref, found.Egress, err)
		}
	}
	list, err := pool.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range list {
		if inst.Egress != nil {
			t.Fatalf("the list reports %s fenced to %s, and a list reports no fence", inst.Name, inst.Egress)
		}
	}
	replaced, err := engine.Open(madeAgain{pool.Driver}, "pool-a")
	if err != nil {
		t.Fatal(err)
	}
	if found, err := replaced.Get(ctx, box.ID); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("a VM made again under its name since it was listed is found %+v: %v, want ErrNotFound", found, err)
	}
	removed, err := engine.Open(gone{pool.Driver}, "pool-a")
	if err != nil {
		t.Fatal(err)
	}
	if found, err := removed.Get(ctx, box.ID); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("a VM removed since it was listed is found %+v: %v, want ErrNotFound", found, err)
	}
	if _, err := pool.Create(ctx, engine.CreateOptions{From: "base", Name: "lost", Egress: &machine.EgressTo{Instance: "machine"}}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("fenced to another pool's instance, its pool not named: %v, want machine.ErrNotFound", err)
	}

	if _, err := pool.Create(ctx, engine.CreateOptions{From: "server-base", Name: "named"}); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("a create from another pool's VM: %v, want ErrNotFound", err)
	}
	pool.From = &base
	if _, err := pool.Create(ctx, engine.CreateOptions{Name: "from"}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("an embedder's From of another pool: %v, want ErrUnsupported", err)
	}
	if list, err := pool.List(ctx); err != nil || len(list) != 2 {
		t.Fatalf("the pool's VMs: %+v, %v; want its base and the box alone", list, err)
	}
}

// madeAgain is a driver whose every VM is another by the time it is looked up
// by name.
type madeAgain struct{ machine.Driver }

func (m madeAgain) Instance(ctx context.Context, name string) (machine.Instance, error) {
	inst, err := m.Driver.Instance(ctx, name)
	inst.ID += "-again"
	return inst, err
}

// gone is a driver whose every VM is removed by the time it is looked up by
// name.
type gone struct{ machine.Driver }

func (gone) Instance(context.Context, string) (machine.Instance, error) {
	return machine.Instance{}, machine.ErrNotFound
}

// An interrupted install whose name a later VM took is found, and removed, by
// its ID: its name leads to the other VM, which is left as it was.
func TestAnInterruptedInstallIsRemovedByItsID(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	e, err := engine.Open(fakeDriver(t, root, ""), "")
	if err != nil {
		t.Fatal(err)
	}
	later, err := e.Install(ctx, "taken", engine.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// What an install an older disco-vm killed left, its name claimed since.
	orphan := filepath.Join(root, "instances", "orphan00001")
	if err := os.MkdirAll(filepath.Join(orphan, "machine"), 0o755); err != nil {
		t.Fatal(err)
	}
	record := fmt.Sprintf(`{"id":"orphan00001","name":"taken","guestOS":%q,"pool":"default","pid":0}`, runtime.GOOS)
	if err := os.WriteFile(filepath.Join(orphan, "installing.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := e.Get(ctx, "orphan00001")
	if err != nil || found.ID != "orphan00001" || !found.Interrupted {
		t.Fatalf("the interrupted install, by its ID: %+v, %v", found, err)
	}
	if err := e.Remove(ctx, found, false); err != nil {
		t.Fatal(err)
	}
	if all, err := e.List(ctx); err != nil || len(all) != 1 || all[0].ID != later.ID {
		t.Fatalf("VMs after the removal: %+v, %v; want %s alone", all, err, later.ID)
	}
}
