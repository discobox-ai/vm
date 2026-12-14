package daytona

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

// TestConformance runs the conformance suite against Daytona itself. It
// needs DAYTONA_API_KEY and DAYTONA_REGION, so it runs only where both are
// set, and makes fresh VMs of DISCO_VM_BASE, or of Daytona's default image
// where it is empty, in a pool of its own, and removes them.
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s (such as us-east) to run the conformance suite against Daytona", APIKeyEnv, RegionEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		CPUs:       2,
		Memory:     2 << 30,
		Size:       d.size,
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/lib",
		Pause:      d.pause,
		// Run on Daytona Dec 14, 2026: running for over five minutes.
		SkipPowerOff: "Daytona goes on reading a guest that powered itself off as running",
		// Daytona answers a signed URL's token it does not honor 404.
		URLRefusalStatus: http.StatusNotFound,
		// With the token removed the hostname names nothing, and its proxy
		// fails to reach it (TestTokensAfterACommit shows no guest sees it).
		URLRemovedStatus: http.StatusBadGateway,
	})
}

// size reads the size Daytona holds a VM's sandbox to, as someone with
// Daytona's API would (GET /sandboxes/{id}).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	sb, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return sb.vcpus(), sb.memory(), nil
}

// pause pauses a VM's sandbox as Daytona does when its timeout runs out,
// by Daytona's own pause (POST .../pause), which answers 202 and goes
// through pausing.
func (d *Driver) pause(ctx context.Context, inst machine.Instance) error {
	return d.api.pause(ctx, inst.ID)
}

// TestConformanceFakeAPI runs the conformance suite against the fake
// Daytona, whose listing pages two at a time and lags a create and a
// delete, whose reads answer a sandbox just started assigned again, and
// finds nothing left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	f.lag = 50 * time.Millisecond
	f.pendingFence = true
	f.bootingFence = 2
	f.staleStarts = 2
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.status != statusDeleted {
				t.Errorf("sandbox %s (%s) was left behind", s.name, s.status)
			}
		}
	})
	d := f.driver(t, machine.DefaultPool, "")
	machinetest.Run(t, d, machinetest.Config{
		// Not the fake's default size, so a size not kept shows.
		CPUs:             3,
		Memory:           3 << 30,
		Size:             d.size,
		Timeout:          30 * time.Second,
		ScratchDir:       "/var/lib",
		HostGuest:        "the fake Daytona's guest is a process on this host, on its network and its mounts",
		Pause:            d.pause,
		URLClient:        f.gatewayClient(),
		Credentials:      func(_ context.Context, inst machine.Instance) ([]string, error) { return f.honoredTokens(inst.ID), nil },
		URLRefusalStatus: http.StatusNotFound,
		// With the token removed the hostname names nothing, and its proxy
		// fails to reach it (TestTokensAfterACommit shows no guest sees it).
		URLRemovedStatus: http.StatusBadGateway,
	})
}
