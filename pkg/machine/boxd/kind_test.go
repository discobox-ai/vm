package boxd

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// fakeKeyOfKind puts an API key of a kind in the fake org.
func fakeKeyOfKind(fake *fakeAPI, kind string) machine.Key {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	id := "key_of_kind_" + kind
	fake.keys.byID[id] = &fakeKey{id: id, name: id, secret: "bxd_" + kind, kind: kind}
	return machine.Key{Driver: "boxd", ID: id, Secret: "bxd_" + kind}
}

// sharedMachines counts the fake's machines, and those shared with the org.
func sharedMachines(fake *fakeAPI) (all, shared int) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, v := range fake.vms {
		all++
		if v.shared {
			shared++
		}
	}
	return all, shared
}

// TestConformanceFakeAPIOrgKey runs the conformance suite with an org key,
// whose machines are all shared.
func TestConformanceFakeAPIOrgKey(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	// A short directory: unix socket paths are limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "boxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	_, fake := fakeDriver(t, dir)
	fake.maxVMs.Store(4)
	d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
	t.Cleanup(func() {
		if all, _ := sharedMachines(fake); all != 0 {
			t.Errorf("%d machines were left behind", all)
		}
	})
	machinetest.Run(t, d, machinetest.Config{
		CPUs: 4, Memory: 16 << 30, Size: d.size, Pause: d.pause,
		Timeout: 30 * time.Second, PauseHold: 2 * time.Second, ScratchDir: "/scratch",
		StopKeepsGuest:   "the stand-in's guest is a process on this host, which a stop does not end",
		SkipPowerOff:     "the stand-in's guest is a process on this host: powering it off would power off this host",
		UnreachedIngress: true,
		SkipFenceProbe:   "the stand-in's guest is a process on this host, which reaches what the host reaches, fenced or not",
	})
}

// TestAnOrgKeysMachinesAreShared: with an org key a fresh machine and a
// restored one are shared, with no Check first, and a member key's are
// private.
func TestAnOrgKeysMachinesAreShared(t *testing.T) {
	for _, kind := range []string{"member", "org"} {
		t.Run(kind, func(t *testing.T) {
			_, fake := fakeDriver(t, t.TempDir())
			ctx := t.Context()
			d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, kind)))
			want := 0
			if kind == "org" {
				want = 1
			}
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "fresh"})
			if err != nil {
				t.Fatal(err)
			}
			if all, shared := sharedMachines(fake); all != 1 || shared != want {
				t.Fatalf("a fresh VM: %d machines, %d shared, want 1 and %d", all, shared, want)
			}
			base, err := d.Commit(ctx, inst)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &base}); err != nil {
				t.Fatal(err)
			}
			if all, shared := sharedMachines(fake); all != 1 || shared != want {
				t.Fatalf("a restored VM: %d machines, %d shared, want 1 and %d", all, shared, want)
			}
		})
	}
}

// TestAnOrgKeysMachineNotSharedIsRemoved: a create with an org key whose
// machine boxd shows it and does not report shared fails and removes it,
// fresh and restored.
func TestAnOrgKeysMachineNotSharedIsRemoved(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	fake.unshared.Store(true)
	fake.privateShown.Store(true)
	for _, from := range []*machine.Instance{nil, &base} {
		_, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", From: from})
		if err == nil || !strings.Contains(err.Error(), "org key") || !strings.Contains(err.Error(), "shared") {
			t.Errorf("from %v: %v, want an error saying the org key's machine is not shared", from, err)
		}
		if all, _ := sharedMachines(fake); all != 0 {
			t.Errorf("from %v: %d machines left", from, all)
		}
	}
}

// TestAnOrgKeysMachineItCannotFindIsNamed: a create with an org key whose
// machine boxd makes private and then hides from the key fails, saying why it
// may be hidden and that the machine may be left, by its ID.
func TestAnOrgKeysMachineItCannotFindIsNamed(t *testing.T) {
	defer func(limit time.Duration) { appearLimit = limit }(appearLimit)
	appearLimit = time.Second
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	fake.unshared.Store(true)
	for name, from := range map[string]*machine.Instance{"fresh": nil, "restored": &base} {
		_, err := d.Create(ctx, machine.InstanceSpec{Name: name, From: from})
		if err == nil || !strings.Contains(err.Error(), "org key") || !strings.Contains(err.Error(), "may be left") {
			t.Errorf("%s: %v, want an error saying the org key may not find the machine, and that it may be left", name, err)
		}
	}
	if all, _ := sharedMachines(fake); all != 2 {
		t.Errorf("%d machines, want the two the key cannot find", all)
	}
}

