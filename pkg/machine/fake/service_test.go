package fake_test

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

// Another socket of the host may take any free port at any time, so a VM's
// service must still be able to listen after one did.
func TestServiceAddressSurvivesAnotherSocket(t *testing.T) {
	ctx := context.Background()
	driver, err := local.New(machine.Config{Dir: t.TempDir()}, &fake.Hypervisor{BaseName: "stock"})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := driver.Create(ctx, machine.InstanceSpec{Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), inst) })
	address, err := driver.Listen(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if port, ok := strings.CutPrefix(address, "tcp:"); ok {
		other, err := (&net.ListenConfig{}).Listen(ctx, "tcp", port)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Close() }()
	}
	if address, err = driver.Listen(ctx, inst); err != nil {
		t.Fatal(err)
	}
	l, err := guest.Listen(address)
	if err != nil {
		t.Fatalf("listen as the VM's service: %v", err)
	}
	_ = l.Close()
}
