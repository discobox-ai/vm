package boat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/machine"
)

func fencedDriver(t *testing.T) (*fakeAPI, *Driver) {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	return f, f.driver(t, "p")
}

// netOf is the fake's policy of a sandbox, by ID.
func (f *fakeAPI) netOf(id string) fakeNet {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id {
			return s.net
		}
	}
	return fakeNet{}
}

// Fences are on unless networkControls is set false, and then the driver
// holds none: it refuses one at a create and in SetEgress, and sends no
// policy.
func TestFencesAreOnUnlessNetworkControlsIsFalse(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	if caps := f.driver(t, "p").Capabilities(); len(caps.Egress) == 0 {
		t.Fatal("no fences with networkControls absent; want them on")
	}
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `","networkControls":false}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	if caps := d.Capabilities(); len(caps.Egress) != 0 {
		t.Fatalf("capabilities hold fences %v without networkControls", caps.Egress)
	}
	_, err = d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
	if !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a fenced create without networkControls: %v, want ErrUnsupported", err)
	}
	if _, err := d.SetEgress(context.Background(), machine.Instance{Name: "vm"}, machine.Egress{}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("SetEgress without networkControls: %v, want ErrUnsupported", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sandboxes) != 0 || f.netPuts != 0 {
		t.Fatalf("made %d sandboxes and %d policies", len(f.sandboxes), f.netPuts)
	}
}

// With it, the fences are Boat's deny and allow, never close-dns, which an
// allow list of addresses does not give.
func TestNetworkControlsHoldNoneAndAllow(t *testing.T) {
	_, d := fencedDriver(t)
	if got := d.Capabilities().Egress; !slices.Equal(got, []machine.EgressFence{machine.EgressNone, machine.EgressAllow}) {
		t.Fatalf("fences %v, want none and allow", got)
	}
	_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}, CloseDNS: true}})
	if !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a fence closing DNS: %v, want ErrUnsupported", err)
	}
	many := make([]string, maxAllow+1)
	for i := range many {
		many[i] = "example.com"
	}
	if _, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: many}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a fence of %d entries: %v, want ErrUnsupported", len(many), err)
	}
}

// A fenced create returns with the fence enforced, and reports it while it
// runs and once it is stopped.
func TestAFencedCreateReturnsEnforced(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(inst.ID); n.mode != netAllow || n.stale {
		t.Fatalf("after create the policy is %+v, want allow, enforced", n)
	}
	if inst.Egress == nil || !slices.Equal(inst.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("create reports the fence %+v", inst.Egress)
	}
	stop(ctx, t, d, inst)
	if got, err := d.Instance(ctx, "vm"); err != nil || got.Egress == nil || !slices.Equal(got.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("stopped, the VM reports %+v: %v", got.Egress, err)
	}
}

// SetEgress replaces a running VM's fence in place and returns it
// enforced; a stopped VM's is saved, and Start waits for it to be applied.
func TestSetEgressRunningAndStopped(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Egress != nil {
		t.Fatalf("an unfenced create reports %+v", inst.Egress)
	}
	got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.org"}})
	if err != nil || !slices.Equal(got.Allow, []string{"example.org"}) {
		t.Fatalf("SetEgress on a running VM: %+v, %v", got, err)
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatalf("SetEgress returned with the policy not enforced: %+v", n)
	}
	stop(ctx, t, d, inst)
	if got, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil || len(got.Allow) != 0 {
		t.Fatalf("SetEgress on a stopped VM: %+v, %v", got, err)
	}
	if n := f.netOf(inst.ID); n.mode != netDeny || !n.stale {
		t.Fatalf("a stopped VM's new policy is %+v, want deny, pending", n)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatalf("Start returned with the policy not enforced: %+v", n)
	}
	if got, err := d.Instance(ctx, "vm"); err != nil || got.Egress == nil || len(got.Egress.Allow) != 0 {
		t.Fatalf("the VM reports %+v: %v, want an empty fence", got.Egress, err)
	}
}

// A commit writes no policy: the committed VM keeps the VM's fence, and a
// copy holds its own spec's, or none (sent environment, since the
// committed VM holds a fence of its own).
func TestACommitKeepsTheFenceAndACopyHoldsItsOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	puts := f.netPuts
	f.mu.Unlock()
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.Egress == nil || len(committed.Egress.Allow) != 0 {
		t.Fatalf("the committed VM holds %+v, want the VM's empty fence", committed.Egress)
	}
	f.mu.Lock()
	if f.netPuts != puts {
		t.Errorf("a commit wrote %d policies", f.netPuts-puts)
	}
	f.mu.Unlock()
	fenced, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed, Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	if fenced.Egress == nil || !slices.Equal(fenced.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("a fenced copy holds %+v", fenced.Egress)
	}
	open, err := d.Create(ctx, machine.InstanceSpec{Name: "open", From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	if open.Egress != nil {
		t.Fatalf("an unfenced copy holds %+v", open.Egress)
	}
}

// Review item 1: with fences on by default, VMs that never had a fence
// commit and copy on a plan without network controls, and with a key
// without network.write, and no policy is written or sent.
func TestUnfencedVMsCommitAndCopyWithoutAPolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	for _, refusal := range []string{"plan", "key"} {
		f, d := fencedDriver(t)
		f.mu.Lock()
		f.noNetworkPlan = refusal == "plan"
		f.noNetworkWrite = refusal == "key"
		f.mu.Unlock()
		ctx := context.Background()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
		if err != nil {
			t.Fatalf("%s: %v", refusal, err)
		}
		committed, err := d.Commit(ctx, inst)
		if err != nil {
			t.Fatalf("commit with no network %s: %v", refusal, err)
		}
		if _, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed}); err != nil {
			t.Fatalf("a copy with no network %s: %v", refusal, err)
		}
		f.mu.Lock()
		if f.netPuts != 0 || f.netSends != 0 {
			t.Errorf("no network %s: wrote %d policies and sent %d", refusal, f.netPuts, f.netSends)
		}
		f.mu.Unlock()
	}
}

// From the second review: where the account's environment sets a policy,
// a VM with no fence follows it. Its create, commit and copy succeed, it
// reads unfenced (its fence is its spec's), and a copy of a fenced VM
// is sent environment and follows it too.
func TestAnUnfencedVMFollowsItsEnvironmentsPolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	f.mu.Lock()
	f.envPolicy = &networkPolicy{Mode: netAllow, Allow: []string{"example.com"}}
	f.mu.Unlock()
	ctx := context.Background()
	plain, err := d.Create(ctx, machine.InstanceSpec{Name: "plain", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatalf("an unfenced create under an environment policy: %v", err)
	}
	if plain.Egress != nil {
		t.Fatalf("an unfenced VM reads %+v, want none of its own", plain.Egress)
	}
	stop(ctx, t, d, plain)
	committed, err := d.Commit(ctx, plain)
	if err != nil {
		t.Fatalf("commit under an environment policy: %v", err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed}); err != nil {
		t.Fatalf("an unfenced copy under an environment policy: %v", err)
	}
	fenced, err := d.Create(ctx, machine.InstanceSpec{Name: "fenced", Egress: &machine.Egress{}})
	if err != nil {
		t.Fatal(err)
	}
	fc, err := d.Commit(ctx, fenced)
	if err != nil {
		t.Fatal(err)
	}
	open, err := d.Create(ctx, machine.InstanceSpec{Name: "open", From: &fc})
	if err != nil {
		t.Fatalf("an unfenced copy of a fenced VM under an environment policy: %v", err)
	}
	if open.Egress != nil {
		t.Fatalf("an unfenced copy of a fenced VM reads %+v", open.Egress)
	}
	if n := f.netOf(open.ID); n.own {
		t.Fatalf("the copy holds a policy of its own %+v, want its environment's", n)
	}
}

// Review item 2: a commit cut short after the old sandbox is deleted
// leaves the fork the VM, and the fork holds the VM's fence.
func TestACommitCutShortLeavesTheVMFenced(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.readsFailAfterDelete = 1
	f.mu.Unlock()
	_, _ = d.Commit(ctx, inst)
	f.mu.Lock()
	f.readsFailAfterDelete = 0
	live := 0
	for _, s := range f.sandboxes {
		if s.deleted.IsZero() && s.labels[labelInstance] == "vm" {
			live++
			if s.net.mode != netDeny {
				t.Errorf("sandbox %s of the VM holds %q, want deny", s.id, s.net.mode)
			}
		}
	}
	f.mu.Unlock()
	if live == 0 {
		t.Fatal("the VM has no sandbox")
	}
	got, err := d.Instance(ctx, "vm")
	if err != nil || got.Egress == nil || len(got.Egress.Allow) != 0 {
		t.Fatalf("the VM reads %+v, %v; want its empty fence", got.Egress, err)
	}
}

// Review item 3: only enforced counts for a fence. A status of none, empty
// or unknown fails the create once the wait ends, and nothing is left.
func TestOnlyEnforcedCountsForAFence(t *testing.T) {
	limit := fenceLimit
	fenceLimit = 200 * time.Millisecond
	t.Cleanup(func() { fenceLimit = limit })
	for _, status := range []string{netNone, "", "failed"} {
		f, d := fencedDriver(t)
		f.mu.Lock()
		f.netStatus = status
		if status == "" {
			f.netStatus = " "
		}
		f.mu.Unlock()
		_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
		if err == nil || !strings.Contains(err.Error(), "not enforced") {
			t.Fatalf("a fence whose policy reads %q: %v, want not enforced", status, err)
		}
		f.mu.Lock()
		for _, s := range f.sandboxes {
			if s.deleted.IsZero() {
				t.Errorf("status %q: sandbox %s was left", status, s.id)
			}
		}
		f.mu.Unlock()
	}
}

// Review item 4: a Boat that keeps another policy than the one sent fails
// the create, which removes the sandbox, and fails SetEgress; an entry
// Boat writes in its canonical form is the same fence.
func TestAPolicyNotTheFenceAskedIsRefused(t *testing.T) {
	f, d := fencedDriver(t)
	f.mu.Lock()
	f.ignoreNetwork = true
	f.mu.Unlock()
	ctx := context.Background()
	_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err == nil || !strings.Contains(err.Error(), "not the fence asked") {
		t.Fatalf("a create whose policy Boat dropped: %v, want refused", err)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		if s.deleted.IsZero() {
			t.Errorf("sandbox %s was left", s.id)
		}
	}
	f.mu.Unlock()
	if !holds(sandboxNetwork{Mode: netAllow, Allow: []string{"example.com", "2001:db8::1"}}, &machine.Egress{Allow: []string{"2001:DB8:0::1", "Example.COM."}}) {
		t.Error("canonical entries read as another fence")
	}
	if holds(sandboxNetwork{Mode: netAllow, Allow: []string{"example.com"}}, &machine.Egress{}) {
		t.Error("an allow list read as an empty fence")
	}
	if !holds(sandboxNetwork{Mode: netAllow, Allow: []string{"203.0.113.7/32", "2001:db8::1/128"}, Source: netSourceSandbox}, &machine.Egress{Allow: []string{"203.0.113.7", "2001:db8::1"}}) {
		t.Error("an address and its single-address range read as different fences")
	}
	if holds(sandboxNetwork{Mode: netDeny, Source: "environment"}, &machine.Egress{}) {
		t.Error("an environment's deny read as the VM's own fence")
	}
}

// Review items 5 and 6: SetEgress refuses another pool's VM and a stale
// handle (ErrNotFound) without touching the VM, and waits out a start.
func TestSetEgressRefusesAStaleHandleAndWaitsOutAStart(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	stale := inst
	stale.ID = "bx_gone0000"
	other := inst
	other.Pool = "q"
	for _, h := range []machine.Instance{stale, other} {
		if _, err := d.SetEgress(ctx, h, machine.Egress{Allow: []string{"example.com"}}); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("SetEgress of %+v: %v, want ErrNotFound", h, err)
		}
	}
	f.mu.Lock()
	if f.netPuts != 0 {
		t.Fatalf("a refused SetEgress wrote %d policies", f.netPuts)
	}
	for _, s := range f.sandboxes {
		if s.id == inst.ID {
			s.state, s.next = "provisioning", stateReady
		}
	}
	gets := f.netGets
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	waited := f.netGets > gets
	f.mu.Unlock()
	if !waited {
		t.Fatal("SetEgress on a starting VM returned without waiting for its fence")
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatal("SetEgress on a starting VM returned before the fence was enforced")
	}
}

// Review item 7: with networkControls off, a fence set before still reads,
// and a copy of a fenced committed VM, which would keep the fence, is
// refused with nothing left.
func TestFencesOffStillSeeAFenceSetBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, on := fencedDriver(t)
	ctx := context.Background()
	inst, err := on.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := on.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `","networkControls":false}`)
	off, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	off.poll = on.poll
	got, err := off.Instance(ctx, "vm")
	if err != nil || got.Egress == nil || !slices.Equal(got.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("with networkControls off, the fenced VM reads %+v, %v", got.Egress, err)
	}
	if _, err := off.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a copy of a fenced committed VM with networkControls off: %v, want ErrUnsupported", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.deleted.IsZero() && s.labels[labelInstance] == "copy" {
			t.Fatalf("sandbox %s of the refused copy was left", s.id)
		}
	}
}

