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

// forgetToken has d exchange its key again on its next call, as when the
// token it holds is about to expire. boxd still takes that token.
func forgetToken(d *Driver) {
	t := d.api.tokens
	t.mu.Lock()
	name := t.heldName
	t.held = machine.SavedToken{}
	t.mu.Unlock()
	t.cache.Update(name, func(machine.SavedToken) machine.SavedToken { return machine.SavedToken{} })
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
			// The rest of the create is the second key's. An org key does not
			// find the member key's machine, so the create is undone.
			before := len(fake.made)
			_, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", From: from})
			if (err != nil) != (first == "member") {
				t.Errorf("%s replaced, restored %v: %v", first, restored, err)
			}
			fake.mu.Lock()
			made := fake.made[before:]
			if len(made) != 1 || made[0].maker != keys[first].ID || made[0].shared != (first == "org") {
				t.Errorf("%s replaced, restored %v: made %+v, want one machine of the %s key's", first, restored, made, first)
			}
			if left := len(fake.vms); (left == 0) != (err != nil) {
				t.Errorf("%s replaced, restored %v: %d machines left after %v", first, restored, left, err)
			}
			fake.mu.Unlock()
		}
	}
}

// TestTheKindFollowsTheKeyBehindAStandIn: an embedder may hand the driver a
// stand-in, for an API key or for a token, and swap the real one in on the
// way out. When the real one is replaced by one of the other kind behind the
// same text, the next create is of the new kind: for an API key once its
// token is exchanged again, and for a token at once.
func TestTheKindFollowsTheKeyBehindAStandIn(t *testing.T) {
	for _, standIn := range []string{"API key", "token"} {
		for _, first := range []string{"org", "member"} {
			t.Run(standIn+" of kind "+first, func(t *testing.T) {
				_, fake := fakeDriver(t, t.TempDir())
				second := map[string]string{"org": "member", "member": "org"}[first]
				ctx := t.Context()
				old, replacement := fakeKeyOfKind(fake, first), fakeKeyOfKind(fake, second)
				text := old.Secret
				if standIn == "token" {
					text = "stand-in-token"
					fake.mu.Lock()
					fake.keys.jwts[text] = old.ID
					fake.mu.Unlock()
				}
				d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(machine.Key{Driver: "boxd", Secret: text}))
				create := func(name, maker, kind string) {
					t.Helper()
					if _, err := d.Create(ctx, machine.InstanceSpec{Name: name}); err != nil {
						t.Fatal(err)
					}
					fake.mu.Lock()
					defer fake.mu.Unlock()
					for _, v := range fake.vms {
						if v.name == d.machineName(name) && (v.maker != maker || v.shared != (kind == "org")) {
							t.Errorf("%s: made by %s, shared %v, want by the %s key %s", name, v.maker, v.shared, kind, maker)
						}
					}
				}
				create("before", old.ID, first)

				fake.mu.Lock()
				if standIn == "token" {
					fake.keys.jwts[text] = replacement.ID
				} else {
					fake.keys.byID[old.ID].secret = "bxd_retired"
					fake.keys.byID[replacement.ID].secret = text
				}
				fake.mu.Unlock()
				if standIn == "API key" {
					forgetToken(d)
				}
				create("after", replacement.ID, second)
				if got := d.kind.last(); string(got) != second {
					t.Errorf("the key reads as %s, want %s", got, second)
				}
			})
		}
	}
}

// TestAStandInTokenReplacedDuringACreateUndoesIt: no pin tells which token
// boxd gets for a stand-in token, so when the real one is replaced by one of
// the other kind between the kind's reading and the create, the create fails
// and removes the machine, fresh or restored.
func TestAStandInTokenReplacedDuringACreateUndoesIt(t *testing.T) {
	const text = "stand-in-token"
	for _, first := range []string{"org", "member"} {
		for _, restored := range []bool{false, true} {
			_, fake := fakeDriver(t, t.TempDir())
			ctx := t.Context()
			second := map[string]string{"org": "member", "member": "org"}[first]
			old, replacement := fakeKeyOfKind(fake, first), fakeKeyOfKind(fake, second)
			var from *machine.Instance
			if restored {
				base, err := commitFresh(ctx, fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(old)), "base")
				if err != nil {
					t.Fatal(err)
				}
				from = &base
			}
			behind := func(id string) {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.keys.jwts[text] = id
			}
			behind(old.ID)
			fake.onVars = func() { behind(replacement.ID) }
			d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(machine.Key{Driver: "boxd", Secret: text}))
			_, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", From: from})
			if err == nil || !strings.Contains(err.Error(), "replaced") {
				t.Errorf("%s replaced, restored %v: %v, want an error saying the key was replaced", first, restored, err)
			}
			if all, shared := sharedMachines(fake); all != 0 {
				t.Errorf("%s replaced, restored %v: %d machines left, %d shared", first, restored, all, shared)
			}
		}
	}
}

