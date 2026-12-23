package drivers_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	_ "github.com/discobox-ai/vm/pkg/machine/drivers"
)

// TestEveryDriverRefusesWhatItDoesNotDeclare builds each registered driver
// offline, with placeholder config and a dialer that refuses and counts
// every connection, and asks it for what its Capabilities say it can't
// do: a commit or a copy without Commit, an install without
// Install or of a guest OS it doesn't list, a key issued, listed or revoked
// without KeysIssue (which answers ErrNoKey or ErrCannotIssue, and lists
// none), a window without View, a fence to another VM without EgressTo, a
// credential without one, a display, another
// pool's VM as From, and a strict URL request its reach can't meet. Each must
// answer ErrUnsupported without a connection, so a driver can't take what its
// Capabilities leave out, unseen without a provider account. The other
// way, a driver that declares a capability and still refuses it, is
// machinetest's to find. Each create refusal is asked both ways: fresh
// where the driver has a base (hcs has none, so it would refuse for the
// missing base and prove nothing), and as a copy of a committed VM where
// it commits. A window is asked of Create and Start, and of Boot where the
// driver refuses it before any lookup (not bootsLookUpFirst). Pause and
// Machine.Dial need a running machine and are left to machinetest. Boot
// with a window on boxd, archil and daytona isn't checked: they read the
// VM before they refuse it.
func TestEveryDriverRefusesWhatItDoesNotDeclare(t *testing.T) {
	for _, name := range machine.Names() {
		t.Run(name, func(t *testing.T) { refusals(t, name, nil) })
	}
	// Every driver declares Commit, so the fake without it covers the
	// refusals of a commit and a copy.
	t.Run("fake-without-commit", func(t *testing.T) {
		refusals(t, "fake", map[string]string{"noCommit": "true"})
	})
	t.Run("boxd-with-accountInGuest", func(t *testing.T) {
		refusals(t, "boxd", map[string]string{"accountInGuest": "true"})
	})
}

func refusals(t *testing.T, name string, values map[string]string) {
	t.Helper()
	d, dials := offline(t, name, values)
	caps := d.Capabilities()
	def, err := machine.DefinitionOf(name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	inst := machine.Instance{ID: "id-x", Name: "vm", Pool: "p", GuestOS: machine.Linux}
	committed := machine.Instance{ID: "id-c", Name: "committed", Pool: "p", GuestOS: machine.Linux}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", what, err)
		}
	}
	create := func(what string, spec machine.InstanceSpec) {
		t.Helper()
		spec.Name = "vm"
		if spec.From != nil || def.TakesBase() {
			_, err := d.Create(ctx, spec)
			refused(what, err)
		}
		if spec.From == nil && caps.Commit {
			spec.From = &committed
			_, err := d.Create(ctx, spec)
			refused(what+", as a copy", err)
		}
	}
	if !def.TakesBase() {
		// Or it makes one, and must say what from (Definition.Base).
		_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
		refused("a fresh VM of a driver that declares no base", err)
	}
	if !caps.Commit {
		_, err := d.Commit(ctx, inst)
		refused("Commit without Commit", err)
		create("a copy without Commit", machine.InstanceSpec{From: &committed})
	}
	if len(caps.Install) == 0 {
		_, err := d.Install(ctx, machine.InstallSpec{GuestOS: machine.Linux}, "vm")
		refused("Install without Install", err)
	}
	for _, os := range []machine.OS{machine.Linux, machine.Windows, machine.Darwin} {
		if len(caps.Install) > 0 && !caps.Installs(os) {
			_, err := d.Install(ctx, machine.InstallSpec{GuestOS: os}, "vm")
			refused(fmt.Sprintf("Install of %s, which Install doesn't list", os), err)
		}
	}
	if caps.Keys.Mode != machine.KeysIssue {
		_, err := d.IssueKey(ctx, machine.IssueRequest{Name: "k", TTL: time.Hour})
		if !errors.Is(err, machine.ErrNoKey) && !errors.Is(err, machine.ErrCannotIssue) {
			t.Errorf("IssueKey without KeysIssue: %v, want ErrNoKey or ErrCannotIssue", err)
		}
		noKeys := func(err error) bool {
			return errors.Is(err, machine.ErrNoKey) || errors.Is(err, machine.ErrCannotIssue)
		}
		if err := d.RevokeKey(ctx, machine.Key{ID: "k", Name: "k", Issued: true}); !noKeys(err) {
			t.Errorf("RevokeKey without KeysIssue: %v, want ErrNoKey or ErrCannotIssue", err)
		}
		if keys, err := d.IssuedKeys(ctx, ""); len(keys) != 0 || err != nil && !noKeys(err) {
			t.Errorf("IssuedKeys without KeysIssue: %d keys, %v; want none, or ErrNoKey or ErrCannotIssue", len(keys), err)
		}
	}
	if !caps.View {
		refused("View without View", d.View(ctx, inst, "t"))
		refused("ViewInstall without View", d.ViewInstall(ctx, "vm", "t", nil))
	}
	if !caps.EgressTo {
		create("a Create fenced to an instance without EgressTo", machine.InstanceSpec{Egress: &machine.EgressTo{Instance: "peer"}})
		create("a Create fenced to another pool's instance without EgressTo", machine.InstanceSpec{Egress: &machine.EgressTo{Pool: "other", Instance: "peer"}})
	}
	// boxd with accountInGuest keeps its pool URL: its VMs are what another
	// configuration's VMs are fenced to.
	if (caps.EgressTo || values["accountInGuest"] == "true") != (caps.URLs.Pool != machine.URLNever) {
		t.Errorf("EgressTo %t with a pool URL %s: only an instance fenced to another has a use for one", caps.EgressTo, caps.URLs.Pool)
	}
	if !caps.URLs.Credential {
		refused("RevokeCredential without a credential", d.RevokeCredential(ctx, "cred-x"))
	}
	if !caps.Display {
		create("a Create shown on a display without Display", machine.InstanceSpec{Start: &machine.BootOptions{GUI: true}})
		_, err := d.Start(ctx, inst, machine.BootOptions{GUI: true})
		refused("a Start shown on a display without Display", err)
		if !slices.Contains(bootsLookUpFirst, name) {
			_, err := d.Boot(ctx, inst, machine.BootOptions{GUI: true})
			refused("a Boot shown on a display without Display", err)
		}
	}
	if caps.Commit {
		from := committed
		from.Pool = "other"
		create("a copy of another pool's VM", machine.InstanceSpec{From: &from})
	}
	for _, scope := range machine.URLScopes {
		var req machine.URLRequest
		switch caps.URLs.Of(scope) {
		case machine.URLNever:
			req = machine.URLRequest{Mode: machine.URLOn, Strict: true}
		case machine.URLAlways:
			req = machine.URLRequest{Mode: machine.URLOff, Strict: true}
		default:
			continue
		}
		var urls machine.URLRequests
		if scope == machine.URLPool {
			urls.Pool = req
		} else {
			urls.Ingress = req
		}
		create(fmt.Sprintf("a strict %s URL %s the driver can't meet", scope, req.Mode), machine.InstanceSpec{URLs: urls})
	}
	if n := dials.Load(); n > 0 {
		t.Errorf("the refusals dialed %d times; a refusal is decided before any connection", n)
	}
}

