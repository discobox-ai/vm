package local_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

// stuckShimEnv, set, makes this test binary a shim whose machine's Kill does
// not return until the file it names exists. It holds the shim's pool, root
// and driver configuration.
const stuckShimEnv = "DISCO_VM_TEST_STUCK_SHIM"

type stuckShim struct {
	Root, Agent, Release string
}

func TestMain(m *testing.M) {
	if env := os.Getenv(stuckShimEnv); env != "" {
		if err := runStuckShim(env, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runStuckShim(env string, args []string) error {
	var s stuckShim
	if err := json.Unmarshal([]byte(env), &s); err != nil {
		return err
	}
	c := capped{root: s.Root, agent: s.Agent, limit: 1}
	d, err := local.New(machine.Config{Dir: s.Root, Pool: "a", DriverConfig: json.RawMessage(c.config())},
		stuckHypervisor{Hypervisor: &fake.Hypervisor{Agent: s.Agent, BaseName: "stock", MaxRunning: map[machine.OS]int{machine.OS(runtime.GOOS): 1}}, release: s.Release})
	if err != nil {
		return err
	}
	return local.ShimMain(context.Background(), d, args)
}

type stuckHypervisor struct {
	*fake.Hypervisor
	release string
}

func (h stuckHypervisor) Boot(ctx context.Context, inst local.InstanceSpec, opts local.BootOptions) (local.VM, error) {
	vm, err := h.Hypervisor.Boot(ctx, inst, opts)
	if err != nil {
		return nil, err
	}
	return stuckVM{VM: vm, release: h.release}, nil
}

// stuckVM's Kill ignores its context, as vz's and libkrun's do.
type stuckVM struct {
	local.VM
	release string
}

func (v stuckVM) Kill(context.Context) error {
	for {
		if _, err := os.Stat(v.release); err == nil {
			return v.VM.Kill(context.Background())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A removal of a running VM whose Kill never returns gives the kill up and
// is refused, and the VM and its disk stay.
func TestDestroyGivesUpOnAKillThatNeverReturns(t *testing.T) {
	ctx := context.Background()
	c := capped{t: t, root: t.TempDir(), agent: buildAgent(t), limit: 1}
	release := filepath.Join(t.TempDir(), "release")
	env, err := json.Marshal(stuckShim{Root: c.root, Agent: c.agent, Release: release})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(stuckShimEnv, string(env))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := local.New(machine.Config{
		Dir: c.root, Pool: "a",
		ShimCommand:  []string{self},
		DriverConfig: json.RawMessage(c.config()),
	}, &fake.Hypervisor{Agent: c.agent, BaseName: "stock", MaxRunning: map[machine.OS]int{machine.OS(runtime.GOOS): 1}})
	if err != nil {
		t.Fatal(err)
	}
	inst := c.create(d, "one")
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Runs before create's removal: the shim then kills its machine.
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
		select {
		case <-m.Done():
		case <-time.After(30 * time.Second):
			t.Error("the machine did not stop once its kill was released")
		}
	})
	t.Cleanup(local.SetDestroyKillLimit(time.Second))

	destroyed := make(chan error, 1)
	go func() { destroyed <- d.Destroy(ctx, inst) }()
	select {
	case err = <-destroyed:
	case <-time.After(20 * time.Second):
		t.Fatal("a removal is still waiting on a kill that never returns")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a removal whose kill never returns: %v, want DeadlineExceeded", err)
	}
	if _, err := d.Instance(ctx, "one"); err != nil {
		t.Errorf("the VM after its removal was refused: %v", err)
	}
	if _, err := m.Info(ctx); err != nil {
		t.Errorf("its guest after the removal was refused: %v", err)
	}
}