// TestAMachineTheNewKeyCannotSeeIsNotCalledGone: a member key replaced by an
// org key once the machine is fenced cannot find the private machine, which is
// no proof that it is gone. With an API key the create removes it with the
// token that made it. With a stand-in token there is no such token any more,
// so the error names the machine as possibly left.
func TestAMachineTheNewKeyCannotSeeIsNotCalledGone(t *testing.T) {
	defer func(limit time.Duration) { appearLimit = limit }(appearLimit)
	appearLimit = time.Second
	for _, standIn := range []bool{false, true} {
		_, fake := fakeDriver(t, t.TempDir())
		member, org := fakeKeyOfKind(fake, "member"), fakeKeyOfKind(fake, "org")
		if _, err := holdsAccount(fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(member))).Create(t.Context(), machine.InstanceSpec{Name: "target"}); err != nil {
			t.Fatal(err)
		}
		var current atomic.Pointer[machine.Key]
		current.Store(&member)
		replace := func() { current.Store(&org) }
		// The fence is read back first, so boxd has shown the machine. The
		// target is read before the machine is made, and replaces nothing.
		fake.onGetVM = func() {
			if len(fake.vms) == 2 {
				replace()
			}
		}
		if standIn {
			text := machine.Key{Driver: "boxd", Secret: "stand-in-token"}
			current.Store(&text)
			fake.keys.jwts[text.Secret] = member.ID
			replace = func() { fake.keys.jwts[text.Secret] = org.ID }
		}
		d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
		_, err := d.Create(t.Context(), machine.InstanceSpec{Name: "dev", Egress: &machine.EgressTo{Instance: "target"}})
		if err == nil {
			t.Fatalf("stand-in %v: the create passed", standIn)
		}
		all, _ := sharedMachines(fake)
		all-- // the target
		if named := strings.Contains(err.Error(), "may be left"); named != standIn || (all != 0) != standIn {
			t.Errorf("stand-in %v: %d machines left, named %v: %v", standIn, all, named, err)
		}
	}
}

// TestAnUndoIsMadeAsTheMaker: a machine is destroyed with the token that made
// it, so a token renewed meanwhile changes nothing: a machine boxd has not
// shown yet is waited for, and one that is gone is gone. Once boxd refuses
// that token the current key destroys the machine, and when it does not find
// it, the error names the machine as possibly left.
func TestAnUndoIsMadeAsTheMaker(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		unseen, gone, refused, other bool
		left                         bool
	}{
		{name: "renewed, not shown yet", unseen: true},
		{name: "renewed, gone", gone: true},
		{name: "maker refused", refused: true},
		{name: "maker refused, replaced by an org key", refused: true, other: true, left: true},
		{name: "replaced by an org key", other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fake := fakeDriver(t, t.TempDir())
			ctx := t.Context()
			var current atomic.Pointer[machine.Key]
			member, org := fakeKeyOfKind(fake, "member"), fakeKeyOfKind(fake, "org")
			current.Store(&member)
			d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
			if err != nil {
				t.Fatal(err)
			}
			cred, kind, err := d.keyKind(ctx)
			if err != nil {
				t.Fatal(err)
			}
			by := &maker{cred: cred, kind: kind}
			if tc.gone {
				if err := d.destroyVM(inst.ID, true, by); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unseen {
				fake.unseen.Store(2)
				fake.unlisted.Store(2)
			}
			if tc.refused {
				fake.mu.Lock()
				delete(fake.keys.jwts, cred.bearer)
				fake.mu.Unlock()
			}
			if tc.other {
				current.Store(&org)
			}
			forgetToken(d)
			err = d.destroyVM(inst.ID, !tc.unseen, by)
			if tc.left != (err != nil && strings.Contains(err.Error(), "may be left") && strings.Contains(err.Error(), inst.ID)) || (!tc.left && err != nil) {
				t.Errorf("the undo: %v, want left %v", err, tc.left)
			}
			if all, _ := sharedMachines(fake); (all != 0) != tc.left {
				t.Errorf("%d machines left, want left %v", all, tc.left)
			}
		})
	}
}