// A plan without network controls refuses a fenced create, and the error
// says so; nothing is left.
func TestAPlanWithoutNetworkControlsFailsAFencedCreate(t *testing.T) {
	f, d := fencedDriver(t)
	f.mu.Lock()
	f.noNetworkPlan = true
	f.mu.Unlock()
	_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
	if err == nil || !strings.Contains(err.Error(), "plan_required") {
		t.Fatalf("a fenced create on a plan without network controls: %v, want plan_required", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.deleted.IsZero() {
			t.Fatalf("sandbox %s was left", s.id)
		}
	}
}

// Check fails on a plan without network controls while fences are on, and
// says how to run without them; set false, it passes.
func TestCheckFailsAPlanWithoutNetworkControls(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	f.mu.Lock()
	f.noNetworkPlan = true
	f.mu.Unlock()
	err := f.driver(t, "p").Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "networkControls false") {
		t.Fatalf("Check on a plan without network controls: %v, want a refusal naming networkControls false", err)
	}
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `","networkControls":false}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(context.Background()); err != nil {
		t.Fatalf("Check with networkControls false: %v", err)
	}
}

// A VM deleted between the listing and the read of its fence is no longer
// listed, and the listing doesn't fail.
func TestAListingSkipsAVMDeletedUnderIt(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	for _, n := range []string{"a", "b"} {
		if _, err := d.Create(ctx, machine.InstanceSpec{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.goneOnNetworkRead = "b"
	f.mu.Unlock()
	got, err := d.Instances(ctx)
	if err != nil {
		t.Fatalf("a listing with a VM deleted under it: %v", err)
	}
	if len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("listed %v, want a alone", got)
	}
}

// stop stops a running VM, as a caller does, through its machine.
func stop(ctx context.Context, t *testing.T, d *Driver, inst machine.Instance) {
	t.Helper()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
}

// setOwnPolicy gives the sandbox id a policy of its own, as one set on
// Boat outside the driver.
func (f *fakeAPI) setOwnPolicy(id string, p networkPolicy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id {
			s.net.set(&p, up(s.state))
			s.net.stale, s.net.pendingReads = false, 0
		}
	}
}

// From the third review: an open policy of a VM's own, set on Boat to
// lift its environment's from that VM, limits nothing, so the VM reads
// unfenced, starts and commits; a copy of it is sent environment and
// follows its environment again.
func TestAVMsOwnOpenPolicyIsNoFence(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	f.mu.Lock()
	f.envPolicy = &networkPolicy{Mode: netDeny}
	f.mu.Unlock()
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	f.setOwnPolicy(inst.ID, networkPolicy{Mode: netOpen})
	if got, err := d.Instance(ctx, "vm"); err != nil || got.Egress != nil {
		t.Fatalf("a VM with its own open policy reads %+v: %v, want unfenced", got.Egress, err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatalf("start with its own open policy: %v", err)
	}
	stop(ctx, t, d, inst)
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatalf("commit with its own open policy: %v", err)
	}
	cp, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed})
	if err != nil {
		t.Fatalf("a copy of a VM with its own open policy: %v", err)
	}
	if n := f.netOf(cp.ID); n.own {
		t.Fatalf("the copy kept a policy of its own %+v, want its environment's", n)
	}
	if !(sandboxNetwork{Mode: netAllow, Allow: []string{"x"}, Source: "elsewhere"}).own() {
		t.Error("a limiting policy of an unknown source read as another's")
	}
}

// From the third review: a commit whose fork didn't keep the VM's fence
// is undone, and the VM keeps its sandbox and its fence.
func TestACommitRefusesAForkThatLostTheFence(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	limit := sameFenceLimit
	sameFenceLimit = 100 * time.Millisecond
	t.Cleanup(func() { sameFenceLimit = limit })
	f.mu.Lock()
	f.forkDropsPolicy = true
	f.mu.Unlock()
	if _, err := d.Commit(ctx, inst); err == nil {
		t.Fatal("a commit whose fork lost the fence succeeded")
	}
	got, err := d.Instance(ctx, "vm")
	if err != nil || got.ID != inst.ID || got.Egress == nil || !slices.Equal(got.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("after the refused commit the VM is %+v: %v, want its sandbox %s and its fence", got, err, inst.ID)
	}
}

// onRead sets what each read of a policy does first.
func (f *fakeAPI) onRead(do func(s *fakeSandbox) int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onNetworkRead = do
}

// A fence changed while its VM starts is the one the start waits for, not
// a policy that fails it.
func TestAFenceChangedDuringAStartIsWaitedFor(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.org"}}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	f.onRead(func(s *fakeSandbox) int {
		if reads++; reads == 2 {
			s.net.set(&networkPolicy{Mode: netDeny}, true)
		}
		if reads == 1 {
			s.net.pendingReads = 1
		}
		return 0
	})
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatalf("a start whose fence was replaced: %v", err)
	}
	if n := f.netOf(inst.ID); reads < 3 || n.mode != netDeny || n.stale {
		t.Fatalf("after %d reads the start returned with the policy %+v, want deny, enforced", reads, n)
	}
}

// SetEgress goes by the VM as it is while it waits: one that stops has its
// fence saved for its next start, and one that starts has it enforced.
func TestSetEgressFollowsAVMThatStopsOrStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		from, to string
		stale    bool
	}{{stateIdle, stateArchived, true}, {stateArchived, stateIdle, false}} {
		f.mu.Lock()
		for _, s := range f.sandboxes {
			s.state = c.from
		}
		f.mu.Unlock()
		changed := false
		f.onRead(func(s *fakeSandbox) int {
			if !changed {
				changed = true
				s.state, s.net.pendingReads = c.to, 1
			}
			return 0
		})
		start := time.Now()
		got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{c.to + ".example"}})
		if err != nil || len(got.Allow) != 1 || time.Since(start) > 30*time.Second {
			t.Fatalf("SetEgress on a VM that went from %s to %s: %+v, %v after %s", c.from, c.to, got, err, time.Since(start))
		}
		if n := f.netOf(inst.ID); n.stale != c.stale {
			t.Errorf("from %s to %s the policy is %+v, want stale %v", c.from, c.to, n, c.stale)
		}
	}
}

// A fence set while a commit is about to delete the old sandbox is the
// committed VM's, whose sandbox is the fork.
func TestAFenceSetDuringACommitIsKept(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	_, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	var set error
	commitStep = func(string, string) { _, set = d.SetEgress(ctx, inst, machine.Egress{}) }
	t.Cleanup(func() { commitStep = func(_, _ string) {} })
	committed, err := d.Commit(ctx, inst)
	if err != nil || set != nil {
		t.Fatalf("commit: %v; SetEgress during it: %v", err, set)
	}
	got, err := d.Instance(ctx, "vm")
	if err != nil || got.ID == inst.ID || got.Egress == nil || len(got.Egress.Allow) != 0 {
		t.Fatalf("the committed VM is %+v: %v, want a fork with an empty fence", got, err)
	}
	if committed.Egress == nil || len(committed.Egress.Allow) != 0 {
		t.Fatalf("the commit reports the fence %+v, want an empty one", committed.Egress)
	}
}

// A commit that is done succeeds though its fence can't be read again, and
// reports the fence read before the old sandbox went.
func TestACommitDoneSucceedsWithItsFenceUnread(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.onRead(func(*fakeSandbox) int {
		for _, s := range f.sandboxes {
			if s.id == inst.ID && !s.deleted.IsZero() {
				return http.StatusServiceUnavailable
			}
		}
		return 0
	})
	got, err := d.Commit(ctx, inst)
	if err != nil || got.ID == "" || got.ID == inst.ID || got.Egress == nil || !slices.Equal(got.Egress.Allow, []string{"example.com"}) {
		t.Fatalf("the commit gave %+v, %v; want its fork and the VM's fence", got, err)
	}
}

// A policy alone not found is no VM gone: the listing fails rather than
// leave out a VM Boat still has.
func TestAListingFailsWhereOnlyThePolicyIsNotFound(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"}); err != nil {
		t.Fatal(err)
	}
	f.onRead(func(*fakeSandbox) int { return http.StatusNotFound })
	if got, err := d.Instances(ctx); err == nil {
		t.Fatalf("listed %v, want an error", got)
	}
	if _, err := d.Instance(ctx, "vm"); err == nil || errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("the VM reads %v, want an error other than ErrNotFound", err)
	}
}

// An open policy has nothing to enforce, so a start takes it as enforced
// too, and waits out no other status than pending.
func TestAnOpenPolicyReadEnforcedStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	f.setOwnPolicy(inst.ID, networkPolicy{Mode: netOpen})
	f.mu.Lock()
	f.netStatus = netEnforced
	f.mu.Unlock()
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatalf("start with an open policy read enforced: %v", err)
	}
}

// A read of the policy Boat refuses ends the wait at once, and one it
// can't serve for a moment is tried again.
func TestARefusedPolicyReadEndsTheWait(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	f.onRead(func(*fakeSandbox) int { return http.StatusForbidden })
	start := time.Now()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err == nil || time.Since(start) > 30*time.Second {
		t.Fatalf("SetEgress with its reads refused: %v after %s, want an error at once", err, time.Since(start))
	}
	reads := 0
	f.onRead(func(*fakeSandbox) int {
		if reads++; reads == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil || reads < 2 {
		t.Fatalf("SetEgress with one read failed: %v after %d reads", err, reads)
	}
}

// A create with no fence returns once its environment's policy is enforced.
func TestAnUnfencedCreateWaitsForItsEnvironmentsPolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	f.mu.Lock()
	f.envPolicy = &networkPolicy{Mode: netDeny}
	f.mu.Unlock()
	reads := 0
	f.onRead(func(s *fakeSandbox) int {
		if reads++; reads == 1 {
			s.net.stale, s.net.pendingReads = true, 1
		}
		return 0
	})
	inst, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(inst.ID); n.stale || reads < 2 {
		t.Fatalf("the create returned after %d reads with the policy %+v, want it enforced", reads, n)
	}
}

// beside gives the VM another sandbox as a commit's fork is, stopped, and
// returns its ID.
func beside(ctx context.Context, t *testing.T, d *Driver, inst machine.Instance) string {
	t.Helper()
	sb, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	sb.Labels[labelForkOf] = inst.ID
	id, err := d.api.fork(ctx, inst.ID, forkSandbox{Labels: sb.Labels}, "beside")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitFor(ctx, d.api, id, d.poll, up); err != nil {
		t.Fatal(err)
	}
	if err := d.stopAndWait(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	return id
}

// A VM whose sandbox a commit deletes as its fence is read is the fork, not
// a VM gone.
func TestAVMCommittedUnderALookupIsItsFork(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	fork := beside(ctx, t, d, inst)
	f.onRead(func(s *fakeSandbox) int {
		if s.id == inst.ID {
			s.deleted = time.Now()
			return http.StatusNotFound
		}
		return 0
	})
	if got, err := d.Instance(ctx, "vm"); err != nil || got.ID != fork {
		t.Fatalf("the VM reads %+v, %v; want its fork %s", got, err, fork)
	}
}

// A failed sandbox a commit left beside a VM doesn't keep the VM's own
// fence from being set, and a sandbox gone meanwhile is ErrNotFound.
func TestSetEgressBesideACommitsSandbox(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	fork := beside(ctx, t, d, inst)
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(fork); n.mode != netDeny {
		t.Errorf("the fork holds %+v, want deny", n)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		if s.id == fork {
			s.state = stateError
		}
	}
	f.refusePut = fork
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}}); err != nil {
		t.Fatalf("SetEgress beside a failed sandbox: %v", err)
	}
	if n := f.netOf(inst.ID); n.mode != netAllow {
		t.Errorf("the VM holds %+v, want allow", n)
	}
	f.onRead(func(s *fakeSandbox) int {
		s.deleted = time.Now()
		return http.StatusNotFound
	})
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("SetEgress of a sandbox deleted under it: %v, want ErrNotFound", err)
	}
}

// A commit that reads its fork and the VM between a SetEgress's two writes
// waits for the second.
func TestACommitWaitsOutASetEgressPartWay(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	f.onRead(func(s *fakeSandbox) int {
		// The VM's own is written before the commit's first read of it, and
		// the fork's before its third read.
		if reads++; reads == 1 || reads == 4 {
			s.net.set(&networkPolicy{Mode: netDeny}, false)
		}
		return 0
	})
	got, err := d.Commit(ctx, inst)
	if err != nil || got.Egress == nil || len(got.Egress.Allow) != 0 {
		t.Fatalf("the commit gave %+v, %v; want the new, empty fence", got, err)
	}
}

// A policy Boat can't serve for a moment fails no lookup, and no create
// whose fence was already read enforced.
func TestAPolicyUnservedForAMomentFailsNothing(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	reads := 0
	f.onRead(func(*fakeSandbox) int {
		if reads++; reads > 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"}); err != nil {
		t.Fatalf("a create whose policy was read once: %v", err)
	}
	reads = 0
	f.onRead(func(*fakeSandbox) int {
		if reads++; reads == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	if _, err := d.Instance(ctx, "vm"); err != nil {
		t.Fatalf("a lookup with one read unserved: %v", err)
	}
}

// A commit never leaves the VM a fork that holds another fence: another
// commit's, older than its own, or one beside a policy of an unknown mode.
func TestACommitChecksTheForkThatBecomesTheVM(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	limit := sameFenceLimit
	sameFenceLimit = 100 * time.Millisecond
	t.Cleanup(func() { sameFenceLimit = limit })
	t.Cleanup(func() { commitStep = func(_, _ string) {} })
	for _, c := range []struct {
		name string
		step func(f *fakeAPI, old, other string)
	}{
		{"another commit's failed fork", func(f *fakeAPI, _, other string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, s := range f.sandboxes {
				if s.id == other {
					s.state = stateError
				}
			}
		}},
		{"another commit's fork", func(f *fakeAPI, _, other string) { f.setOwnPolicy(other, networkPolicy{Mode: netOpen}) }},
		{"a mode unknown", func(f *fakeAPI, old, other string) {
			f.setOwnPolicy(old, networkPolicy{Mode: "quarantine"})
			f.setOwnPolicy(other, networkPolicy{Mode: netOpen})
		}},
	} {
		f, d := fencedDriver(t)
		ctx := context.Background()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
		if err != nil {
			t.Fatal(err)
		}
		commitStep = func(_, id string) {
			other := beside(ctx, t, d, inst)
			f.mu.Lock()
			var made time.Time
			for _, s := range f.sandboxes {
				if s.id == id {
					made = s.created
				}
			}
			for _, s := range f.sandboxes {
				if s.id == other {
					s.created = made.Add(-time.Millisecond)
				}
				if s.id == inst.ID {
					s.created = made.Add(-time.Hour)
				}
			}
			f.mu.Unlock()
			c.step(f, inst.ID, other)
		}
		if _, err := d.Commit(ctx, inst); err == nil {
			t.Fatalf("%s: a commit that would leave the VM open succeeded", c.name)
		}
		f.mu.Lock()
		for _, s := range f.sandboxes {
			if s.id == inst.ID && !s.deleted.IsZero() {
				t.Errorf("%s: the VM's sandbox was deleted", c.name)
			}
		}
		f.mu.Unlock()
	}
}

// A VM made since under the same name isn't given the fence asked of the
// one before it.
func TestSetEgressLeavesANewVMOfTheNameAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	other := beside(ctx, t, d, inst)
	f.mu.Lock()
	for _, s := range f.sandboxes {
		if s.id == other {
			delete(s.labels, labelForkOf)
		}
	}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(other); n.own {
		t.Fatalf("a sandbox that is no fork of the VM was given %+v", n)
	}
}

// A VM stopping is let stop before its fence is written.
func TestSetEgressWaitsOutAStop(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		s.state, s.next = stateArchiving, stateArchived
	}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatalf("SetEgress of a VM stopping: %v", err)
	}
}

// Of two commits of a VM at once, the one whose old sandbox the other deleted
// finishes: with the other's fork the VM where that is the older, and else
// with its own, which holds the fence the VM was last read with, whether or not
// the other's is left. One whose fence is neither is refused, and kept.
func TestTheSlowerOfTwoCommits(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	t.Cleanup(func() { commitStep = func(_, _ string) {} })
	for _, c := range []struct {
		name string
		// age is how much older the other commit's fork is, 0 for none.
		age time.Duration
		// open is this commit's fork without the VM's fence.
		open bool
	}{{"older", time.Millisecond, false}, {"newer", -time.Millisecond, false}, {"none", 0, false}, {"none, open", 0, true}, {"older, open", time.Millisecond, true}} {
		limit := sameFenceLimit
		sameFenceLimit = 100 * time.Millisecond
		t.Cleanup(func() { sameFenceLimit = limit })
		f, d := fencedDriver(t)
		ctx := context.Background()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
		if err != nil {
			t.Fatal(err)
		}
		var own, other string
		commitStep = func(_, id string) {
			own = id
			if c.age != 0 {
				other = beside(ctx, t, d, inst)
			}
			if c.open {
				f.setOwnPolicy(own, networkPolicy{Mode: netOpen})
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			var made time.Time
			for _, s := range f.sandboxes {
				if s.id == own {
					made = s.created
				}
			}
			for _, s := range f.sandboxes {
				switch s.id {
				case other:
					s.created = made.Add(-c.age)
				case inst.ID:
					s.deleted = time.Now()
				}
			}
		}
		got, err := d.Commit(ctx, inst)
		want := map[string]string{"older": other, "older, open": other, "newer": own, "none": own}[c.name]
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "is kept") {
				t.Errorf("%s: %+v, %v; want an error that names the fork kept", c.name, got, err)
			}
			continue
		}
		if err != nil || got.ID != want || got.Egress == nil {
			t.Errorf("%s: %+v, %v; want sandbox %s, fenced", c.name, got, err, want)
		}
	}
}

// A handle held over a stop and a start waits for the fence of the new boot,
// and a fence that can't be read keeps no VM from an orderly stop.
func TestAHeldHandleWaitsForTheNextBootsFence(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	run := func(m machine.Machine) error {
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		return err
	}
	held, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(held); err != nil {
		t.Fatal(err)
	}
	if err := d.stopAndWait(ctx, inst.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatal(err)
	}
	if err := d.api.resume(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := waitFor(ctx, d.api, inst.ID, d.poll, up); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		s.net.stale, s.net.pendingReads = true, 2
	}
	f.mu.Unlock()
	if err := run(held); err != nil {
		t.Fatalf("a command through a handle held over a restart: %v", err)
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatalf("it ran with the new fence not enforced: %+v", n)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.onRead(func(*fakeSandbox) int { return http.StatusForbidden })
	if err := run(m); err == nil {
		t.Fatal("a command ran with its fence unread")
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatalf("an orderly stop with the fence unread: %v", err)
	}
}

// A command run through Attach waits for the fence of a VM another process
// is starting.
func TestACommandWaitsForTheFence(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		s.net.stale, s.net.pendingReads = true, 2
	}
	f.mu.Unlock()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("a command: exit %d, %v", code, err)
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatalf("a command ran with the fence not enforced: %+v", n)
	}
}

// A sandbox that begins to stop between its read and its fence's write is
// waited for and written again, and one that keeps refusing its fence isn't
// reported fenced.
func TestSetEgressWritesAgainAfterAConflict(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.failPuts = []int{http.StatusConflict, http.StatusServiceUnavailable, http.StatusConflict}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatalf("SetEgress after two conflicts and a gateway error: %v", err)
	}
	if n := f.netOf(inst.ID); n.mode != netDeny {
		t.Fatalf("the VM holds %+v, want deny", n)
	}
	f.mu.Lock()
	f.refusePut = inst.ID
	for _, s := range f.sandboxes {
		s.state = stateError
	}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}}); err == nil {
		t.Fatal("a failed VM that took no fence reads as fenced")
	}
}

// A commit whose fork another commit left the VM, its fence changed since it
// was read, finishes with the fence the fork has.
func TestACommitFinishedByAnotherKeepsAFenceSetMeanwhile(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f, d := fencedDriver(t)
	ctx := context.Background()
	t.Cleanup(func() { commitStep = func(_, _ string) {} })
	for name, was := range map[string]*machine.Egress{"fenced": {}, "open": nil} {
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, Egress: was})
		if err != nil {
			t.Fatal(err)
		}
		commitStep = func(_, own string) {
			f.setOwnPolicy(own, networkPolicy{Mode: netAllow, Allow: []string{"example.org"}})
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, s := range f.sandboxes {
				if s.id == inst.ID {
					s.deleted = time.Now()
				}
			}
		}
		got, err := d.Commit(ctx, inst)
		if err != nil || got.Egress == nil || !slices.Equal(got.Egress.Allow, []string{"example.org"}) {
			t.Fatalf("the commit of a VM %s before gave %+v, %v; want its fork with the fence set meanwhile", name, got, err)
		}
	}
}

// A failed sandbox a commit left beside a VM, which takes no policy, fails no
// fence of the VM's, whatever Boat refuses it with.
func TestAFailedForkFailsNoFence(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	fork := beside(ctx, t, d, inst)
	f.mu.Lock()
	for _, s := range f.sandboxes {
		if s.id == fork {
			s.state = stateError
		}
	}
	f.mu.Unlock()
	sb, err := d.api.sandbox(ctx, fork)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict} {
		f.mu.Lock()
		f.failPuts = []int{status}
		f.mu.Unlock()
		if failed, err := d.putFence(ctx, sb, machine.Egress{}); err == nil || !failed {
			t.Errorf("a failed fork that answers %d: failed %v, %v; want its refusal told from others", status, failed, err)
		}
	}
}

// A service's URL is given once the VM's fence is enforced.
func TestServiceWaitsForTheFence(t *testing.T) {
	f, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		s.net.stale, s.net.pendingReads = true, 2
	}
	f.mu.Unlock()
	if _, err := d.Service(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if n := f.netOf(inst.ID); n.stale {
		t.Fatalf("the URL was given with the fence not enforced: %+v", n)
	}
}

// A command that began before the handle knew any boot, and reached the guest
// after another command knew an earlier one, waits for the new boot's fence.
func TestACommandBegunBeforeARestartWaitsForTheFence(t *testing.T) {
	key := func() ssh.PublicKey {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return signer.PublicKey()
	}
	_, d := fencedDriver(t)
	m := newMachine(d, sandbox{ID: "sb"}, "vm")
	defer m.stop()
	earlier := sshTarget{host: key()}
	m.reached(earlier)
	m.fenced.Store(true)
	m.reached(earlier)
	if !m.fenced.Load() {
		t.Error("the same boot reached again waits for its fence again")
	}
	m.reached(sshTarget{host: key()})
	if m.fenced.Load() {
		t.Error("a new boot's fence counts as enforced by the earlier one's")
	}
}
