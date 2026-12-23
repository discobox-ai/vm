package boxd

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		{"the driver's, left by a commit that failed on its copies' network too", &boxdapi.GetVmResponse{Name: "dvm-default--box", Isolated: true, Networks: []string{network, "cpy-default--box"}, EgressAllow: none}, target},
		{"open, left by a commit that failed", &boxdapi.GetVmResponse{Name: "dvm-default--box", Networks: []string{"cpy-default--box"}}, nil},
		{"a copy, cut short before its allowlist", &boxdapi.GetVmResponse{Name: "dvm-default--copy", Networks: []string{"cpy-default--box"}}, nothing},
		{"a copy, cut short after its allowlist", &boxdapi.GetVmResponse{Name: "dvm-default--copy", Isolated: true, Networks: []string{"cpy-default--box"}, EgressAllow: none}, nothing},
		{"a copy of a fenced VM, cut short after its allowlist", &boxdapi.GetVmResponse{Name: "dvm-default--copy", Isolated: true, Networks: []string{network, "cpy-default--box"}, EgressAllow: none}, nothing},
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
	defer func(limit time.Duration) { writeShows = limit }(writeShows)
	writeShows = time.Second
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

	isolated, err := theirs.Create(ctx, machine.InstanceSpec{Name: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "lost", Egress: &machine.EgressTo{Pool: "provider", Instance: isolated.Name}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("fenced to an isolated VM, which boxd peers with no fenced one: %v, want ErrUnsupported", err)
	}
}

// TestAFenceThatReadsBackEmpty: an allowlist boxd reports only on a later
// read still fences the VM.
func TestAFenceThatReadsBackEmpty(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	target := fencedTarget(t, d)
	fake.staleReads.Store(2)
	to := machine.EgressTo{Pool: target.Pool, Instance: target.Name}
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "box", Egress: &to})
	if err != nil {
		t.Fatalf("Create, with two empty read-backs: %v", err)
	}
	if inst.Egress == nil || *inst.Egress != to {
		t.Errorf("fenced to %+v, want %s", inst.Egress, to)
	}
}

// TestALostFenceWriteIsMadeAgain: a write of the allowlist or the networks
// that boxd answers and does not keep is made again, and the VM is fenced.
func TestALostFenceWriteIsMadeAgain(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	to := machine.EgressTo{Pool: target.Pool, Instance: target.Name}
	// The first VM fenced to a target puts it on its network, a write of its
	// own that must not be the one lost.
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "first", Egress: &to}); err != nil {
		t.Fatal(err)
	}
	// Only a restore's networks are written: a fresh VM is made on them.
	for name, write := range map[string]*atomic.Int32{"allowlist": &fake.egressLost, "networks": &fake.networksLost} {
		write.Store(1)
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, From: &base, Egress: &to})
		if err != nil {
			t.Errorf("Create, with the first write of the %s lost: %v", name, err)
			continue
		}
		v := fake.machineOf(t, inst)
		if !slices.Equal(v.networks, []string{targetNetwork(to)}) || !slices.Equal(v.egress, nothingAllowed) {
			t.Errorf("%s: on networks %q, with allowlist %q", name, v.networks, v.egress)
		}
	}

	// A fence that never shows fails the create, saying what boxd had and why
	// writing it again failed.
	defer func(limit, again time.Duration) { writeShows, writeAgain = limit, again }(writeShows, writeAgain)
	writeShows, writeAgain = time.Second, 100*time.Millisecond
	fake.egressLost.Store(1)
	fake.egressRefusedAgain.Store(true)
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "never", Egress: &to})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "with egress []") {
		t.Errorf("Create, with its allowlist lost and then refused: %v", err)
	}
	if _, err := d.Instance(ctx, "never"); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("the VM was left: %v", err)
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

