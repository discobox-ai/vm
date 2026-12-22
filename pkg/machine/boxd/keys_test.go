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

// TestIsolatedInstances: a bare VM is made isolated, and a VM created from a
// committed one that was stays isolated, asked bare or not.
func TestIsolatedInstances(t *testing.T) {
	d, _ := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	e, err := engine.Open(d, "")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := e.Create(ctx, engine.CreateOptions{Name: "iso", Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.Bare {
		t.Fatalf("created %+v", inst)
	}
	img, err := e.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), img) })
	for _, bare := range []bool{true, false} {
		clone, err := e.Create(ctx, engine.CreateOptions{Name: "clone", From: img.Name, Bare: bare})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := d.Instance(ctx, "clone"); err != nil || !got.Bare {
			t.Errorf("a VM created from a committed isolated one, asked bare %t: %+v, %v", bare, got, err)
		}
		if err := d.Destroy(ctx, clone); err != nil {
			t.Fatal(err)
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
