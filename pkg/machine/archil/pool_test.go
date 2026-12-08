package archil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// memberDriver is a driver of pool whose host is host, calling the fake.
func (f *fakeAPI) memberDriver(t *testing.T, pool string, host machine.PoolHost) *Driver {
	t.Helper()
	d, err := New(machine.Config{
		Pool: pool, Keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "key-fake"}), Host: &host,
		DriverConfig: json.RawMessage(fmt.Sprintf(`{"region":"aws-us-east-1","baseUrl":%q}`, f.srv.URL)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A member is fenced to its host's port hostname alone, with DNS closed and
// its ingress URL off, and the token minted to learn that hostname is
// revoked; its reach is the hostname, with a token the host's edge honors,
// the address to dial, and TLS terminated on the path (ADR 26-12-01-532
// §4).
func TestAMemberReachesItsHostAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Archil reads the driver's lines with sh")
	}
	ctx := context.Background()
	f := newFakeAPI(t, t.TempDir())
	provider := f.driver(t, "provider", "", false)
	host, err := provider.Create(ctx, machine.InstanceSpec{Name: "pool1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Destroy(context.Background(), host) })
	d := f.memberDriver(t, "pool1", machine.PoolHost{Pool: "provider", Name: "pool1"})
	if caps := d.Capabilities(); !caps.HoldsMember(machine.Linux) || caps.HostAccount {
		t.Fatalf("archil holds linux members, and its host holds nothing of the account; it reports %v and %t", caps.Members, caps.HostAccount)
	}
	// A member has no data volume, however the driver is configured.
	disks, err := New(machine.Config{
		Pool: "pool3", Keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "key-fake"}), Host: &machine.PoolHost{Pool: "provider", Name: "pool1"},
		DriverConfig: json.RawMessage(fmt.Sprintf(`{"region":"aws-us-east-1","baseUrl":%q,"dataDisk":true}`, f.srv.URL)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := disks.Capabilities().Volumes; len(v) != 0 {
		t.Errorf("a members' driver configured for data disks attaches %v", v)
	}

	for name, spec := range map[string]machine.InstanceSpec{
		"networks": {Name: "m0", Networks: []string{"n"}},
		"a fence":  {Name: "m0", Egress: &machine.Egress{Allow: []string{"example.com"}}},
		"a strip":  {Name: "m0", Bare: true},
		"ingress":  {Name: "m0", URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn}}},
		"data":     {Name: "m0", Data: &machine.DataVolume{Bytes: 1 << 30}},
	} {
		if _, err := d.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("a member's create that names %s: %v, not ErrUnsupported", name, err)
		}
	}

	f.mu.Lock()
	minted := len(f.tokens)
	f.mu.Unlock()
	if minted != 0 {
		t.Errorf("refused member creates minted %d tokens", minted)
	}

	m, err := d.Create(ctx, machine.InstanceSpec{Name: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), m) })
	hostSandbox, err := provider.sandboxOf(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	hostname := hostSandbox.ID
	for _, s := range f.sandboxes {
		if s.id == hostSandbox.ID {
			hostname = s.gateways[7302]
		}
	}
	for _, tok := range f.tokens {
		if tok.sandbox == hostSandbox.ID && tok.honored() {
			t.Errorf("the token a member's create minted for its host's hostname, %s, still opens a connection", tok.id)
		}
	}
	f.mu.Unlock()
	if m.Egress == nil || !slices.Equal(m.Egress.Allow, []string{hostname}) || !m.Egress.CloseDNS {
		t.Errorf("a member is fenced to %+v, not to its host's hostname %s alone with DNS closed", m.Egress, hostname)
	}
	sb, err := d.sandboxOf(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	p, err := d.api.network(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ingressOf(p) {
		t.Error("a member's ingress URL is on")
	}

	reach, err := d.Reach(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if reach.URL != "https://"+hostname || reach.Address != "127.0.0.1" || !reach.TLSTerminated || reach.Credential == nil {
		t.Fatalf("a member's reach is %+v, not https://%s at 127.0.0.1 with a credential and TLS terminated", reach, hostname)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, reach.URL+"/", nil)
	req.Header.Set(reach.Credential.Header, reach.Credential.Token)
	resp, err := f.gatewayClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		t.Errorf("the host's edge refused the member's credential: %s", resp.Status)
	}

	// A host made again is at a new hostname, which the member's fence does
	// not name: its reach is refused, and leaves no token minted for it.
	if err := provider.Destroy(ctx, host); err != nil {
		t.Fatal(err)
	}
	if host, err = provider.Create(ctx, machine.InstanceSpec{Name: "pool1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reach(ctx, m); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("the reach of a member fenced to its host's old hostname: %v, not ErrUnsupported", err)
	}
	newHost, err := provider.sandboxOf(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if left := f.honoredTokens(newHost.ID); len(left) != 0 {
		t.Errorf("a refused reach left tokens %v honored", left)
	}

	next, err := d.hostHostname(ctx)
	if err != nil || next == hostname {
		t.Fatalf("replacement hostname %q: %v", next, err)
	}
	if _, err := d.SetEgress(ctx, m, *memberFence(next)); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("rotating the fence while stopped: %v", err)
	}
	if _, err := d.Start(ctx, m, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetEgress(ctx, m, *memberFence("other.example.com")); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("fencing the member to an unrelated host: %v", err)
	}
	got, err := d.SetEgress(ctx, m, *memberFence(next))
	if err != nil || !sameFence(&got, memberFence(next)) {
		t.Fatalf("rotating the member fence: %+v, %v", got, err)
	}
	if got, err := d.Reach(ctx, m); err != nil || got.URL != "https://"+next {
		t.Fatalf("reach to the replacement host: %+v, %v", got, err)
	}

	// A VM of the pool made before it had its host, its ingress URL on, is
	// handed no reach, and nothing is minted for it.
	before := f.driver(t, "pool1", "", false)
	old, err := before.Create(ctx, machine.InstanceSpec{Name: "old"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Destroy(context.Background(), old) })
	if _, err := d.Reach(ctx, old); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("the reach of a VM the boundary does not hold: %v, not ErrUnsupported", err)
	}

	if _, err := d.Reach(ctx, machine.Instance{Name: "nobody"}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("the reach of no member: %v, not ErrNotFound", err)
	}
	if _, err := provider.Reach(ctx, host); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("the reach of a VM of a pool with no host: %v, not ErrUnsupported", err)
	}
	gone := f.memberDriver(t, "pool2", machine.PoolHost{Pool: "provider", Name: "gone"})
	if _, err := gone.Create(ctx, machine.InstanceSpec{Name: "m2"}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a member's create with no host: %v, not ErrNotFound", err)
	}
}
