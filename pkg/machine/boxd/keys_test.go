package boxd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// TestIsolatedInstances: an isolated VM, and one on networks, are made so,
// fresh and from a committed VM, and a VM created from a committed isolated
// one stays isolated.
func TestIsolatedInstances(t *testing.T) {
	d, _ := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	e, err := engine.Open(d, "")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := e.Create(ctx, engine.CreateOptions{Name: "iso", Bare: true, Networks: []string{"pool"}})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.Bare || len(inst.Networks) != 1 || inst.Networks[0] != "pool" {
		t.Fatalf("created %+v", inst)
	}
	img, err := e.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), img) })
	if _, err := e.Create(ctx, engine.CreateOptions{Name: "open", From: img.Name, Networks: []string{"pool"}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("networks on a restore not asked isolated: %v, want ErrUnsupported", err)
	}
	clone, err := e.Create(ctx, engine.CreateOptions{Name: "clone", From: img.Name, Bare: true, Networks: []string{"pool", "web"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), clone) })
	if got, err := d.Instance(ctx, "clone"); err != nil || !got.Bare || len(got.Networks) != 2 {
		t.Fatalf("a VM created from a committed isolated one: %+v, %v", got, err)
	}
}

// TestFencedInstances: an instance's egress is fenced as its spec asks before
// anything else is done to its machine, fresh and from a committed VM,
// whatever the committed VM's machine had; and a machine boxd does not report
// fenced as asked is destroyed, and Create fails.
func TestFencedInstances(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	e, err := engine.Open(d, "")
	if err != nil {
		t.Fatal(err)
	}
	egress := func(id string) (now, atSettle []string) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		v := fake.vms[id]
		return v.egress, v.egressAtSettle
	}

	inst, err := e.Create(ctx, engine.CreateOptions{
		Name: "sealed", Bare: true, Networks: []string{"pool"}, Egress: &machine.Egress{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if now, atSettle := egress(inst.ID); !slices.Equal(now, []string{"none"}) || !slices.Equal(atSettle, []string{"none"}) {
		t.Fatalf("a fresh machine fenced to nothing has allowlist %q, and %q when it was settled", now, atSettle)
	}
	if inst.Egress == nil || len(inst.Egress.Allow) != 0 {
		t.Fatalf("a fresh machine fenced to nothing reports %+v", inst.Egress)
	}
	img, err := e.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), img) })

	allow := []string{"api.example.com", "*.npmjs.org", "203.0.113.0/24"}
	open, err := e.Create(ctx, engine.CreateOptions{
		From: img.Name, Name: "open", Bare: true, Networks: []string{"pool"}, Egress: &machine.Egress{Allow: allow},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), open) })
	if now, atSettle := egress(open.ID); !slices.Equal(now, allow) || !slices.Equal(atSettle, allow) {
		t.Fatalf("a restore fenced to %q has allowlist %q, and %q when it was settled", allow, now, atSettle)
	}
	if got, err := d.Instance(ctx, "open"); err != nil || got.Egress == nil || !slices.Equal(got.Egress.Allow, allow) {
		t.Fatalf("a restore fenced to %q: %+v, %v", allow, got, err)
	}
	free, err := e.Create(ctx, engine.CreateOptions{Name: "free", From: img.Name, Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), free) })
	if free.Egress != nil {
		t.Fatalf("a restore of a fenced machine's snapshot asked for no fence reports %+v", free.Egress)
	}

	fake.egressIgnored.Store(true)
	for _, ref := range []string{"", img.Name} {
		if _, err := e.Create(ctx, engine.CreateOptions{Name: "leaky", From: ref, Bare: true, Egress: &machine.Egress{}}); err == nil {
			t.Fatalf("a machine from %q whose fence boxd does not report was created", ref)
		}
		if _, err := d.Instance(ctx, "leaky"); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a machine from %q whose fence boxd does not report was left: %v", ref, err)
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

func TestSetEgress(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{
		Name: "dev", Bare: true, Networks: []string{"pool"},
		Egress: &machine.Egress{Allow: []string{"old.example.com"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	state, err := d.State(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	want := machine.Egress{Allow: []string{"new.example.com"}}
	fake.egressRefused.Store(true)
	if _, err := d.SetEgress(ctx, inst, want); status.Code(err) != codes.Unavailable {
		t.Fatalf("provider error was lost: %v", err)
	}
	fake.egressRefused.Store(false)
	fake.egressIgnored.Store(true)
	if _, err := d.SetEgress(ctx, inst, want); err == nil {
		t.Fatal("unchanged provider policy was accepted as a successful update")
	}
	fake.egressIgnored.Store(false)
	closed := machine.Egress{Allow: want.Allow, CloseDNS: true}
	if _, err := d.SetEgress(ctx, inst, closed); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("allowlist with DNS closed: %v", err)
	}
	foreign := inst
	foreign.Pool = "other"
	if _, err := d.SetEgress(ctx, foreign, want); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("changing a foreign VM: %v", err)
	}
	got, err := d.SetEgress(ctx, inst, want)
	if err != nil || !slices.Equal(got.Allow, want.Allow) || got.CloseDNS {
		t.Fatalf("fence read back: %+v, %v", got, err)
	}
	after, err := d.Instance(ctx, inst.Name)
	if err != nil || after.ID != inst.ID || after.Bare != inst.Bare || !slices.Equal(after.Networks, inst.Networks) {
		t.Fatalf("changed machine or networks: %+v, %v", after, err)
	}
	if after, err := d.State(ctx, inst); err != nil || after != state {
		t.Fatalf("changed power state from %s to %s: %v", state, after, err)
	}
}
