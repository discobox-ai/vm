package machine_test

import (
	"errors"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	_ "github.com/discobox-ai/vm/pkg/machine/fake"
)

func TestParsePoolHost(t *testing.T) {
	h, err := machine.ParsePoolHost("provider/pool1")
	if err != nil || h != (machine.PoolHost{Pool: "provider", Name: "pool1"}) || h.String() != "provider/pool1" {
		t.Fatalf("provider/pool1 reads as %+v, %v", h, err)
	}
	for _, bad := range []string{"", "pool1", "/pool1", "provider/", "Provider/pool1", "provider/pool--1", "a/b/c"} {
		if _, err := machine.ParsePoolHost(bad); err == nil {
			t.Errorf("%q reads as a pool's host", bad)
		}
	}
}

// A member's create names nothing the driver sets from its host, and no OS
// the driver holds no member of (ADR 26-12-01-532 §1).
func TestCheckMember(t *testing.T) {
	caps := machine.Capabilities{Members: []machine.OS{machine.Linux}}
	if err := (machine.InstanceSpec{Name: "m"}).CheckMember(caps, machine.Linux); err != nil {
		t.Fatalf("a plain member: %v", err)
	}
	off := machine.InstanceSpec{Name: "m", URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}}
	if err := off.CheckMember(caps, machine.Linux); err != nil {
		t.Fatalf("a member with its ingress URL asked off: %v", err)
	}
	for name, spec := range map[string]machine.InstanceSpec{
		"networks":       {Networks: []string{"n"}},
		"forwards":       {Forwards: []machine.Forward{{Port: 1, Socket: "/s"}}},
		"a fence":        {Egress: &machine.Egress{}},
		"a strip":        {Bare: true},
		"an ingress URL": {URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn}}},
		"no pool URL":    {URLs: machine.URLRequests{Pool: machine.URLRequest{Mode: machine.URLOff}}},
	} {
		if err := spec.CheckMember(caps, machine.Linux); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("a member's create with %s: %v, not ErrUnsupported", name, err)
		}
	}
	if err := (machine.InstanceSpec{}).CheckMember(caps, machine.Windows); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a windows member on a driver of linux members: %v, not ErrUnsupported", err)
	}
}

// New refuses a host on a driver that holds no member, and a host in the
// pool's own scope.
func TestNewRefusesAHostItCannotHold(t *testing.T) {
	host := &machine.PoolHost{Pool: "provider", Name: "pool1"}
	if _, err := machine.New("fake", machine.Config{Dir: t.TempDir(), Pool: "pool1", Host: host}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a host on fake, which holds no member: %v, not ErrUnsupported", err)
	}
	own := &machine.PoolHost{Pool: "pool1", Name: "host"}
	if _, err := machine.New("fake", machine.Config{Dir: t.TempDir(), Pool: "pool1", Host: own}); err == nil {
		t.Error("a host in the pool's own scope was taken")
	}
	if _, err := machine.New("fake", machine.Config{Dir: t.TempDir(), Pool: "pool1"}); err != nil {
		t.Errorf("a pool with no host: %v", err)
	}
}