// bootsLookUpFirst are the drivers whose Boot reads the VM before it
// refuses a window, so offline it fails on the read, not the refusal.
var bootsLookUpFirst = []string{"boxd", "archil", "daytona"}

// listsOffline are the drivers whose VMs are only in their directory
// (Config.Dir), so a listing reaches nothing. Every other driver must dial
// to list, docker its daemon and the rest their provider.
var listsOffline = []string{"fake", "libkrun", "vz", "hcs"}

// offline builds the driver name with each required config field's
// placeholder (or default), values over them, a base where it takes one, a
// placeholder key, and a dialer that refuses and counts every connection.
// One listing is its control: a driver that calls out (any not in
// listsOffline) must dial, so the refusals' count can't be blind, and one that checks keys itself, and
// refuses the placeholder unseen by any provider, is built again as its
// owner, with no key, whose listing must then work offline. The driver
// returned is built after the control, with nothing of it remembered, and
// with its own dialer and count: the control's client may go on redialing
// in the background (gRPC's backoff, boxd), which must not add to the
// refusals' count.
func offline(t *testing.T, name string, values map[string]string) (machine.Driver, *atomic.Int32) {
	t.Helper()
	def, err := machine.DefinitionOf(name)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{}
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
		all[f.Key] = v
	}
	maps.Copy(all, values)
	config, err := machine.ConfigFromValues(name, all)
	if err != nil {
		t.Fatalf("no offline config: %v", err)
	}
	dials := new(atomic.Int32)
	cfg := machine.Config{
		Pool: "p", Dir: t.TempDir(), DriverConfig: config,
		Keys: machine.StaticKey(machine.Key{Secret: "offline-key"}),
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			dials.Add(1)
			return nil, fmt.Errorf("offline: no connection to %s", addr)
		},
	}
	if def.TakesBase() {
		cfg.Base = def.Base.Default
		if cfg.Base == "" {
			cfg.Base = def.Base.Placeholder
		}
		if cfg.Base == "" {
			cfg.Base = "ubuntu:24.04"
		}
	}
	d, err := machine.New(name, cfg)
	if err != nil {
		t.Fatalf("not built offline: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = d.Instances(ctx)
	switch {
	case dials.Load() > 0:
	case errors.Is(err, machine.ErrUnauthorized):
		cfg.Keys = nil
		if d, err = machine.New(name, cfg); err != nil {
			t.Fatalf("not built offline as its owner: %v", err)
		}
		if _, err := d.Instances(ctx); err != nil || dials.Load() > 0 {
			t.Fatalf("a listing as the owner, offline: %v, %d dials", err, dials.Load())
		}
	case slices.Contains(listsOffline, name):
		if err != nil {
			t.Fatalf("a listing offline: %v", err)
		}
	default:
		t.Fatalf("a listing dialed nothing (%v), so the refusals' dial count would be blind; a driver whose VMs are only in its directory belongs in listsOffline", err)
	}
	// A fresh driver for the refusals: a client that remembers the
	// listing's failed connection (gRPC's backoff, boxd) would fail a
	// later call from that memory without dialing, unseen by the count.
	// Its own count, too, so the control's redials can't reach it.
	own := new(atomic.Int32)
	cfg.Dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		own.Add(1)
		return nil, fmt.Errorf("offline: no connection to %s", addr)
	}
	if d, err = machine.New(name, cfg); err != nil {
		t.Fatalf("not built offline again: %v", err)
	}
	return d, own
}
