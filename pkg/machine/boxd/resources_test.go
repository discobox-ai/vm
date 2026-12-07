package boxd

import (
	"maps"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func TestPoolResources(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	login, home := fakeDriver(t, dir)
	nyc := fakeRegion(t, home, dir, "nyc", "enabled")
	open := func(region string, keys machine.KeySource) *Driver {
		t.Helper()
		return fakeIn(t, home, region, "checks", keys)
	}
	prior := open("nyc", login.api.keys)
	vm, err := prior.Create(ctx, machine.InstanceSpec{Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := prior.IssueKey(ctx, machine.IssueRequest{Name: "runner", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.IssueKey(ctx, machine.IssueRequest{Name: "runner", TTL: time.Hour}); err != nil {
		t.Fatal(err)
	}
	home.mu.Lock()
	home.vms["west"] = &fakeVM{id: "west", name: "dvm-checks--web", status: "destroying"}
	home.mu.Unlock()
	nyc.mu.Lock()
	nyc.vms["other"] = &fakeVM{id: "other", name: "dvm-checks-other--web", status: "stopped"}
	nyc.snapshots["dvm-checks--web"] = &fakeSnapshot{id: "pending", name: "dvm-checks--web", status: "pending", dir: t.TempDir()}
	nyc.snapshots["dvm-checks--orphan"] = &fakeSnapshot{id: "orphan", name: "dvm-checks--orphan", status: "pending", dir: t.TempDir()}
	nyc.mu.Unlock()
	assert := func(d *Driver, want map[string]machine.PoolResource) {
		t.Helper()
		items, err := d.PoolResources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]machine.PoolResource)
		for _, item := range items {
			got[item.ID] = item
		}
		if len(items) != len(want) || !maps.Equal(got, want) {
			t.Fatalf("resources = %+v, want %+v", items, want)
		}
	}
	assert(open("fra", login.api.keys), map[string]machine.PoolResource{
		"west": {Kind: machine.ResourceMachine, ID: "west", Name: "web", ProviderName: "dvm-checks--web", Status: "destroying"},
	})
	// Regional resource inventory also works with a key that cannot list keys.
	assert(open("nyc", machine.StaticKey(key)), map[string]machine.PoolResource{
		vm.ID:     {Kind: machine.ResourceMachine, ID: vm.ID, Name: "web", ProviderName: "dvm-checks--web", Status: "stopped"},
		"pending": {Kind: machine.ResourceSnapshot, ID: "pending", Name: "web", ProviderName: "dvm-checks--web", Status: "pending"},
		"orphan":  {Kind: machine.ResourceSnapshot, ID: "orphan", Name: "orphan", ProviderName: "dvm-checks--orphan", Status: "pending"},
	})
	cleanup := open("nyc", login.api.keys)
	keys, err := cleanup.IssuedKeys(ctx, "")
	if err != nil || len(keys) != 1 || keys[0].ID != key.ID || keys[0].Secret != "" {
		t.Fatalf("issued keys = %+v, error = %v", len(keys), err)
	}
	items, err := cleanup.PoolResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == machine.ResourceSnapshot {
			if err := cleanup.Destroy(ctx, machine.Instance{ID: item.ID, Name: item.Name, Pool: "checks"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := cleanup.RevokeKey(ctx, keys[0]); err != nil {
		t.Fatal(err)
	}
	assert(open("nyc", login.api.keys), nil)
	if keys, err := cleanup.IssuedKeys(ctx, ""); err != nil || len(keys) != 0 {
		t.Fatalf("issued key count after cleanup = %d, error = %v", len(keys), err)
	}
	other := fakeIn(t, home, "nyc", "checks-other", login.api.keys)
	if vm, err := other.Instance(ctx, "web"); err != nil || vm.ID != "other" {
		t.Fatalf("other pool VM = %+v, %v", vm, err)
	}
}