// TestAMachineIsMadeWithTheKeyWhoseKindWasRead: a key replaced by one of the
// other kind once the kind is read does not make the machine, fresh or
// restored, so a member key never makes one shared.
func TestAMachineIsMadeWithTheKeyWhoseKindWasRead(t *testing.T) {
	defer func(limit time.Duration) { appearLimit = limit }(appearLimit)
	appearLimit = time.Second
	for _, first := range []string{"org", "member"} {
		for _, restored := range []bool{false, true} {
			_, fake := fakeDriver(t, t.TempDir())
			ctx := t.Context()
			keys := map[string]machine.Key{"org": fakeKeyOfKind(fake, "org"), "member": fakeKeyOfKind(fake, "member")}
			var from *machine.Instance
			if restored {
				base, err := commitFresh(ctx, fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(keys[first])), "base")
				if err != nil {
					t.Fatal(err)
				}
				from = &base
			}
			second := map[string]string{"org": "member", "member": "org"}[first]
			var replaced atomic.Bool
			fake.onVars = func() { replaced.Store(true) }
			d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) {
				if replaced.Load() {
					return keys[second], nil
				}
				return keys[first], nil
			})
			// The rest of the create is the second key's, and an org key
			// does not find the member key's machine.
			if _, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", From: from}); (err != nil) != (first == "member") {
				t.Errorf("%s replaced, restored %v: %v", first, restored, err)
			}
			fake.mu.Lock()
			for _, v := range fake.vms {
				if v.maker != keys[first].ID || v.shared != (first == "org") {
					t.Errorf("%s replaced, restored %v: made by %s, shared %v", first, restored, v.maker, v.shared)
				}
			}
			if len(fake.vms) != 1 {
				t.Errorf("%s replaced, restored %v: %d machines, want 1", first, restored, len(fake.vms))
			}
			fake.mu.Unlock()
		}
	}
}

// TestAPlain403IsNoKind: a proxy in the path that answers the listing with an
// HTTP 403, which gRPC reports as PermissionDenied too, says nothing of the
// key, so Check and Create fail and a member key makes no shared machine.
// The fake's own refusal, over the same server, is an org key's.
func TestAPlain403IsNoKind(t *testing.T) {
	fake := newFakeAPI(t.TempDir())
	fake.region = "fra"
	srv := serveFakeTLS(t, fake)
	tokens := fake.tokenServer()
	t.Cleanup(tokens.Close)
	fake.tokenURL = tokens.URL
	fake.regions = []*boxdapi.Region{{Id: "fra", ApiEndpoint: fake.addr, Home: true, OrgState: "enabled"}}
	var refusing atomic.Bool
	counting := srv.Config.Handler.(*countingHandler)
	api := counting.next
	counting.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refusing.Load() && strings.HasSuffix(r.URL.Path, "/ListVars") {
			http.Error(w, "this request needs approval", http.StatusForbidden)
			return
		}
		api.ServeHTTP(w, r)
	})
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	for _, kind := range []string{"member", "org"} {
		d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, kind)))
		d.api.creds = credentials.NewClientTLSFromCert(roots, "")
		refusing.Store(true)
		_, create := d.Create(t.Context(), machine.InstanceSpec{Name: "dev"})
		for name, err := range map[string]error{"check": d.Check(t.Context()), "create": create} {
			if err == nil || !strings.Contains(err.Error(), "list the secrets") {
				t.Errorf("%s key, %s behind a 403: %v, want the listing's error", kind, name, err)
			}
		}
		if all, _ := sharedMachines(fake); all != 0 {
			t.Errorf("%s key: %d machines made behind a 403", kind, all)
		}
		refusing.Store(false)
		if err := d.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := d.kind.last(); string(got) != kind {
			t.Errorf("a %s key read as %s", kind, got)
		}
	}
}

// TestCapabilitiesFollowTheKeysKind: they are a member key's until the kind
// is read, and an org key's issue no keys and run no driver in a machine.
// They follow a key that is replaced by one of the other kind.
func TestCapabilitiesFollowTheKeysKind(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	var current atomic.Pointer[machine.Key]
	org, member := fakeKeyOfKind(fake, "org"), fakeKeyOfKind(fake, "member")
	current.Store(&org)
	d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
	expect := func(when string, inMachine bool, keys machine.KeyMode) {
		t.Helper()
		if caps := d.Capabilities(); caps.InMachine != inMachine || caps.Keys.Mode != keys {
			t.Errorf("%s: InMachine %v and keys %s, want %v and %s", when, caps.InMachine, caps.Keys.Mode, inMachine, keys)
		}
	}
	expect("before the kind is read", true, machine.KeysIssue)
	if err := d.Check(ctx); err != nil {
		t.Fatalf("check with an org key: %v", err)
	}
	expect("with an org key", false, machine.KeysNone)
	current.Store(&member)
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	expect("once a member key replaced it", true, machine.KeysIssue)
	if all, shared := sharedMachines(fake); all != 1 || shared != 0 {
		t.Errorf("the member key made %d machines, %d shared, want 1 private", all, shared)
	}
}

