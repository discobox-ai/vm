package boat

import (
	"context"
	"net/http"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Boat itself. It needs
// BOAT_API_KEY, so it runs only where that is set, and makes fresh VMs of
// Boat's Ubuntu at its small size in a pool of its own, and removes them.
// A trial account runs two sandboxes at once and makes 25 an hour, which
// the suite's creates may reach: a create past either waits or fails
// (ErrCapacity), so run it on a paid plan, or with nothing else running.
// Its fences run too, which need a key with network.write and Boat's
// $500/month plan: set BOAT_NETWORK_CONTROLS=false on a cheaper one.
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" {
		t.Skipf("set %s to run the conformance suite against Boat", APIKeyEnv)
	}
	config, err := machine.ConfigFromValues("boat", machine.ConfigFromEnv("boat"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Keys: machine.KeyFromEnv("boat"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		CPUs:       2,
		Memory:     4 << 30,
		Size:       d.size,
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/lib",
		// Boat's edge answers 404 for a URL whose token is not the port's.
		URLRefusalStatus: http.StatusNotFound,
		// Boat's cap is the account's, shared by everything it runs.
		SkipMaxMachines: "Boat caps the sandboxes an account runs at once (two on a trial), shared by everything the account runs",
		// Not yet run on Boat, so its first run tells whether Boat reads a
		// guest that powered itself off as stopped.
		PowerOff: []string{"systemctl", "poweroff"},
	})
}

// size reads the size Boat holds a VM's sandbox to, as someone with Boat's
// API would (GET /sandboxes/{id}: vcpu and memoryGB).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	sb, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return sb.VCPU, sb.memory(), nil
}

// TestConformanceFakeAPI runs the conformance suite against the fake Boat,
// whose listing pages two at a time and lags a create and a delete, whose
// reads answer a sandbox just started provisioned again, and finds nothing
// left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Boat's guests run on the host, and Boat's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	f.lag = 50 * time.Millisecond
	f.staleStarts = 2
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.deleted.IsZero() {
				t.Errorf("sandbox %s (%s) was left behind", s.name, s.state)
			}
		}
	})
	d := f.driver(t, machine.DefaultPool)
	machinetest.Run(t, d, machinetest.Config{
		CPUs:       2,
		Memory:     4 << 30,
		Size:       d.size,
		Timeout:    30 * time.Second,
		ScratchDir: "/var/lib",
		HostGuest:  "the fake Boat's guest is a process on this host, on its network and its mounts",
		URLClient:  f.edge.Client(),
		// As Boat's edge.
		URLRefusalStatus: http.StatusNotFound,
	})
}
