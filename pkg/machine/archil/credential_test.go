package archil

import (
	"context"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A credential carries a handle that revokes it alone, and revoking it twice
// is not an error (ADR 26-12-08-286).
func TestRevokeCredentialByHandle(t *testing.T) {
	ctx := context.Background()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "pool", "")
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
	mine := f.driver(t, "mine", "")
	other := f.driver(t, "other", "")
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