// TestAnOrgKeyManagesNoKeys: every key operation is ErrCannotIssue.
func TestAnOrgKeyManagesNoKeys(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
	_, issue := d.IssueKey(ctx, machine.IssueRequest{Name: "pool", TTL: time.Hour})
	_, list := d.IssuedKeys(ctx, "")
	for name, err := range map[string]error{"issue": issue, "list": list, "revoke": d.RevokeKey(ctx, machine.Key{ID: "key_x"})} {
		if !errors.Is(err, machine.ErrCannotIssue) || !strings.Contains(err.Error(), "org key") {
			t.Errorf("%s: %v, want ErrCannotIssue naming the org key", name, err)
		}
	}
}

// TestAnOrgKeyPassesCheckWithSecretsUnseen: the org's host-bound secrets,
// which fail a member key's Check, are not visible to an org key, whose Check
// passes.
func TestAnOrgKeyPassesCheckWithSecretsUnseen(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	fake.setSecret("STRIPE_KEY", "all", "api.stripe.com")
	if err := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org"))).Check(t.Context()); err != nil {
		t.Errorf("an org key: %v", err)
	}
	err := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "member"))).Check(t.Context())
	if err == nil || !strings.Contains(err.Error(), "member key") {
		t.Errorf("a member key: %v, want a refusal naming the kind", err)
	}
}

// TestAFailedListingIsNoKind: a listing that fails for any reason but
// PermissionDenied fails Check, Create, and the key operations with boxd's
// error, makes nothing, and is asked again.
func TestAFailedListingIsNoKind(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.Internal, codes.Unauthenticated, codes.Unimplemented} {
		t.Run(code.String(), func(t *testing.T) {
			_, fake := fakeDriver(t, t.TempDir())
			ctx := t.Context()
			d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
			fake.varsErr = status.Error(code, "not now")
			_, create := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
			_, issue := d.IssueKey(ctx, machine.IssueRequest{Name: "pool", TTL: time.Hour})
			for name, err := range map[string]error{"check": d.Check(ctx), "create": create, "issue": issue} {
				if status.Code(err) != code {
					t.Errorf("%s: %v, want boxd's %s", name, err, code)
				}
			}
			if all, _ := sharedMachines(fake); all != 0 {
				t.Errorf("%d machines made with a key of no known kind", all)
			}
			fake.varsErr = nil
			if err := d.Check(ctx); err != nil {
				t.Fatal(err)
			}
			if d.Capabilities().InMachine {
				t.Error("the org key is not read as one once boxd answers")
			}
		})
	}
}

// TestATokensClaimMustAgree: a scope_kind claim that disagrees with the
// listing is an error; one that agrees, one of no kind the driver knows, and
// none at all are not.
func TestATokensClaimMustAgree(t *testing.T) {
	jwt := func(claims string) string {
		return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
	}
	for _, c := range []struct {
		kind, claims string
		refused      bool
	}{
		{"org", `{"scope_kind":"org"}`, false},
		{"org", `{"scope_kind":"member"}`, true},
		{"member", `{"scope_kind":"member"}`, false},
		{"member", `{"scope_kind":"org"}`, true},
		{"org", `{"scope_kind":"team"}`, false},
		{"org", `{"scope_kind":7}`, false},
		{"member", `{"sub":"x"}`, false},
	} {
		_, fake := fakeDriver(t, t.TempDir())
		key, token := fakeKeyOfKind(fake, c.kind), jwt(c.claims)
		fake.mu.Lock()
		fake.keys.jwts[token] = key.ID
		fake.mu.Unlock()
		d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(machine.Key{Driver: "boxd", Secret: token}))
		err := d.Check(t.Context())
		if refused := err != nil; refused != c.refused {
			t.Errorf("a %s key whose token claims %s: %v, want refused %v", c.kind, c.claims, err, c.refused)
		}
		if c.refused {
			if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "dev"}); err == nil {
				t.Errorf("a %s key whose token claims %s made a machine", c.kind, c.claims)
			}
		}
	}
}
