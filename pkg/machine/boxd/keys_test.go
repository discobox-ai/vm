package boxd

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// TestAnAPIKeyCannotIssue: boxd refuses key management to an API key, which
// an issued key is, so the driver reports ErrCannotIssue, and lists and
// revokes nothing with one.
func TestAnAPIKeyCannotIssue(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	key, err := d.IssueKey(ctx, machine.IssueRequest{Name: "pool", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	keyed := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(key))
	if _, err := keyed.IssueKey(ctx, machine.IssueRequest{Name: "again", TTL: time.Hour}); !errors.Is(err, machine.ErrCannotIssue) {
		t.Fatalf("an issued key issuing: %v, want ErrCannotIssue", err)
	}
	if _, err := keyed.IssuedKeys(ctx, ""); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("an issued key listing keys: %v, want ErrUnauthorized", err)
	}
	if err := keyed.RevokeKey(ctx, key); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("an issued key revoking itself: %v, want ErrUnauthorized", err)
	}
	if _, err := d.IssueKey(ctx, machine.IssueRequest{Name: "forever"}); err == nil {
		t.Fatal("a key with no TTL was issued")
	}
}

// TestIssuedKeysAreThePools: a key is named for its pool, listed and
// revoked only by its pool's driver, and a key disco-vm did not issue is
// never revoked.
func TestIssuedKeysAreThePools(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	key, err := d.IssueKey(ctx, machine.IssueRequest{Name: "pool", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	name := fake.keys.byID[key.ID].name
	fake.keys.byID["key_mine"] = &fakeKey{id: "key_mine", name: "laptop", secret: "bxd_laptop", kind: "member"}
	fake.mu.Unlock()
	if name != "dvm-default--pool" {
		t.Fatalf("the key is named %q on boxd", name)
	}
	other := fakeKeyed(t, fake, "other", machine.StaticKey(machine.Key{Secret: fakeSession}))
	if keys, err := other.IssuedKeys(ctx, ""); err != nil || len(keys) != 0 {
		t.Fatalf("another pool's keys: %v, %v", keys, err)
	}
	if err := other.RevokeKey(ctx, key); err == nil {
		t.Fatal("another pool revoked the key")
	}
	if err := d.RevokeKey(ctx, machine.Key{ID: "key_mine"}); err == nil {
		t.Fatal("a key disco-vm did not issue was revoked")
	}
	if keys, err := d.IssuedKeys(ctx, "pool"); err != nil || len(keys) != 1 || keys[0].ID != key.ID || keys[0].Expires.IsZero() {
		t.Fatalf("the pool's keys named pool: %v, %v", keys, err)
	}
	if err := d.RevokeKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if _, ok := fake.keys.byID["key_mine"]; !ok || len(fake.keys.byID) != 1 {
		t.Fatalf("after revoking: %d keys, the caller's own kept %t", len(fake.keys.byID), ok)
	}
}

// TestTheKeyIsAskedOnEveryCall: a key replaced in its source is used from the
// next call, with no new driver.
func TestTheKeyIsAskedOnEveryCall(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	first, err := d.IssueKey(ctx, machine.IssueRequest{Name: "first", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.IssueKey(ctx, machine.IssueRequest{Name: "second", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[machine.Key]
	current.Store(&first)
	keyed := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
	if _, err := keyed.Instances(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeKey(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := keyed.Instances(ctx); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("a revoked key: %v, want ErrUnauthorized", err)
	}
	current.Store(&second)
	if _, err := keyed.Instances(ctx); err != nil {
		t.Fatalf("after the key was replaced: %v", err)
	}
	none := fakeKeyed(t, fake, machine.DefaultPool, nil)
	if _, err := none.Instances(ctx); !errors.Is(err, errNoCredentials) {
		t.Fatalf("a driver with no key: %v, want errNoCredentials", err)
	}
}

// TestIsolatedInstances: every VM is made isolated, and a restore of a
// committed one stays so, with accountInGuest too, since boxd's restores are
// one-way.
func TestIsolatedInstances(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	e, err := engine.Open(d, "")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := e.Create(ctx, engine.CreateOptions{Name: "iso"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.AccountInGuest || !fake.machineOf(t, inst).isolated {
		t.Fatalf("created %+v", inst)
	}
	img, err := e.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), img) })
	for name, driver := range map[string]*Driver{"plain": d, "account": holdsAccount(d)} {
		clone, err := driver.Create(ctx, machine.InstanceSpec{Name: name, From: &img})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := d.Instance(ctx, name); err != nil || got.AccountInGuest {
			t.Errorf("a VM made by the %s driver from a committed isolated one: %+v, %v", name, got, err)
		}
		if err := d.Destroy(ctx, clone); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAccountInGuest: with accountInGuest a fresh VM, and a restore of one
// committed from such a VM, are not isolated and report AccountInGuest, the
// driver fences none and says so, and a bare driver restores the same
// committed VM isolated.
func TestAccountInGuest(t *testing.T) {
	bare, fake := fakeDriver(t, t.TempDir())
	d := holdsAccount(bare)
	ctx := t.Context()
	fencedTarget(t, bare)
	if caps := d.Capabilities(); caps.EgressTo || !caps.InMachine || caps.URLs.Pool != machine.URLAlways {
		t.Errorf("with accountInGuest it reports EgressTo %t, InMachine %t, pool URL %q", caps.EgressTo, caps.InMachine, caps.URLs.Pool)
	}
	if caps := bare.Capabilities(); !caps.EgressTo || caps.InMachine {
		t.Errorf("without accountInGuest it reports EgressTo %t, InMachine %t", caps.EgressTo, caps.InMachine)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "fenced", Egress: &machine.EgressTo{Instance: "target"}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a fence with accountInGuest: %v, want ErrUnsupported", err)
	}
	if _, err := d.Instance(ctx, "fenced"); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a refused create left a VM: %v", err)
	}
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "host"})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.AccountInGuest || fake.machineOf(t, inst).isolated {
		t.Errorf("with accountInGuest it made %+v", inst)
	}
	img, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if img.AccountInGuest {
		t.Errorf("a committed VM, of which boxd says no isolation, reports AccountInGuest: %+v", img)
	}
	for name, c := range map[string]struct {
		d     *Driver
		holds bool
	}{"copy": {d, true}, "stripped": {bare, false}} {
		made, err := c.d.Create(ctx, machine.InstanceSpec{Name: name, From: &img})
		if err != nil {
			t.Fatal(err)
		}
		if made.AccountInGuest != c.holds {
			t.Errorf("%s reports AccountInGuest %t, want %t", name, made.AccountInGuest, c.holds)
		}
	}
}

// TestAMachineBoxdDidNotIsolateIsRemoved: a driver without accountInGuest
// removes a machine boxd made without the isolation it asked for, and refuses
// the create, fresh, restored, and fenced.
func TestAMachineBoxdDidNotIsolateIsRemoved(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	fencedTarget(t, d)
	img, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	fake.isolatedIgnored.Store(true)
	for name, spec := range map[string]machine.InstanceSpec{
		"fresh":  {},
		"copy":   {From: &img},
		"fenced": {Egress: &machine.EgressTo{Instance: "target"}},
	} {
		spec.Name = name
		if _, err := d.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", name, err)
		}
		if _, err := d.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
			t.Errorf("%s was left: %v", name, err)
		}
	}
}

// TestDebugHidesAKeysSecret: --debug prints CreateApiKey's answer without
// the key.
func TestDebugHidesAKeysSecret(t *testing.T) {
	resp := &boxdapi.CreateApiKeyResponse{Id: "key_1", ApiKey: "bxd_very-secret"}
	if text := debugText(resp); strings.Contains(text, "very-secret") || !strings.Contains(text, "key_1") {
		t.Fatalf("debug text %s", text)
	}
	if resp.GetApiKey() != "bxd_very-secret" {
		t.Fatal("debugText changed the answer")
	}
}