// TestACopyCutShortNeverBootsOpen: a create from a committed VM that ends once
// boxd restores the snapshot leaves a machine with no allowlist, whatever the
// VM committed was: open, bare, a target, or fenced to a VM of the copy's own
// name. Each reads as fenced to nothing, and neither Start nor Commit runs it,
// and no VM is fenced to one. One that ends a call later, with its allowlist
// set, reads as fenced to nothing too, and not to a VM it was not fenced to.
func TestACopyCutShortNeverBootsOpen(t *testing.T) {
	d, _ := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	api, err := d.api.API(ctx)
	if err != nil {
		t.Fatal(err)
	}
	create := func(spec machine.InstanceSpec) machine.Instance {
		t.Helper()
		inst, err := d.Create(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	// Targets have to hold the account, so these are made with it, and
	// "bare" without.
	targets := holdsAccount(d)
	createTarget := func(name string) machine.Instance {
		t.Helper()
		inst, err := targets.Create(ctx, machine.InstanceSpec{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	target := createTarget("target")
	other := createTarget("other")
	sources := []machine.Instance{
		createTarget("plain"),
		create(machine.InstanceSpec{Name: "bare"}),
		create(machine.InstanceSpec{Name: "fenced", Egress: &machine.EgressTo{Instance: "target"}}),
		other,
		target,
	}
	create(machine.InstanceSpec{Name: "to-other", Egress: &machine.EgressTo{Instance: "other"}})
	for _, source := range sources {
		if _, err := d.Commit(ctx, source); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := d.Instance(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, committed); err != nil {
		t.Fatal(err)
	}
	copies := map[string]string{"plain": "copy-plain", "bare": "copy-bare", "fenced": "target", "other": "copy-other"}
	for source, name := range copies {
		made, err := api.CreateVmFromSnapshot(ctx, &boxdapi.CreateVmFromSnapshotRequest{Snapshot: d.machineName(source), Name: d.machineName(name)})
		if err != nil {
			t.Fatal(err)
		}
		if err := powerOff(ctx, api, made.GetVmId()); err != nil {
			t.Fatal(err)
		}
		inst, err := d.Instance(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if inst.Egress == nil || *inst.Egress != (machine.EgressTo{}) {
			t.Errorf("a cut-short copy of %s reads as fenced to %+v, want nothing", source, inst.Egress)
		}
		if _, err := d.Start(ctx, inst, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "cut short") {
			t.Errorf("start of a cut-short copy of %s: %v", source, err)
		}
		if _, err := d.Commit(ctx, inst); err == nil || !strings.Contains(err.Error(), "cut short") {
			t.Errorf("commit of a cut-short copy of %s: %v", source, err)
		}
		if _, err := d.Create(ctx, machine.InstanceSpec{Name: "near", Egress: &machine.EgressTo{Instance: name}}); err == nil {
			t.Errorf("a VM was fenced to a cut-short copy of %s", source)
		} else if source != "bare" && source != "fenced" && !errors.Is(err, errUnfinished) {
			t.Errorf("fenced to a cut-short copy of %s: %v", source, err)
		}
		if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
			t.Errorf("the refused copy of %s is %v, %v, want stopped", source, state, err)
		}
	}
	for source := range copies {
		name := "late-" + source
		made, err := api.CreateVmFromSnapshot(ctx, &boxdapi.CreateVmFromSnapshotRequest{Snapshot: d.machineName(source), Name: d.machineName(name), Isolated: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.SetVmEgressAllow(ctx, &boxdapi.SetVmEgressAllowRequest{Vm: made.GetVmId(), Entries: nothingAllowed}); err != nil {
			t.Fatal(err)
		}
		if inst, err := d.Instance(ctx, name); err != nil || inst.Egress == nil || *inst.Egress != (machine.EgressTo{}) {
			t.Errorf("a copy of %s cut short after its allowlist reads as fenced to %+v, %v, want nothing", source, inst.Egress, err)
		}
	}
	plain, err := d.Instance(ctx, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if inst := create(machine.InstanceSpec{Name: "whole", From: &plain}); inst.Egress != nil {
		t.Errorf("a copy that was made whole is fenced to %+v", inst.Egress)
	}
}

// TestACommitKeepsItsCopiesMarked: a create fenced to a VM while that VM is
// committed writes its networks from what they were before, and the snapshot
// still marks its copies.
func TestACommitKeepsItsCopiesMarked(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	base, err := d.Create(ctx, machine.InstanceSpec{Name: "base"})
	if err != nil {
		t.Fatal(err)
	}
	own := targetNetwork(machine.EgressTo{Pool: base.Pool, Instance: base.Name})
	fake.mu.Lock()
	fake.onStart = func(v *fakeVM) { v.networks = []string{own} }
	fake.mu.Unlock()
	if _, err := d.Commit(ctx, base); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got := fake.snapshots[d.machineName("base")].networks; !slices.Contains(got, copyNetwork(d.machineName("base"))) {
		t.Errorf("the snapshot's machine was on networks %q, which mark no copy", got)
	}
}

// TestAReadBehindAWriteIsNotTakenForIt: boxd answers a read with what a machine
// had before the last write, for a moment. A commit, an open copy, a copy
// fenced, and a fresh fenced VM are all made, and hold what was written.
func TestAReadBehindAWriteIsNotTakenForIt(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	fake.staleReads.Store(2)
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	to := &machine.EgressTo{Pool: target.Pool, Instance: target.Name}
	for name, spec := range map[string]machine.InstanceSpec{
		"open":   {From: &base},
		"copy":   {From: &base, Egress: to},
		"fenced": {Egress: to},
	} {
		spec.Name = name
		inst, err := d.Create(ctx, spec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		v := fake.machineOf(t, inst)
		if spec.Egress == nil {
			if inst.Egress != nil || len(v.networks) != 0 || len(v.egress) != 0 {
				t.Errorf("%s is fenced to %+v, on networks %q, with allowlist %q", name, inst.Egress, v.networks, v.egress)
			}
		} else if inst.Egress == nil || *inst.Egress != *to || !slices.Equal(v.networks, []string{targetNetwork(*to)}) || !slices.Equal(v.egress, nothingAllowed) {
			t.Errorf("%s is fenced to %+v, on networks %q, with allowlist %q", name, inst.Egress, v.networks, v.egress)
		}
	}
}

// TestAStartOfAListedVMChecksItsFence: a list reports no fence, so a start of
// a listed VM reads the fence from the machine: it joins a target made again
// under its name, and refuses a VM cut short of its fence.
func TestAStartOfAListedVMChecksItsFence(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	box, err := d.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &machine.EgressTo{Instance: target.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, target); err != nil {
		t.Fatal(err)
	}
	again := fencedTarget(t, d)
	listed := func() machine.Instance {
		t.Helper()
		all, err := d.Instances(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(inst machine.Instance) bool { return inst.ID == box.ID })
		if i < 0 || all[i].Egress != nil {
			t.Fatalf("the fenced VM is listed %+v, want it with no fence", all)
		}
		return all[i]
	}
	m, err := d.Start(ctx, listed(), machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if v := fake.machineOf(t, again); !slices.Equal(v.networks, []string{targetNetwork(*box.Egress)}) {
		t.Errorf("after the start the target made again is on networks %q", v.networks)
	}
	fake.mu.Lock()
	fake.vms[box.ID].egress = nil
	fake.mu.Unlock()
	if _, err := d.Start(ctx, listed(), machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Errorf("start of a listed VM cut short of its fence: %v", err)
	}
	if state, err := d.State(ctx, box); err != nil || state != machine.StateStopped {
		t.Errorf("after the refused start it is %v, %v, want stopped", state, err)
	}
}

// TestAStartFindsTheFenceOfAMachineGetVmDoesNot: boxd's GetVm has answered
// NotFound for a machine just made, which the listing still has, so the
// fence is read there and the start goes on.
func TestAStartFindsTheFenceOfAMachineGetVmDoesNot(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	box, err := d.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &machine.EgressTo{Instance: target.Name}})
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.vms[box.ID].found = false
	fake.vms[box.ID].egress = nil
	fake.mu.Unlock()
	fake.unseen.Store(1)
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Errorf("start of a VM cut short that GetVm does not find: %v", err)
	}
	fake.mu.Lock()
	fake.vms[box.ID].found = false
	fake.vms[box.ID].egress = slices.Clone(nothingAllowed)
	fake.mu.Unlock()
	fake.unseen.Store(1)
	m, err := d.Start(ctx, box, machine.BootOptions{})
	if err != nil {
		t.Fatalf("start of a VM that GetVm does not find: %v", err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestAStartLeavesATargetBeingMade: a fenced VM starts while its target, made
// again under its name, is still on its snapshot's networks, and they are left
// for the target's own create to replace.
func TestAStartLeavesATargetBeingMade(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	target := fencedTarget(t, d)
	box, err := d.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &machine.EgressTo{Instance: target.Name}})
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	unfinished := []string{"cpy-default--base"}
	fake.vms[target.ID].networks = unfinished
	fake.mu.Unlock()
	m, err := d.Start(ctx, box, machine.BootOptions{})
	if err != nil {
		t.Fatalf("start of a VM whose target is being made: %v", err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if v := fake.machineOf(t, target); !slices.Equal(v.networks, unfinished) {
		t.Errorf("the start left the target on networks %q, want %q", v.networks, unfinished)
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
