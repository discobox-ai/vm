package boxd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// TestEgressOf: a machine is fenced to a target only where boxd reports
// exactly what the driver makes. Any other allowlist, an older release's or
// one someone changed, names nothing, and is never read as open.
func TestEgressOf(t *testing.T) {
	const network = "dvm-provider--target"
	none := []string{"none"}
	target := &machine.EgressTo{Pool: "provider", Instance: "target"}
	nothing := &machine.EgressTo{}
	for _, c := range []struct {
		name string
		vm   *boxdapi.GetVmResponse
		want *machine.EgressTo
	}{
		{"open", &boxdapi.GetVmResponse{}, nil},
		{"open, and a target itself", &boxdapi.GetVmResponse{Name: network, Networks: []string{network}}, nil},
		{"a copy of a target, cut short on its network", &boxdapi.GetVmResponse{Name: "dvm-provider--copy", Networks: []string{network}}, nothing},
		{"bare, on a network of someone's own", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{"pool"}}, nil},
		{"the driver's, cut short before its allowlist", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{network}}, nothing},
		{"the driver's", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{network}, EgressAllow: none}, target},
		{"not isolated", &boxdapi.GetVmResponse{Networks: []string{network}, EgressAllow: none}, nothing},
		{"on no network", &boxdapi.GetVmResponse{Isolated: true, EgressAllow: none}, nothing},
		{"on two networks", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{network, "dvm-provider--other"}, EgressAllow: none}, nothing},
		{"on a network of someone's own", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{"pool"}, EgressAllow: none}, nothing},
		{"an older allowlist", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{"pool"}, EgressAllow: []string{"example.com"}}, nothing},
		{"the driver's, with a host added", &boxdapi.GetVmResponse{Isolated: true, Networks: []string{network}, EgressAllow: []string{"example.com"}}, nothing},
	} {
		got := egressOf(c.vm)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s reads as %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestTargetNetworksName: a network names the one target it was made for.
func TestTargetNetworksName(t *testing.T) {
	for _, target := range []machine.EgressTo{{Pool: "p", Instance: "a"}, {Pool: "pool-a", Instance: "b-c"}} {
		if got, ok := networkTarget(targetNetwork(target)); !ok || got != target {
			t.Errorf("%s is on network %q, which names %+v, %t", target, targetNetwork(target), got, ok)
		}
	}
	for _, network := range []string{"", "pool", "dvm-", "dvm-p", "dvm-p--", "dvm---a"} {
		if got, ok := networkTarget(network); ok {
			t.Errorf("network %q names %+v", network, got)
		}
	}
}

// machineOf is a VM's machine as the fake holds it.
func (f *fakeAPI) machineOf(t *testing.T, inst machine.Instance) fakeVM {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	return fakeVM{isolated: v.isolated, networks: slices.Clone(v.networks), egress: slices.Clone(v.egress), egressAtSettle: slices.Clone(v.egressAtSettle)}
}

// TestFencedInstances: a fenced VM's machine is isolated, on its target's
// network alone, with no host allowed before anything else is done to it,
// fresh and from a committed VM. Its target, of another pool, joins the
// network beside its own. A machine boxd does not report fenced as asked is
// destroyed, and Create fails with boxd's error where it gave one.
func TestFencedInstances(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	theirs := fakeKeyed(t, fake, "provider", d.api.keys)
	target := fencedTarget(t, theirs)
	fake.mu.Lock()
	fake.vms[target.ID].networks = []string{"theirs"}
	fake.mu.Unlock()
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	to := machine.EgressTo{Pool: "provider", Instance: "target"}
	const network = "dvm-provider--target"
	none := []string{"none"}
	for name, from := range map[string]*machine.Instance{"fresh": nil, "copy": &base} {
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, From: from, Egress: &to})
		if err != nil {
			t.Fatal(err)
		}
		v := fake.machineOf(t, inst)
		if !v.isolated || !slices.Equal(v.networks, []string{network}) || !slices.Equal(v.egress, none) || !slices.Equal(v.egressAtSettle, none) {
			t.Errorf("%s: isolated %t, networks %q, allowlist %q, and %q when it was settled", name, v.isolated, v.networks, v.egress, v.egressAtSettle)
		}
		if got, err := d.Instance(ctx, name); err != nil || got.Egress == nil || *got.Egress != to {
			t.Errorf("%s: reports %+v, %v, want %s", name, got.Egress, err, to)
		}
	}
	if v := fake.machineOf(t, target); v.isolated || !slices.Equal(v.networks, []string{"theirs", network}) || len(v.egress) != 0 {
		t.Errorf("the target is isolated %t, on networks %q, with allowlist %q", v.isolated, v.networks, v.egress)
	}

	for name, set := range map[string]func(bool){"ignored": fake.egressIgnored.Store, "refused": fake.egressRefused.Store} {
		for _, from := range []*machine.Instance{nil, &base} {
			set(true)
			_, err := d.Create(ctx, machine.InstanceSpec{Name: "leaky", From: from, Egress: &to})
			set(false)
			if err == nil || name == "refused" && status.Code(err) != codes.Unavailable {
				t.Fatalf("a machine whose allowlist boxd %s, from %v: %v", name, from != nil, err)
			}
			if _, err := d.Instance(ctx, "leaky"); !errors.Is(err, machine.ErrNotFound) {
				t.Fatalf("a machine whose allowlist boxd %s, from %v, was left: %v", name, from != nil, err)
			}
		}
	}

	// A copy is on no network but its own fence's, though boxd restores it on
	// the networks of the machine committed: neither a fenced VM's, whose
	// target it would reach, nor a target's, whose fenced VMs would reach it.
	copied, err := d.Instance(ctx, "copy")
	if err != nil {
		t.Fatal(err)
	}
	fenced, err := d.Commit(ctx, copied)
	if err != nil {
		t.Fatal(err)
	}
	near := fencedTarget(t, d)
	toNear := machine.EgressTo{Pool: "default", Instance: near.Name}
	for name, egress := range map[string]*machine.EgressTo{"opened": nil, "again": &to, "moved": &toNear} {
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, From: &fenced, Egress: egress})
		if err != nil {
			t.Fatal(err)
		}
		v := fake.machineOf(t, inst)
		if egress == nil {
			if inst.Egress != nil || len(v.networks) != 0 || len(v.egress) != 0 {
				t.Errorf("an open copy of a fenced VM is fenced to %+v, on networks %q, with allowlist %q", inst.Egress, v.networks, v.egress)
			}
		} else if inst.Egress == nil || *inst.Egress != *egress || !slices.Equal(v.networks, []string{targetNetwork(*egress)}) {
			t.Errorf("a copy fenced to %s is fenced to %+v, on networks %q", egress, inst.Egress, v.networks)
		}
	}
	provided, err := d.Commit(ctx, near)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "twin", From: &provided})
	if err != nil {
		t.Fatal(err)
	}
	if v := fake.machineOf(t, inst); len(v.networks) != 0 {
		t.Errorf("a copy of a target is on networks %q", v.networks)
	}
	fake.networksIgnored.Store(true)
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "closed", From: &provided})
	fake.networksIgnored.Store(false)
	if err == nil {
		t.Error("a copy boxd left on its snapshot's networks was made")
	}

	bare, err := theirs.Create(ctx, machine.InstanceSpec{Name: "bare", Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "lost", Egress: &machine.EgressTo{Pool: "provider", Instance: bare.Name}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("fenced to a bare VM, which boxd peers with no fenced one: %v, want ErrUnsupported", err)
	}
}

