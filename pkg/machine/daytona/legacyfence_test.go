package daytona

import (
	"errors"
	"net/http"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// legacyRules are what an earlier release wrote for a VM that could reach
// its allowed hosts alone.
var legacyRules = networkRules{BlockAll: true, AllowDomains: []string{"example.com"}, AllowCIDRs: []string{"10.0.0.0/8"}}

// fenceAsBefore gives a stopped VM's sandbox the policy an earlier release
// did.
func fenceAsBefore(f *fakeAPI, id string) {
	f.set(id, func(s *fakeSandbox) {
		rules := legacyRules
		s.desired, s.applied, s.rev = &rules, &rules, 1
	})
}

// policyOf is the rules a sandbox was asked for and those it applies.
func policyOf(f *fakeAPI, id string) (desired, applied *networkRules) {
	f.set(id, func(s *fakeSandbox) { desired, applied = s.desired, s.applied })
	return desired, applied
}

// TestEveryPolicyReadsAsFencedToNothing: Daytona holds no fence to one
// instance, so any policy that restricts a VM is an earlier release's, and
// the VM is never reported open.
func TestEveryPolicyReadsAsFencedToNothing(t *testing.T) {
	for _, r := range []*networkRules{
		{BlockAll: true},
		{BlockAll: true, AllowDomains: []string{"example.com"}},
		{BlockAll: true, AllowCIDRs: []string{"0.0.0.0/0"}},
		{AllowCIDRs: []string{"10.0.0.0/8"}},
	} {
		if got := egressOf(r); got == nil || *got != (machine.EgressTo{}) {
			t.Errorf("%s reads as %+v, want fenced to nothing", r, got)
		}
	}
	for _, r := range []*networkRules{nil, {}} {
		if got := egressOf(r); got != nil {
			t.Errorf("no rules read as %+v, want open", got)
		}
	}
}

// TestALegacyFenceIsKept: a VM an earlier release fenced is reported fenced
// to nothing, keeps its policy through a start, a stop, and a commit, and
// never opens.
func TestALegacyFenceIsKept(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	fenceAsBefore(f, inst.ID)
	kept := func(when string, inst machine.Instance) {
		t.Helper()
		found, err := d.Instance(ctx, "a")
		if err != nil || found.Egress == nil || *found.Egress != (machine.EgressTo{}) {
			t.Fatalf("%s: %+v, %v, want it fenced to nothing", when, found.Egress, err)
		}
		if desired, _ := policyOf(f, inst.ID); !sameRules(desired, &legacyRules) {
			t.Fatalf("%s: Daytona holds %s, want %s", when, desired, &legacyRules)
		}
	}
	kept("as it was left", inst)
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kept("started", inst)
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.ID == inst.ID {
		t.Fatal("the commit kept the sandbox")
	}
	kept("committed", committed)
}

// TestACopyOfALegacyFenceIsOpen: a fork holds its source's policy, and a VM
// made from another asks for none, so its policy is cleared. A create whose
// policy Daytona will not clear fails with Daytona's error and leaves
// nothing.
func TestACopyOfALegacyFenceIsOpen(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	src, err := d.Create(ctx, machine.InstanceSpec{Name: "src"})
	if err != nil {
		t.Fatal(err)
	}
	if src, err = d.Commit(ctx, src); err != nil {
		t.Fatal(err)
	}
	fenceAsBefore(f, src.ID)

	f.mu.Lock()
	f.refuseNetwork = true
	f.mu.Unlock()
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "lost", From: &src})
	if apiErr, ok := errors.AsType[*apiError](err); !ok || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("a create whose policy is not cleared: %v, want Daytona's error", err)
	}
	if _, err := d.Instance(ctx, "lost"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("the create that failed left its VM: %v", err)
	}
	f.mu.Lock()
	f.refuseNetwork = false
	f.mu.Unlock()

	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &src, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if desired, applied := policyOf(f, inst.ID); inst.Egress != nil || !desired.open() || !applied.open() {
		t.Fatalf("the copy is fenced %+v, asked for %s and applying %s, want it open", inst.Egress, desired, applied)
	}
	if desired, _ := policyOf(f, src.ID); !sameRules(desired, &legacyRules) {
		t.Fatalf("the copy changed its source's policy to %s", desired)
	}
}

// TestAStartWaitsForALegacyFence: a sandbox just started reads running while
// its policy is still pending, with an error naming what it waits for (Dec
// 8, 2026). That is a policy on its way, and the start waits for it. One
// that Daytona failed to apply fails the start, and the VM is not left
// running.
func TestAStartWaitsForALegacyFence(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	fenceAsBefore(f, inst.ID)
	f.set(inst.ID, func(s *fakeSandbox) { s.booting = 4 })
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatalf("start while the policy waits for the boot: %v", err)
	}
	left := 0
	f.set(inst.ID, func(s *fakeSandbox) { left = s.booting })
	if left != 0 {
		t.Errorf("the start returned with %d pending reads still to come", left)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	f.set(inst.ID, func(s *fakeSandbox) { s.failed = "apply failed" })
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err == nil {
		t.Fatal("a VM whose policy was not applied was started")
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Fatalf("after a start that failed: %v, %v, want stopped", state, err)
	}
}
