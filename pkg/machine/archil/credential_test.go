package archil

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A credential carries a handle that revokes it alone, and revoking it twice
// is not an error (ADR 26-12-08-286).
func TestRevokeCredentialByHandle(t *testing.T) {
	ctx := context.Background()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "pool", "", false)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if a.Credential.ID == "" || a.Credential.ID == b.Credential.ID || strings.Contains(a.Credential.ID, a.Credential.Token) {
		t.Fatalf("credential IDs %q and %q: want two, neither holding a token", a.Credential.ID, b.Credential.ID)
	}
	before := len(f.honoredTokens(sb.ID))
	for i := range 2 {
		if err := d.RevokeCredential(ctx, a.Credential.ID); err != nil {
			t.Fatalf("revoke %d: %v", i+1, err)
		}
	}
	if got := len(f.honoredTokens(sb.ID)); got != before-1 {
		t.Errorf("honored tokens %d -> %d, want exactly one fewer", before, got)
	}
	// Once the VM is gone its credential's revoke is still nothing to do.
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeCredential(ctx, b.Credential.ID); err != nil {
		t.Errorf("revoke after the VM is destroyed: %v", err)
	}
}

// A handle that is malformed, or names a sandbox of another pool, is
// refused, and revokes nothing.
func TestRevokeCredentialRefusesStrangers(t *testing.T) {
	ctx := context.Background()
	f := newFakeAPI(t, t.TempDir())
	mine := f.driver(t, "mine", "", false)
	other := f.driver(t, "other", "", false)
	inst, err := other.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Destroy(context.Background(), inst) })
	sb, err := other.sandboxOf(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := other.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "nocolon", ":tok", "sbx:", svc.Credential.ID} {
		if err := mine.RevokeCredential(ctx, id); err == nil {
			t.Errorf("revoke %q from another pool: no error", id)
		}
	}
	if len(f.honoredTokens(sb.ID)) == 0 {
		t.Error("a refused revoke revoked the token")
	}
}

// A member's credential is minted on its host's sandbox by Reach, and
// revoking it by handle retires it alone: committing or destroying the
// member does not, and the host's other tokens stay.
func TestRevokeMembersReachCredential(t *testing.T) {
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
	hs, err := provider.sandboxOf(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	d := f.memberDriver(t, "pool1", machine.PoolHost{Pool: "provider", Name: "pool1"})
	m, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	// A token the host serves its running sandboxes with, which is not the
	// build's.
	svc, err := provider.Service(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	reach, err := d.Reach(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if reach.Credential == nil || reach.Credential.ID == "" {
		t.Fatalf("a member's reach has no credential handle: %+v", reach.Credential)
	}
	before := len(f.honoredTokens(hs.ID))
	if err := d.RevokeCredential(ctx, reach.Credential.ID); err != nil {
		t.Fatal(err)
	}
	if got := len(f.honoredTokens(hs.ID)); got != before-1 {
		t.Errorf("host's honored tokens %d -> %d, want exactly one fewer", before, got)
	}
	if err := d.Destroy(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeCredential(ctx, reach.Credential.ID); err != nil {
		t.Errorf("revoke again after the member is gone: %v", err)
	}
	// The host's own listener credential outlives it.
	if err := provider.RevokeCredential(ctx, svc.Credential.ID); err != nil {
		t.Error(err)
	}
}
