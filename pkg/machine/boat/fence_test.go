package boat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

func fencedDriver(t *testing.T) (*fakeAPI, *Driver) {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	d.fences = true
	return f, d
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

// Without networkControls the driver holds no fence: it refuses one at a
// create and in SetEgress, and sends no policy.
func TestFencesAreOffWithoutNetworkControls(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	if caps := d.Capabilities(); len(caps.Egress) != 0 {
		t.Fatalf("capabilities hold fences %v without networkControls", caps.Egress)
	}
	_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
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

// A committed VM holds no fence, and a VM made from it holds its own
// spec's, or none.
func TestACommitDropsTheFenceAndACopyHoldsItsOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	_, d := fencedDriver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.Egress != nil {
		t.Fatalf("the committed VM holds the fence %+v", committed.Egress)
	}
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
