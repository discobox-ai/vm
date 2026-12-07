package archil

import (
	"maps"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

func TestPoolResources(t *testing.T) {
	ctx := t.Context()
	f := newFakeAPI(t, t.TempDir())
	f.pageSize = 1

	prior := f.driver(t, "checks", "debian:sid", true)
	vm, err := prior.Create(ctx, machine.InstanceSpec{Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	replacementLabels := prior.labels(machine.InstanceSpec{Name: "web"})
	replacementLabels[labelReplaces] = vm.ID
	replacement, err := prior.api.createSandbox(ctx, createSandbox{Name: "dvm-checks--web--ffff", Labels: replacementLabels})
	if err != nil {
		t.Fatal(err)
	}
	orphan, _, err := prior.api.createDisk(ctx, "dvm-checks--orphan--data")
	if err != nil {
		t.Fatal(err)
	}
	other := f.driver(t, "checks-other", "debian:sid", true)
	unrelated, err := other.Create(ctx, machine.InstanceSpec{Name: "web", Data: &machine.DataVolume{}})
	if err != nil {
		t.Fatal(err)
	}
	fresh := f.driver(t, "checks", "", false)
	items, err := fresh.PoolResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]machine.PoolResource)
	for _, item := range items {
		got[item.ID] = item
	}
	want := map[string]machine.PoolResource{
		vm.ID:          {Kind: machine.ResourceSandbox, ID: vm.ID, Name: "web", ProviderName: "dvm-checks--web", Status: "stopped"},
		replacement.ID: {Kind: machine.ResourceSandbox, ID: replacement.ID, Name: "web", ProviderName: "dvm-checks--web--ffff", Status: "running"},
		orphan:         {Kind: machine.ResourceDisk, ID: orphan, Name: "orphan", ProviderName: "dvm-checks--orphan--data"},
	}
	if len(items) != len(want) || !maps.Equal(got, want) {
		t.Fatalf("resources = %+v, want %+v", items, want)
	}
	for _, id := range []string{vm.ID, orphan} {
		item := got[id]
		if err := fresh.Destroy(ctx, machine.Instance{ID: item.ID, Pool: "checks", Name: item.Name}); err != nil {
			t.Fatal(err)
		}
	}
	if items, err := fresh.PoolResources(ctx); err != nil || len(items) != 0 {
		t.Fatalf("resources after cleanup = %+v, %v", items, err)
	}
	if vm, err := other.Instance(ctx, "web"); err != nil || vm.ID != unrelated.ID || vm.Data == nil {
		t.Fatalf("other pool VM = %+v, %v", vm, err)
	}
}
