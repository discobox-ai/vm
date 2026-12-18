package archil

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A fenced VM is made with DNS closed (Archil's allow list leaves 53 open to
// 8.8.8.8 and 1.1.1.1 unless they are denied), with service ingress off, and
// its port 7302 is never exposed: it is reached only with a port token.
//
// From the triage of #186, with one change: the fence asks for DNS closed
// (CloseDNS), since an allow-list closes it only when asked (ADR
// 26-11-17-311 §2).
func TestCreateFencesAtTheEdge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Archil reads the driver's lines with sh")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	spec := machine.InstanceSpec{Name: "dev", Egress: &machine.Egress{Allow: []string{"example.com"}, CloseDNS: true}}
	inst, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandboxes[0]
	var p egressPolicy
	if err := json.Unmarshal(s.network, &p); err != nil || p.Egress == nil {
		t.Fatalf("the sandbox's policy %s: %v", s.network, err)
	}
	if !slices.Contains(p.Egress.Deny, "8.8.8.8") || !slices.Contains(p.Egress.Deny, "1.1.1.1") {
		t.Errorf("a fenced sandbox was created denying %q: DNS stays open through 8.8.8.8 and 1.1.1.1", p.Egress.Deny)
	}
	if v, ok := f.creates[0]["enable_service_ingress"]; !ok || v != false {
		t.Errorf("a sandbox was created with enable_service_ingress %v, not false", v)
	}
	for port, exposed := range s.ports {
		if exposed {
			t.Errorf("Create exposed port %d: anyone on the internet reaches and wakes it", port)
		}
	}
}

func TestSetEgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Archil reads the driver's lines with sh")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	off := machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}
	inst, err := d.Create(ctx, machine.InstanceSpec{
		Name: "dev", Start: &machine.BootOptions{}, URLs: off,
		Egress: fencedTo("old.example.com"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	had, err := d.api.network(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	const deny = "blocked.example.com"
	had.Egress.Deny = append(had.Egress.Deny, deny)
	if err := d.api.setNetwork(ctx, inst.ID, had); err != nil {
		t.Fatal(err)
	}
	want := fencedTo("new.example.com")
	f.mu.Lock()
	f.refuseNetwork = true
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, *want); err == nil {
		t.Fatal("provider write failure was ignored")
	} else if apiErr, ok := errors.AsType[*apiError](err); !ok || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("provider error was lost: %v", err)
	}
	f.mu.Lock()
	f.refuseNetwork, f.ignoreNetwork = false, true
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, *want); err == nil {
		t.Fatal("unchanged provider policy was accepted as a successful update")
	}
	f.mu.Lock()
	f.ignoreNetwork = false
	f.extraNetworkRule = map[string]any{"unknown": "unexpected rule"}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, *want); err == nil {
		t.Fatal("an unexpected provider rule was accepted")
	}
	f.mu.Lock()
	f.extraNetworkRule = nil
	// A pending start must settle before its policy can be changed.
	f.sandboxes[0].status = "pending"
	f.sandboxes[0].afterPending = "running"
	f.mu.Unlock()
	got, err := d.SetEgress(ctx, inst, *want)
	if err != nil || !sameFence(&got, want) {
		t.Fatalf("fence read back: %+v, %v", got, err)
	}
	after, err := d.sandboxOf(ctx, inst)
	if err != nil || after.ID != sb.ID || after.Status != "running" || !slices.Equal(after.Mounts, sb.Mounts) {
		t.Fatalf("changed sandbox, mounts, or state: %+v, %v", after, err)
	}
	network, err := d.api.network(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ingressOf(network) || !slices.Contains(network.Egress.Deny, deny) ||
		len(network.Egress.Allow) != 1 {
		t.Fatalf("changed unrelated rules: %+v", network.Egress)
	}
	for status, wantErr := range map[string]error{"paused": machine.ErrPaused, "stopped": machine.ErrNotRunning} {
		f.mu.Lock()
		f.sandboxes[0].status = status
		f.mu.Unlock()
		if _, err := d.SetEgress(ctx, inst, *fencedTo("other.example.com")); !errors.Is(err, wantErr) {
			t.Errorf("%s: got %v, want %v", status, err, wantErr)
		}
		if got, err := d.api.network(ctx, inst.ID); err != nil || !samePolicy(got, network) {
			t.Errorf("changed %s sandbox's policy: %+v, %v", status, got, err)
		}
	}
}

// fencedTo is a fence to one hostname alone, with DNS closed.
func fencedTo(hostname string) *machine.Egress {
	return &machine.Egress{Allow: []string{hostname}, CloseDNS: true}
}
