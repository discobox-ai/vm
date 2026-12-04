package daytona

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Daytona itself. It
// needs DAYTONA_API_KEY and DAYTONA_REGION, so it runs only where both are
// set; it makes sandboxes in a pool of its own and removes them. Not yet
// run against Daytona (DESIGN.md).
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
