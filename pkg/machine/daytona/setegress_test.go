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

// TestSetEgress: a running VM's fence is replaced in place and read back
// as Daytona applied it; the sandbox, its disk and its power are as they
// were. A refused write keeps Daytona's error, a read-back that is not the
// fence asked for fails, a fence Daytona can't hold is ErrUnsupported, and
// a paused or stopped VM is refused with its policy left as it was.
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
	policy := func() *networkRules {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		return sb.applied
	}
	want := machine.Egress{Allow: []string{"new.example.com", "10.0.0.0/8"}}

	f.mu.Lock()
	f.refuseNetwork = true
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, want); err == nil {
		t.Fatal("a refused policy write was taken")
	} else if apiErr, ok := errors.AsType[*apiError](err); !ok || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("Daytona's error was lost: %v", err)
	}
	if got := fenceOf(policy()); got == nil || !slices.Equal(got.Allow, []string{"old.example.com"}) {
		t.Fatalf("a refused write changed the fence to %v", got)
	}

	f.mu.Lock()
	f.refuseNetwork, f.staleNetwork = false, true
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, want); err == nil {
		t.Fatal("a read-back of the old fence was taken for the new one")
	}

	// Daytona catches up: it applies what it was asked for.
	f.mu.Lock()
	f.staleNetwork = false
	sb.applied = sb.desired
	f.mu.Unlock()
	got, err := d.SetEgress(ctx, inst, want)
	if err != nil || !slices.Equal(got.Allow, want.Allow) {
		t.Fatalf("the fence read back: %+v, %v", got, err)
	}
	if applied := fenceOf(policy()); applied == nil || !slices.Equal(applied.Allow, want.Allow) {
		t.Fatalf("Daytona holds %v, want %v", applied, want.Allow)
	}
	none, err := d.SetEgress(ctx, inst, machine.Egress{})
	if err != nil || len(none.Allow) != 0 {
		t.Fatalf("an empty fence: %+v, %v", none, err)
	}
	if rules := policy(); rules == nil || !rules.BlockAll || len(rules.AllowDomains)+len(rules.AllowCIDRs) != 0 {
		t.Fatalf("an empty fence holds %+v, want all egress blocked", rules)
	}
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

	held := policy()
	for status, wantErr := range map[string]error{statusPaused: machine.ErrPaused, statusStopped: machine.ErrNotRunning} {
		f.mu.Lock()
		sb.status = status
		f.mu.Unlock()
		if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"other.example.com"}}); !errors.Is(err, wantErr) {
			t.Errorf("%s: %v, want %v", status, err, wantErr)
		}
		f.mu.Lock()
		desired := sb.desired
		f.mu.Unlock()
		if !sameRules(desired, held) {
			t.Errorf("%s: the policy changed to %+v", status, desired)
		}
	}
}

// TestSetEgressResolvesTheVM: SetEgress resolves the VM as every call does:
// an ID of a sandbox that is no longer the VM is ErrNotFound, and a VM
// whose commit was interrupted reports it, its forks' policies untouched.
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
	c.inst = committed
	_, cut := interruptAfterRefusedYield(t, c)
	if _, err := c.d.SetEgress(ctx, machine.Instance{Name: "a", Pool: "p", ID: cut}, machine.Egress{Allow: []string{"x.example.com"}}); !errors.Is(err, ErrCommitInterrupted) {
		t.Fatalf("an interrupted VM: %v, want ErrCommitInterrupted", err)
	}
}