// TestTheKindIsReadOncePerToken: creates with the same exchanged token list
// the secrets once.
func TestTheKindIsReadOncePerToken(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	var reads atomic.Int32
	fake.onVars = func() { reads.Add(1) }
	d := fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(fakeKeyOfKind(fake, "org")))
	for _, name := range []string{"one", "two"} {
		if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("the secrets were listed %d times, want once", n)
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
// is read, and an org key's issue no keys, run no driver in a machine, and fence
// no VM.
// They follow a key that is replaced by one of the other kind.
func TestCapabilitiesFollowTheKeysKind(t *testing.T) {
	for name, holds := range map[string]bool{"bare": false, "accountInGuest": true} {
		t.Run(name, func(t *testing.T) { capabilitiesFollowTheKeysKind(t, holds) })
	}
}

func capabilitiesFollowTheKeysKind(t *testing.T, holds bool) {
	t.Helper()
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	var current atomic.Pointer[machine.Key]
	org, member := fakeKeyOfKind(fake, "org"), fakeKeyOfKind(fake, "member")
	current.Store(&org)
	d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
	d.accountInGuest = holds
	expect := func(when string, member bool, keys machine.KeyMode) {
		t.Helper()
		pool := machine.URLNever
		if member {
			pool = machine.URLAlways
		}
		if caps := d.Capabilities(); caps.EgressTo != (member && !holds) || caps.URLs.Pool != pool {
			t.Errorf("%s: EgressTo %v and a pool URL %q, want %v and %q", when, caps.EgressTo, caps.URLs.Pool, member && !holds, pool)
		}
		// Only a machine that holds the account has the metadata adapter,
		// and only a member's has a token that runs the driver.
		if caps := d.Capabilities(); caps.InMachine != (member && holds) || caps.Keys.Mode != keys {
			t.Errorf("%s: InMachine %v and keys %s, want %v and %s", when, caps.InMachine, caps.Keys.Mode, member && holds, keys)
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

// TestAnOrgKeyFencesNoVM: a fenced create with an org key is ErrUnsupported,
// even before the driver has reported so, and touches neither the target nor
// anything else: no run on boxd has shown that the fence holds with one.
func TestAnOrgKeyFencesNoVM(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	key := machine.StaticKey(fakeKeyOfKind(fake, "org"))
	if _, err := fakeKeyed(t, fake, machine.DefaultPool, key).Create(ctx, machine.InstanceSpec{Name: "target"}); err != nil {
		t.Fatal(err)
	}
	d := fakeKeyed(t, fake, machine.DefaultPool, key)
	if !d.Capabilities().EgressTo {
		t.Fatal("the driver knows the key's kind before it has read it")
	}
	_, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", Egress: &machine.EgressTo{Instance: "target"}})
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "org key") {
		t.Errorf("a fenced create with an org key: %v, want ErrUnsupported naming the key", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.vms) != 1 {
		t.Errorf("%d machines, want the target alone", len(fake.vms))
	}
	for _, vm := range fake.vms {
		if len(vm.networks) != 0 {
			t.Errorf("the target was put on %v", vm.networks)
		}
	}
}

// TestURLsAreCheckedByTheKeyThatMakesTheVM: a strict request for a pool URL is
// judged by the kind of the key in use, not by the kind last read: a driver
// that has read none yet refuses it with an org key, and one that last read an
// org key makes it with the member key that replaced it.
func TestURLsAreCheckedByTheKeyThatMakesTheVM(t *testing.T) {
	_, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	var current atomic.Pointer[machine.Key]
	org, member := fakeKeyOfKind(fake, "org"), fakeKeyOfKind(fake, "member")
	current.Store(&org)
	d := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return *current.Load(), nil })
	spec := machine.InstanceSpec{Name: "dev", URLs: machine.URLRequests{Pool: machine.URLRequest{Mode: machine.URLOn, Strict: true}}}
	if _, err := d.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a strict pool URL with an org key: %v, want ErrUnsupported", err)
	}
	if all, _ := sharedMachines(fake); all != 0 {
		t.Fatalf("%d machines made", all)
	}
	current.Store(&member)
	inst, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("a strict pool URL once a member key replaced the org key: %v", err)
	}
	if service, err := d.Service(ctx, inst); err != nil || service.PoolURL == "" {
		t.Errorf("the pool URL is %q: %v", service.PoolURL, err)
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
			if d.Capabilities().Keys.Mode != machine.KeysNone {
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