// TestAStartRefusesAVMCutShortOfItsFence: a machine a Create left isolated and
// on its target's network, with no allowlist, reads as fenced to nothing and
// is never booted, while one that has any allowlist is.
func TestAStartRefusesAVMCutShortOfItsFence(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &machine.EgressTo{Instance: target.Name}})
	if err != nil {
		t.Fatal(err)
	}
	start := func(allow []string) error {
		t.Helper()
		fake.mu.Lock()
		fake.vms[inst.ID].egress = allow
		fake.mu.Unlock()
		inst, err := d.Instance(ctx, inst.Name)
		if err != nil {
			t.Fatal(err)
		}
		if inst.Egress == nil || *inst.Egress != (machine.EgressTo{}) {
			t.Errorf("with allowlist %q it reads as fenced to %+v, want nothing", allow, inst.Egress)
		}
		m, err := d.Start(ctx, inst, machine.BootOptions{})
		if err != nil {
			return err
		}
		return m.Kill(ctx)
	}
	if err := start(nil); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Errorf("start of a VM cut short of its fence: %v", err)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Errorf("after the refused start it is %v, %v, want stopped", state, err)
	}
	if err := start([]string{"example.com"}); err != nil {
		t.Errorf("start of a VM with an older release's allowlist: %v", err)
	}
}

// TestAStartJoinsTheTargetMadeAgain: a target made again under its name is
// another machine, on no network of the fence's, and the fenced VM's next
// start puts it there. One that is gone leaves the VM fenced, and it starts.
func TestAStartJoinsTheTargetMadeAgain(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &machine.EgressTo{Instance: "target"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, target); err != nil {
		t.Fatal(err)
	}
	start := func(when string) {
		t.Helper()
		// Read as the engine does before each start.
		inst, err := d.Instance(ctx, inst.Name)
		if err != nil {
			t.Fatal(err)
		}
		m, err := d.Start(ctx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start with its target %s: %v", when, err)
		}
		if err := m.Kill(ctx); err != nil {
			t.Fatal(err)
		}
	}
	start("gone")
	again := fencedTarget(t, d)
	if v := fake.machineOf(t, again); len(v.networks) != 0 {
		t.Fatalf("a target made again starts on networks %q", v.networks)
	}
	start("made again")
	if v := fake.machineOf(t, again); !slices.Equal(v.networks, []string{"dvm-default--target"}) {
		t.Fatalf("after the start the target made again is on networks %q", v.networks)
	}
	if v := fake.machineOf(t, inst); !v.isolated || !slices.Equal(v.egress, []string{"none"}) || !strings.HasSuffix(v.networks[0], "--target") {
		t.Fatalf("after the starts the VM is isolated %t, on %q, with allowlist %q", v.isolated, v.networks, v.egress)
	}
}
