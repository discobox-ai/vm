package local_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

var errBooted = errors.New("booted no further than its spec")

// specs records what each boot is asked for, and boots nothing.
type specs struct {
	*fake.Hypervisor
	booted []local.InstanceSpec
}

func (h *specs) Boot(_ context.Context, inst local.InstanceSpec, _ local.BootOptions) (local.VM, error) {
	h.booted = append(h.booted, inst)
	return nil, errBooted
}

// Create itself refuses an egress it cannot hold, since a served driver's
// server calls it with what a client sent, and makes nothing.
func TestCreateRefusesAnEgressToNothing(t *testing.T) {
	ctx := t.Context()
	d, err := local.New(machine.Config{Dir: t.TempDir()}, &fake.Hypervisor{BaseName: "stock"})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		egress machine.EgressTo
		want   error
	}{
		"no instance":        {machine.EgressTo{}, nil},
		"a pool alone":       {machine.EgressTo{Pool: "other"}, nil},
		"no name":            {machine.EgressTo{Instance: "Peer!"}, nil},
		"no pool":            {machine.EgressTo{Pool: "../other", Instance: "peer"}, nil},
		"a missing instance": {machine.EgressTo{Instance: "peer"}, machine.ErrNotFound},
		"a missing pool":     {machine.EgressTo{Pool: "other", Instance: "peer"}, machine.ErrNotFound},
		"itself":             {machine.EgressTo{Instance: "vm"}, machine.ErrNotFound},
	} {
		_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &c.egress})
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("an egress to %s: %v, want %v", name, err, c.want)
		}
	}
	if all, err := d.Instances(ctx); err != nil || len(all) != 0 {
		t.Fatalf("after the refusals: %v, %v, want nothing made", all, err)
	}
}

// A record an older release wrote never boots open where that release fenced
// it: one with a fence of any list, or with a forward to an instance, boots
// with no network device and no relay, and reads as fenced to nothing. One
// with neither, or with a forward to a host socket alone, boots open.
func TestALegacyFenceBootsFencedToNothing(t *testing.T) {
	for name, c := range map[string]struct {
		key, value string
		fenced     bool
	}{
		"nothing":                    {"egress", `{}`, true},
		"a list":                     {"egress", `{"allow":["example.com"],"closeDns":true}`, true},
		"a forward to an instance":   {"forwards", `[{"port":9000,"socket":"/s"},{"port":7402,"instance":"peer","instancePort":7302}]`, true},
		"a forward to a host socket": {"forwards", `[{"port":9000,"socket":"/s"}]`, false},
		"no fence":                   {"bare", `false`, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			hv := &specs{Hypervisor: &fake.Hypervisor{BaseName: "stock"}}
			d, err := local.New(machine.Config{Dir: root}, hv)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
			if err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(root, "instances", inst.ID, "instance.json")
			raw, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			fields[c.key] = json.RawMessage(c.value)
			if raw, err = json.Marshal(fields); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(record, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			found, err := d.Instance(ctx, "vm")
			if err != nil || (found.Egress != nil) != c.fenced || c.fenced && *found.Egress != (machine.EgressTo{}) {
				t.Fatalf("it reads as fenced to %+v, %v; want fenced to nothing %t", found.Egress, err, c.fenced)
			}
			if _, err := d.Boot(ctx, found, machine.BootOptions{}); !errors.Is(err, errBooted) {
				t.Fatal(err)
			}
			if got := hv.booted[0]; got.Fenced() != c.fenced || got.Relays() {
				t.Fatalf("it boots fenced %t with a relay %t, want fenced %t and no relay", got.Fenced(), got.Relays(), c.fenced)
			}
		})
	}
}
