package boxd

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A member is isolated on the pool's network alone, fenced to none, with
// its default proxy closed; its host, not isolated, is put on the pool's
// network beside its own; and the member reaches it at its .boxd name (ADR
// 26-12-01-532 §4).
func TestAMemberPeersWithItsHostAlone(t *testing.T) {
	provider, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	provider.pool = "provider"
	host, err := provider.Create(ctx, machine.InstanceSpec{Name: "pool1", Networks: []string{"legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Destroy(context.Background(), host) })
	d := fakeKeyed(t, fake, "pool1", machine.StaticKey(machine.Key{Driver: "boxd", Secret: fakeSession}))
	d.host = &machine.PoolHost{Pool: "provider", Name: "pool1"}
	if caps := d.Capabilities(); !caps.HoldsMember(machine.Linux) || !caps.HostAccount {
		t.Fatalf("boxd holds linux members, and its host holds the account; it reports %v and %t", caps.Members, caps.HostAccount)
	}

	for name, spec := range map[string]machine.InstanceSpec{
		"networks": {Name: "m0", Networks: []string{"n"}},
		"a fence":  {Name: "m0", Egress: &machine.Egress{}},
		"a strip":  {Name: "m0", Bare: true},
		"ingress":  {Name: "m0", URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn}}},
		"no pool":  {Name: "m0", URLs: machine.URLRequests{Pool: machine.URLRequest{Mode: machine.URLOff}}},
	} {
		if _, err := d.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("a member's create that names %s: %v, not ErrUnsupported", name, err)
		}
	}

	fake.mu.Lock()
	untouched := slices.Equal(fake.vms[host.ID].networks, []string{"legacy"})
	fake.mu.Unlock()
	if !untouched {
		t.Error("a member's create that was refused changed its host's networks")
	}

	m, err := d.Create(ctx, machine.InstanceSpec{Name: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), m) })
	network := "dvm-pool1--host"
	if !m.Bare || !slices.Equal(m.Networks, []string{network}) || m.Egress == nil || len(m.Egress.Allow) != 0 {
		t.Errorf("a member is %+v: not bare on %s alone, fenced to none", m, network)
	}
	fake.mu.Lock()
	mv, hv := fake.vms[m.ID], fake.vms[host.ID]
	closedProxy := mv.proxyLocked && mv.proxyPort == closedPort
	hostNetworks := slices.Clone(hv.networks)
	fake.mu.Unlock()
	if !closedProxy {
		t.Error("a member's default proxy is not closed: the internet reaches it")
	}
	if !slices.Equal(hostNetworks, []string{"legacy", network}) {
		t.Errorf("the host's networks are %q, not its own and the pool's", hostNetworks)
	}

	reach, err := d.Reach(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if want := (machine.Reach{URL: "http://dvm-provider--pool1.boxd:7302"}); reach != want {
		t.Errorf("a member's reach is %+v, not %+v", reach, want)
	}

	// A second member leaves the host's networks as they are.
	m2, err := d.Create(ctx, machine.InstanceSpec{Name: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), m2) })
	fake.mu.Lock()
	hostNetworks = slices.Clone(fake.vms[host.ID].networks)
	fake.mu.Unlock()
	if !slices.Equal(hostNetworks, []string{"legacy", network}) {
		t.Errorf("a second member left the host on %q", hostNetworks)
	}

	// A VM of the pool made before it had its host is not held by the
	// boundary, and is handed no reach.
	before := fakeKeyed(t, fake, "pool1", machine.StaticKey(machine.Key{Driver: "boxd", Secret: fakeSession}))
	old, err := before.Create(ctx, machine.InstanceSpec{Name: "old"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Destroy(context.Background(), old) })
	if _, err := d.Reach(ctx, old); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("the reach of a VM the boundary does not hold: %v, not ErrUnsupported", err)
	}
	open, err := before.Create(ctx, machine.InstanceSpec{Name: "open", Bare: true, Networks: []string{network}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Destroy(context.Background(), open) })
	if _, err := d.Reach(ctx, open); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("the reach of a VM bare on the pool's network with its egress open: %v, not ErrUnsupported", err)
	}

	if _, err := d.Reach(ctx, machine.Instance{Name: "nobody"}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("the reach of no member: %v, not ErrNotFound", err)
	}
	if _, err := provider.Reach(ctx, host); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("the reach of a VM of a pool with no host: %v, not ErrUnsupported", err)
	}

	bare, err := provider.Create(ctx, machine.InstanceSpec{Name: "pool2", Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Destroy(context.Background(), bare) })
	d.host = &machine.PoolHost{Pool: "provider", Name: "pool2"}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "m3"}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a member of a bare host: %v, not ErrUnsupported", err)
	}
	d.host = &machine.PoolHost{Pool: "provider", Name: "gone"}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "m3"}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a member with no host: %v, not ErrNotFound", err)
	}
}
