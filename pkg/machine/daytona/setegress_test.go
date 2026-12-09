package daytona

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestSetEgress: a running VM's fence is replaced in place and returned
// once Daytona reports the revision written applied; the sandbox, its disk
// and its power are as they were. A refused write keeps Daytona's error, a
// policy that failed to apply is written again, rules that differ at the
// written revision fail, a VM that stops before the fence applies is
// ErrNotRunning, a fence Daytona can't hold is ErrUnsupported, and a paused
// or stopped VM is refused with its policy left as it was.
func TestSetEgress(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Egress: &machine.Egress{Allow: []string{"old.example.com"}}, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	sb := f.liveSandbox(t)
	if err := os.WriteFile(filepath.Join(sb.root, "marker"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(change func()) {
		f.mu.Lock()
		defer f.mu.Unlock()
		change()
	}
	// afterPut runs then once the fake has taken the next policy write.
	afterPut := func(then func()) {
		put := make(chan struct{}, 1)
		set(func() { f.networkPut = put })
		go func() {
			<-put
			set(func() { f.networkPut = nil })
			then()
		}()
	}
	state := func() (desired, applied *networkRules, rev int64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return sb.desired, sb.applied, sb.rev
	}
	want := machine.Egress{Allow: []string{"new.example.com", "10.0.0.0/8"}}

	set(func() { f.refuseNetwork = true })
	if _, err := d.SetEgress(ctx, inst, want); err == nil {
		t.Fatal("a refused policy write was taken")
	} else if apiErr, ok := errors.AsType[*apiError](err); !ok || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("Daytona's error was lost: %v", err)
	}
	set(func() { f.refuseNetwork = false })
	if _, applied, _ := state(); !sameRules(applied, rulesOf(&machine.Egress{Allow: []string{"old.example.com"}})) {
		t.Fatalf("a refused write changed the fence to %v", fenceOf(applied))
	}

	// Daytona reports the previous revision applied for a while after the
	// write: one call waits it out.
	set(func() { f.staleNetwork = true })
	afterPut(func() { f.applyNetwork(sb) })
	got, err := d.SetEgress(ctx, inst, want)
	set(func() { f.staleNetwork = false })
	if err != nil || !slices.Equal(got.Allow, want.Allow) {
		t.Fatalf("the fence read back: %+v, %v", got, err)
	}
	if _, applied, _ := state(); !sameRules(applied, rulesOf(&want)) {
		t.Fatalf("Daytona holds %v, want %v", fenceOf(applied), want.Allow)
	}

	none, err := d.SetEgress(ctx, inst, machine.Egress{})
	if err != nil || len(none.Allow) != 0 {
		t.Fatalf("an empty fence: %+v, %v", none, err)
	}
	if _, applied, _ := state(); applied == nil || !applied.BlockAll || len(applied.AllowDomains)+len(applied.AllowCIDRs) != 0 {
		t.Fatalf("an empty fence holds %+v, want all egress blocked", applied)
	}

	// The policy asked for failed to apply: the same fence is written again.
	set(func() { sb.failed = "apply failed" })
	_, _, before := state()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatalf("a fence that failed to apply, asked for again: %v", err)
	}
	if _, _, after := state(); after <= before {
		t.Fatalf("the failed policy was not written again (revision %d, then %d)", before, after)
	}

	set(func() { f.wrongNetwork = true })
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"wrong.example.com"}}); err == nil {
		t.Fatal("rules that differ at the written revision were taken")
	}
	set(func() { f.wrongNetwork = false; sb.applied, sb.lag = sb.desired, 0 })

	// The VM stops before Daytona applies the new revision.
	set(func() { f.staleNetwork = true })
	afterPut(func() { set(func() { sb.status = statusStopped }) })
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"late.example.com"}}); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("a VM that stopped before the fence applied: %v, want ErrNotRunning", err)
	}
	set(func() { f.staleNetwork = false; sb.status = statusRunning; sb.applied, sb.lag = sb.desired, 0 })

	after, err := d.sandboxOf(ctx, inst)
	if err != nil || after.ID != sb.id || after.Status != statusRunning {
		t.Fatalf("the VM after: %+v, %v, want sandbox %s running", after, err, sb.id)
	}
	if b, err := os.ReadFile(filepath.Join(sb.root, "marker")); err != nil || string(b) != "kept" {
		t.Fatalf("the disk after: %q, %v", b, err)
	}

	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"x.example.com"}, CloseDNS: true}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("close-dns: %v, want ErrUnsupported", err)
	}

	held, _, _ := state()
	for status, wantErr := range map[string]error{statusPaused: machine.ErrPaused, statusStopped: machine.ErrNotRunning} {
		set(func() { sb.status = status })
		if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"other.example.com"}}); !errors.Is(err, wantErr) {
			t.Errorf("%s: %v, want %v", status, err, wantErr)
		}
		if desired, _, _ := state(); !sameRules(desired, held) {
			t.Errorf("%s: the policy changed to %+v", status, desired)
		}
	}
}

// TestSetEgressResolvesTheVM: SetEgress resolves the VM as every call does:
// an ID of a sandbox that is no longer the VM, or none, is ErrNotFound, and
// a VM whose commit was interrupted reports it, its forks' policies
// untouched.
func TestSetEgressResolvesTheVM(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	stale := c.inst
	committed, err := c.d.Commit(ctx, c.inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.d.SetEgress(ctx, stale, machine.Egress{Allow: []string{"x.example.com"}}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a stale ID: %v, want ErrNotFound", err)
	}
	if _, err := c.d.SetEgress(ctx, machine.Instance{Name: "a", Pool: "p"}, machine.Egress{Allow: []string{"x.example.com"}}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("no ID: %v, want ErrNotFound", err)
	}
	c.inst = committed
	_, cut := interruptAfterRefusedYield(t, c)
	if _, err := c.d.SetEgress(ctx, machine.Instance{Name: "a", Pool: "p", ID: cut}, machine.Egress{Allow: []string{"x.example.com"}}); !errors.Is(err, ErrCommitInterrupted) {
		t.Fatalf("an interrupted VM: %v, want ErrCommitInterrupted", err)
	}
}
