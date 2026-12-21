package archil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestAPauseArchilAbandonsEndsStartAndPause: a sandbox whose pause Archil
// gives up goes from pausing back to running. A start of it returns once it
// runs, as a start of a running sandbox does, and a pause of it fails at
// once, neither waiting out its caller's deadline.
func TestAPauseArchilAbandonsEndsStartAndPause(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "abandons", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	abandon := func() {
		f.mu.Lock()
		f.sandboxes[0].status = "pausing"
		f.mu.Unlock()
		go func() {
			time.Sleep(1500 * time.Millisecond)
			f.mu.Lock()
			f.sandboxes[0].status = "running"
			f.mu.Unlock()
		}()
	}

	abandon()
	startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	begun := time.Now()
	if _, err := d.Start(startCtx, inst, machine.BootOptions{}); err != nil {
		t.Errorf("a start of a sandbox whose pause Archil abandoned, after %s: %v; want it running", time.Since(begun).Round(time.Second), err)
	}

	abandon()
	m := newMachine(d.api, f.sandboxes[0].id, inst.Name)
	pauseCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	begun = time.Now()
	err = m.Pause(pauseCtx)
	if took := time.Since(begun); err == nil || pauseCtx.Err() != nil {
		t.Errorf("a pause Archil abandoned, after %s: %v; want it to fail as given up before the deadline", took.Round(time.Second), err)
	}
	if got, err := d.State(ctx, inst); err != nil || got != machine.StateRunning {
		t.Errorf("a sandbox whose pause Archil abandoned: %q, %v; want running", got, err)
	}
}

// TestAPauseAskedAndAbandonedFails: a pause the driver asks, which Archil
// takes and then gives up, fails saying so, the sandbox still running.
func TestAPauseAskedAndAbandonedFails(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "asks", "debian:sid")
	inst, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	f.abandonPause = true
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(ctx); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "gave the pause up") {
		t.Fatalf("a pause Archil took and abandoned: %v; want it to fail as given up", err)
	}
	if got, err := d.State(ctx, inst); err != nil || got != machine.StateRunning {
		t.Fatalf("a sandbox whose pause Archil abandoned: %q, %v; want running", got, err)
	}
}

// TestAPauseRefusedOfAStartingSandboxIsTheRefusal: a pause Archil answers 409
// because the sandbox was started again under the call is that conflict, not
// a pause given up: Archil took none.
func TestAPauseRefusedOfAStartingSandboxIsTheRefusal(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "restarts", "debian:sid")
	inst, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.pauseFindsPending = true
	f.mu.Unlock()
	if err := m.Pause(ctx); !isConflict(err) {
		t.Fatalf("a pause Archil refused of a sandbox starting again: %v; want its conflict", err)
	}
	if _, err := d.api.waitFor(ctx, f.sandboxes[0].id, "running"); err != nil {
		t.Fatal(err)
	}
}

// TestAStopHaltsAGuestWhosePauseArchilAbandons: every stop of a sandbox
// whose pause Archil gives up stops it as a running one, its guest halted
// and its writes flushed first.
func TestAStopHaltsAGuestWhosePauseArchilAbandons(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(context.Context, *Driver, *guestMachine) error
	}{
		{"shutdown", func(ctx context.Context, _ *Driver, m *guestMachine) error { return m.Shutdown(ctx, false) }},
		{"kill", func(ctx context.Context, _ *Driver, m *guestMachine) error { return m.Kill(ctx) }},
		{"the driver's own", func(ctx context.Context, d *Driver, m *guestMachine) error { return d.stopAndWait(ctx, m.id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "stops", "debian:sid")
			inst, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
			f.mu.Lock()
			s := f.sandboxes[0]
			f.abandon(s)
			f.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := tc.stop(ctx, d, newMachine(d.api, s.id, inst.Name)); err != nil {
				t.Fatalf("a stop of a sandbox whose pause Archil abandoned: %v", err)
			}
			if got, err := d.State(ctx, inst); err != nil || got != machine.StateStopped {
				t.Fatalf("a sandbox stopped as Archil abandoned its pause: %q, %v; want stopped", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(s.root, fakeStops)); err != nil || string(got) != "halt\nstop\n" {
				t.Fatalf("before the stop: %q, %v; want the guest halted, then stopped", got, err)
			}
		})
	}
}
