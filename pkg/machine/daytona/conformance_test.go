package daytona

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Daytona itself. It
// needs DAYTONA_API_KEY, DAYTONA_REGION, and DISCO_VM_BASE (a snapshot of a
// Linux VM, since the driver refuses a fresh VM with no base), so it runs
// only where all three are set; it makes sandboxes in a pool of its own and removes them. Not yet
// run against Daytona (DESIGN.md).
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" || os.Getenv(machine.BaseEnv) == "" {
		t.Skipf("set %s, %s (such as us), and %s (a Daytona snapshot of a Linux VM) to run the conformance suite against Daytona", APIKeyEnv, RegionEnv, machine.BaseEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := machine.New("daytona", machine.Config{Pool: "conformance", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		CPUs:       1,
		Memory:     1 << 30,
		Size:       d.(*Driver).size,
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/tmp",
	})
}

// size reads the size Daytona holds a VM's sandbox to, as someone with
// Daytona's API would (GET /api/sandbox/{id}).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	sb, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return sb.CPU, sb.MemoryGiB << 30, nil
}

// TestConformanceFakeAPI runs the conformance suite against the fake
// Daytona, whose sandboxes' commands run on this host (realGuests), and
// finds nothing left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFake(t)
	f.realGuests(t.TempDir())
	f.page = 2 // every listing the suite makes reads several pages
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, sb := range f.sandboxes {
			t.Errorf("sandbox %s (%s) was left behind", sb.Name, sb.State)
		}
	})
	d := f.driver(t)
	d.pool = machine.DefaultPool
	machinetest.Run(t, d, machinetest.Config{
		// Not Daytona's default size, so a size not kept shows.
		CPUs:       3,
		Memory:     3 << 30,
		Size:       d.size,
		Timeout:    30 * time.Second,
		ScratchDir: "/var/lib",
		HostGuest:  "the fake Daytona's guest is a process on this host, on its network and its mounts",
	})
}
