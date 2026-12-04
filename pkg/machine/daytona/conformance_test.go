package daytona

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Daytona itself. It
// needs DAYTONA_API_KEY and DAYTONA_REGION, so it runs only where both are
// set, and makes fresh VMs of DISCO_VM_BASE, or of Daytona's default
// snapshot where it is empty, in a pool of its own, and removes them. It
// passed against Daytona on Dec 4, 2026 (DESIGN.md).
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s (such as us) to run the conformance suite against Daytona", APIKeyEnv, RegionEnv)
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
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/tmp",
	})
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
		for _, s := range f.snaps {
			t.Errorf("snapshot %s (%s) was left behind", s.Name, s.State)
		}
	})
	d := f.driver(t)
	d.pool = machine.DefaultPool
	machinetest.Run(t, d, machinetest.Config{
		// Not Daytona's default size, so a size not kept shows.
		CPUs:       3,
		Memory:     3 << 30,
		Timeout:    30 * time.Second,
		ScratchDir: "/var/lib",
		HostGuest:  "the fake Daytona's guest is a process on this host, on its network and its mounts",
	})
}
