package drivers_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	_ "github.com/discobox-ai/vm/pkg/machine/drivers"
)

// TestEveryDriverRefusesWhatItDoesNotDeclare builds each registered driver
// offline, with a placeholder config and a dialer that refuses every
// connection, and calls the methods of each capability it doesn't
// declare. Each must answer ErrUnsupported, decided before any connection,
// so a driver's Capabilities and its refusals can't drift apart without a
// provider account. machinetest checks the same refusals live, per driver.
func TestEveryDriverRefusesWhatItDoesNotDeclare(t *testing.T) {
	for _, name := range machine.Names() {
		t.Run(name, func(t *testing.T) {
			d, dials := offline(t, name)
			caps := d.Capabilities()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			inst := machine.Instance{ID: "id-x", Name: "vm", Pool: "p", GuestOS: machine.Linux}
			refused := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, machine.ErrUnsupported) {
					t.Errorf("%s: %v, want ErrUnsupported", what, err)
				}
			}
			if !caps.Commit {
				_, err := d.Commit(ctx, inst)
				refused("Commit without Commit", err)
				_, err = d.Upgrade(ctx, inst, &inst)
				refused("Upgrade from a VM without Commit", err)
			}
			if len(caps.Install) == 0 {
				_, err := d.Install(ctx, machine.InstallSpec{GuestOS: machine.Linux}, "vm")
				refused("Install without Install", err)
			}
			if !caps.View {
				refused("View without View", d.View(ctx, inst, "t"))
				refused("ViewInstall without View", d.ViewInstall(ctx, "vm", "t", nil))
			}
			if len(caps.Egress) == 0 {
				_, err := d.SetEgress(ctx, inst, machine.Egress{})
				refused("SetEgress without Egress", err)
				_, err = d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}})
				refused("a fenced Create without Egress", err)
			} else if !slices.Contains(caps.Egress, machine.EgressCloseDNS) {
				_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"example.com"}, CloseDNS: true}})
				refused("a Create closing DNS without close-dns", err)
			}
			if !caps.URLs.Credential {
				refused("RevokeCredential without a credential", d.RevokeCredential(ctx, "cred-x"))
			}
			if len(caps.Members) == 0 {
				_, err := d.Reach(ctx, inst)
				refused("Reach without Members", err)
			}
			if !caps.Networks {
				_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Networks: []string{"n"}})
				refused("a Create on a network without Networks", err)
			}
			if !caps.Display {
				_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{GUI: true}})
				refused("a Create shown on a display without Display", err)
			}
			if n := dials.Load(); n > 0 {
				t.Errorf("the refusals dialed %d times; a refusal is decided before any connection", n)
			}
		})
	}
}

// offline builds the driver name with each required config field's
// placeholder (or default), a dialer that refuses and counts every
// connection, and a key: a placeholder for a driver that calls a provider
// with one, none (the owner) for one that issues its own keys and refuses
// any other. A driver that can't be built that way is skipped.
func offline(t *testing.T, name string) (machine.Driver, *atomic.Int32) {
	t.Helper()
	def, err := machine.DefinitionOf(name)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, f := range def.ConfigFields {
		if !f.Required || f.Retired {
			continue
		}
		v := f.Placeholder
		if v == "" {
			v = f.Default
		}
		if v == "" {
			v = "x"
		}
		values[f.Key] = v
	}
	config, err := machine.ConfigFromValues(name, values)
	if err != nil {
		t.Skipf("no offline config: %v", err)
	}
	dials := new(atomic.Int32)
	cfg := machine.Config{
		Pool: "p", Base: "ubuntu:24.04", Dir: t.TempDir(), DriverConfig: config,
		Keys: machine.StaticKey(machine.Key{Secret: "offline-key"}),
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			dials.Add(1)
			return nil, fmt.Errorf("offline: no connection to %s", addr)
		},
	}
	build := func() (machine.Driver, error) {
		d, err := machine.New(name, cfg)
		if err != nil {
			// A driver whose base is its provider's takes none.
			cfg.Base = ""
			d, err = machine.New(name, cfg)
		}
		return d, err
	}
	d, err := build()
	if err == nil && d.Capabilities().Keys.Mode == machine.KeysIssue {
		cfg.Keys = nil
		d, err = build()
	}
	if err != nil {
		t.Skipf("not built offline: %v", err)
	}
	dials.Store(0)
	return d, dials
}
