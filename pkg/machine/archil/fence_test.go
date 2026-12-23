package archil

import (
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// fencePair makes a target in another pool and a VM of d's fenced to it,
// both stopped.
func fencePair(t *testing.T, f *fakeAPI) (d *Driver, box machine.Instance, theirs *Driver, target machine.Instance) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Archil reads the driver's lines with sh")
	}
	d, theirs = f.driver(t, "p", ""), f.driver(t, "provider", "")
	target, err := theirs.Create(t.Context(), machine.InstanceSpec{Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	off := machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}
	box, err = d.Create(t.Context(), machine.InstanceSpec{Name: "dev", URLs: off, Egress: &machine.EgressTo{Pool: "provider", Instance: "target"}})
	if err != nil {
		t.Fatal(err)
	}
	return d, box, theirs, target
}

// hold makes p a stopped sandbox's policy, which Archil itself changes on a
// running one alone.
func (f *fakeAPI) hold(t *testing.T, id string, p egressPolicy) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id {
			s.network = raw
		}
	}
}

// allowed is the one host a sandbox's policy fences it to, "" for none. It
// fails where the policy is not the driver's fence.
func allowed(t *testing.T, d *Driver, id string) string {
	t.Helper()
	p, err := d.api.network(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	host, ok := fencedHost(p)
	if !ok {
		t.Fatalf("the sandbox holds %+v, not the driver's fence", p.Egress)
	}
	return host
}

// serviceHost is the hostname of a VM's service now.
func serviceHost(t *testing.T, d *Driver, id string) string {
	t.Helper()
	host, err := d.hostname(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return host
}

// A fenced VM is made, from its first moment, reaching its target's service
// hostname alone, with DNS closed (Archil's allow list leaves 53 open to
// 8.8.8.8 and 1.1.1.1 unless they are denied) and service ingress off, and no
// port of it is exposed. Learning the hostname leaves no token honored.
func TestCreateFencesAtTheEdge(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d, box, _, target := fencePair(t, f)
	want := serviceHost(t, d, target.ID)
	if got := allowed(t, d, box.ID); got != want {
		t.Errorf("the VM is fenced to %q, want its target's %q", got, want)
	}
	if box.Egress == nil || *box.Egress != (machine.EgressTo{Pool: "provider", Instance: "target"}) {
		t.Errorf("the create reports %+v", box.Egress)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.Marshal(f.creates[len(f.creates)-1]["network"])
	if err != nil {
		t.Fatal(err)
	}
	var p egressPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if host, ok := fencedHost(p); !ok || host != want {
		t.Errorf("the sandbox was created with %s, want the fence to %s", raw, want)
	}
	for _, c := range f.creates {
		if v, ok := c["enable_service_ingress"]; !ok || v != false {
			t.Errorf("a sandbox was created with enable_service_ingress %v, not false", v)
		}
	}
	for _, s := range f.sandboxes {
		for port, exposed := range s.ports {
			if exposed {
				t.Errorf("Create exposed port %d of %s: anyone on the internet reaches and wakes it", port, s.name)
			}
		}
	}
	for _, tok := range f.tokens {
		if tok.honored() {
			t.Errorf("a token of sandbox %s, minted for its hostname, is still honored", tok.sandbox)
		}
	}
}

// A target made again under its name has another hostname: the VM fenced to
// it reaches the one before until its next start, which points the fence at
// the new one and keeps the rest of the policy. With its target gone the VM
// starts allowed nothing, not the hostname it had, and still names its target.
func TestAStartFindsTheTargetAgain(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d, box, theirs, target := fencePair(t, f)
	ctx := t.Context()
	before := allowed(t, d, box.ID)
	if err := theirs.Destroy(ctx, target); err != nil {
		t.Fatal(err)
	}
	m, err := d.Start(ctx, box, machine.BootOptions{})
	if err != nil {
		t.Fatalf("start with the target gone: %v", err)
	}
	if got := allowed(t, d, box.ID); got != "" {
		t.Fatalf("with its target gone the VM is fenced to %q, want nothing allowed", got)
	}
	if found, err := d.Instance(ctx, box.Name); err != nil || found.Egress == nil || *found.Egress != *box.Egress {
		t.Fatalf("with its target gone the VM reads as fenced to %+v, %v, want %s", found.Egress, err, box.Egress)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	again, err := theirs.Create(ctx, machine.InstanceSpec{Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	want := serviceHost(t, d, again.ID)
	if want == before {
		t.Fatal("the target made again has its old hostname, so this shows nothing")
	}
	// A write Archil refuses, or takes and doesn't hold, fails the start,
	// and the VM isn't left running with another fence.
	for name, set := range map[string]func(bool){
		"refused": func(on bool) { f.refuseNetwork = on },
		"ignored": func(on bool) { f.ignoreNetwork = on },
		"widened": func(on bool) {
			f.extraNetworkRule = nil
			if on {
				f.extraNetworkRule = map[string]any{"unknown": "unexpected rule"}
			}
		},
	} {
		// The widened write is held, so the fence to start from is put back.
		f.hold(t, box.ID, wantPolicy(egressPolicy{}, policy(before), true))
		f.mu.Lock()
		set(true)
		f.mu.Unlock()
		_, err := d.Start(ctx, box, machine.BootOptions{})
		f.mu.Lock()
		set(false)
		f.mu.Unlock()
		if err == nil {
			t.Fatalf("a policy write %s: the start succeeded", name)
		}
		if apiErr, ok := errors.AsType[*apiError](err); name == "refused" && (!ok || apiErr.Status != http.StatusServiceUnavailable) {
			t.Fatalf("Archil's error was lost: %v", err)
		}
		if state, err := d.State(ctx, box); err != nil || state != machine.StateStopped {
			t.Fatalf("a policy write %s left the VM %s, %v", name, state, err)
		}
	}
	f.hold(t, box.ID, wantPolicy(egressPolicy{}, policy(before), true))
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	p, err := d.api.network(ctx, box.ID)
	if err != nil {
		t.Fatal(err)
	}
	if host, ok := fencedHost(p); !ok || host != want || ingressOf(p) {
		t.Fatalf("after its start the VM holds %+v, want the fence to %s and its ingress off", p.Egress, want)
	}
}

// A Create cut short after its fork and before its fence leaves a VM that names
// a target and is open. It is never started, nor resumed, open, and one found
// running is fenced.
func TestAStartNeverRunsAnUnfencedForkOpen(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d, box, _, target := fencePair(t, f)
	ctx := t.Context()
	f.hold(t, box.ID, egressPolicy{})
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "make it again") {
		t.Fatalf("starting a VM whose fence was never set: %v", err)
	}
	if state, err := d.State(ctx, box); err != nil || state != machine.StateStopped {
		t.Fatalf("a refused start left the VM %s, %v", state, err)
	}

	f.hold(t, box.ID, *policy("elsewhere"))
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.hold(t, box.ID, egressPolicy{})
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, want := allowed(t, d, box.ID), serviceHost(t, d, target.ID); got != want {
		t.Fatalf("a running VM found open is fenced to %q, want %q", got, want)
	}
	f.hold(t, box.ID, egressPolicy{})
	refuse := func(on bool) {
		f.mu.Lock()
		f.refuseNetwork = on
		f.mu.Unlock()
	}
	refuse(true)
	_, refused := d.Start(ctx, box, machine.BootOptions{})
	refuse(false)
	if refused == nil {
		t.Fatal("a running VM found open, whose fence Archil refused, was started")
	}
	if state, err := d.State(ctx, box); err != nil || state != machine.StateStopped {
		t.Fatalf("a running VM found open, whose fence Archil refused, was left %s, %v, want stopped", state, err)
	}
	f.hold(t, box.ID, *policy("elsewhere"))
	m, err := d.Start(ctx, box, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Where Archil refuses the stop too, the error says it may be running.
	f.hold(t, box.ID, egressPolicy{})
	refuse(true)
	refuseStop := func(on bool) {
		f.mu.Lock()
		f.refuseStop = on
		f.mu.Unlock()
	}
	refuseStop(true)
	_, refused = d.Start(ctx, box, machine.BootOptions{})
	refuse(false)
	refuseStop(false)
	if refused == nil || !strings.Contains(refused.Error(), "may still be running") || !errors.Is(refused, errNotFenced) {
		t.Fatalf("a running VM Archil neither fenced nor stopped: %v", refused)
	}
	if apiErr, ok := errors.AsType[*apiError](refused); !ok || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("the error of the refused fence is lost: %v", refused)
	}
	if !strings.Contains(refused.Error(), "stop ") || !strings.Contains(refused.Error(), "sandbox is running") {
		t.Fatalf("the error of the refused stop is lost: %v", refused)
	}
	f.hold(t, box.ID, *policy("elsewhere"))

	if err := m.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	f.hold(t, box.ID, egressPolicy{})
	if _, err := d.Start(ctx, box, machine.BootOptions{}); err == nil {
		t.Fatal("a paused VM whose fence was never set was resumed")
	}
	if state, err := d.State(ctx, box); err != nil || state != machine.StatePaused {
		t.Fatalf("a refused resume left the VM %s, %v", state, err)
	}
}

// A target a request is waiting on, with nothing listening in its guest, is
// started again after every stop until its tokens are revoked, and is removed
// all the same.
func TestDestroyEndsTheRequestsThatStartATarget(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	_, _, od, target := fencePair(t, f)
	ctx := t.Context()
	od.stopLimit = time.Second
	if _, err := od.Service(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := od.Start(ctx, target, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.requestWaits = true
	f.mu.Unlock()
	if err := od.Destroy(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := od.Instance(ctx, target.Name); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("after its destroy the target is found: %v", err)
	}
}

// A VM a start resumed keeps its memory where Archil refuses the policy write,
// since it still holds the fence it had. One whose policy reads back as
// another is stopped, whatever it reaches.
func TestAResumedVMKeepsRunningWhenItsFenceIsNotMoved(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d, box, _, _ := fencePair(t, f)
	ctx := t.Context()
	m, err := d.Start(ctx, box, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		set  *bool
		want machine.State
	}{
		{"refused", &f.refuseNetwork, machine.StateRunning},
		{"ignored", &f.ignoreNetwork, machine.StateStopped},
	} {
		if err := m.Pause(ctx); err != nil {
			t.Fatal(err)
		}
		f.hold(t, box.ID, wantPolicy(egressPolicy{}, policy("before"), true))
		f.mu.Lock()
		*c.set = true
		f.mu.Unlock()
		_, err := d.Start(ctx, box, machine.BootOptions{})
		f.mu.Lock()
		*c.set = false
		f.mu.Unlock()
		if err == nil {
			t.Fatalf("a policy write %s: the start succeeded", c.name)
		}
		if state, err := d.State(ctx, box); err != nil || state != c.want {
			t.Fatalf("a policy write %s left the VM %s, %v, want %s", c.name, state, err, c.want)
		}
	}
}

// An older release's allowlist, which no label names, reads as fenced to
// nothing, and a start leaves it as it is.
func TestALegacyFenceIsKept(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Archil reads the driver's lines with sh")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "old"})
	if err != nil {
		t.Fatal(err)
	}
	old := egressPolicy{Egress: &egressRules{Default: "deny", Allow: []any{"example.com"}, Deny: slices.Clone(resolvers)}}
	f.hold(t, inst.ID, old)
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	found, err := d.Instance(ctx, "old")
	if err != nil || found.Egress == nil || *found.Egress != (machine.EgressTo{}) {
		t.Fatalf("the VM reads as %+v, %v, want fenced to nothing", found.Egress, err)
	}
	if p, err := d.api.network(ctx, inst.ID); err != nil || !samePolicy(p, old) {
		t.Fatalf("a start changed the policy to %+v, %v", p.Egress, err)
	}
}

// A VM whose policy Archil answers 404 for, as for a sandbox deleted after it
// was listed, is not found. Returned with no fence, it would read as open.
func TestInstanceIsNotFoundWhenItsNetworkIs(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d, box, theirs, target := fencePair(t, f)
	if got, err := d.Instance(t.Context(), box.Name); err != nil || got.Egress == nil {
		t.Fatalf("before the 404: Egress %+v, %v; want the fence", got.Egress, err)
	}
	if got, err := theirs.Instance(t.Context(), target.Name); err != nil || got.Egress != nil {
		t.Fatalf("before the 404: Egress %+v, %v; want an open VM", got.Egress, err)
	}
	f.set(func() {
		f.networkRead = func(w http.ResponseWriter, _ *http.Request) bool {
			fail(w, http.StatusNotFound, "", "sandbox not found")
			return true
		}
	})
	if got, err := d.Instance(t.Context(), box.Name); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("the fenced VM is found with Egress %+v, error %v; want ErrNotFound: a nil Egress reads as open", got.Egress, err)
	}
	if got, err := theirs.Instance(t.Context(), target.Name); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("the open VM is found with Egress %+v, error %v; want ErrNotFound", got.Egress, err)
	}
}
