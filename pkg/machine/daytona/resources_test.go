package daytona

import (
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestPoolResources lists the pool's sandboxes, a committed VM's included,
// and none of another pool's.
func TestPoolResources(t *testing.T) {
	ctx := t.Context()
	f := newFakeAPI(t, t.TempDir())
	f.pageSize = 1
	d := f.driver(t, "checks", "")
	web, err := d.Create(ctx, machine.InstanceSpec{Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	src, err := d.Create(ctx, machine.InstanceSpec{Name: "src"})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	other := f.driver(t, "checks-other", "")
	if _, err := other.Create(ctx, machine.InstanceSpec{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	items, err := d.PoolResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]machine.PoolResource{}
	for _, item := range items {
		got[item.Name] = item
	}
	if len(items) != 2 || got["web"].ID != web.ID || got[committed.Name].ID != committed.ID {
		t.Fatalf("resources = %+v, want web (%s) and %s (%s)", items, web.ID, committed.Name, committed.ID)
	}
	for _, item := range items {
		if item.Kind != machine.ResourceSandbox || item.ProviderName == "" || item.Status == "" {
			t.Errorf("resource %+v: want a sandbox with its Daytona name and status", item)
		}
	}
	if err := d.Destroy(ctx, web); err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, committed); err != nil {
		t.Fatal(err)
	}
	if items, err := d.PoolResources(ctx); err != nil || len(items) != 0 {
		t.Fatalf("resources after cleanup = %+v, %v", items, err)
	}
}
