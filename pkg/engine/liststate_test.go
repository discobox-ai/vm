package engine_test

import (
	"context"
	"testing"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

// stateDriver answers State, and counts how often it is asked.
type stateDriver struct {
	machine.Driver
	asked int
}

func (d *stateDriver) State(context.Context, machine.Instance) (machine.State, error) {
	d.asked++
	return machine.StatePaused, nil
}

// A listed state is used as it is, and the driver is asked only where the
// list read none.
func TestListedStateAsksOnlyWhereTheListReadNone(t *testing.T) {
	d := &stateDriver{}
	e, err := engine.Open(d, "p")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.ListedState(t.Context(), engine.Instance{State: machine.StateRunning}); got != engine.Running || d.asked != 0 {
		t.Errorf("a listed running VM: %q after %d reads, want running after none", got, d.asked)
	}
	if got := e.ListedState(t.Context(), engine.Instance{}); got != engine.Paused || d.asked != 1 {
		t.Errorf("a VM listed with no state: %q after %d reads, want paused after one", got, d.asked)
	}
}
