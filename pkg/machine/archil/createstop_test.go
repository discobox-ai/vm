package archil

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestCreateFailsWhenTheNewSandboxWillNotStop: a create whose sandbox takes
// its stops but never powers off fails once both asks of the driver's stop
// bound run out, with an error saying so and that the sandbox is left,
// rather than waiting out waitLimit, and its undo does not wait for a stop
// again; a sandbox that stops at the second ask is a create that succeeds
// (vm#295).
func TestCreateFailsWhenTheNewSandboxWillNotStop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hangs int
		fails bool
	}{
		{"stops at the second ask", 1, false},
		{"never stops", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "hang", "debian:sid")
			d.stopLimit = time.Second
			f.mu.Lock()
			f.hangStops = tc.hangs
			f.mu.Unlock()
			t.Cleanup(func() {
				f.mu.Lock()
				for _, s := range f.sandboxes {
					s.status = "stopped"
				}
				f.mu.Unlock()
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			start := time.Now()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
			took := time.Since(start)
			if ctx.Err() != nil || took > 10*time.Second {
				t.Fatalf("create returned after %s (ctx err %v): %v; want it within the stop bound", took.Round(time.Second), ctx.Err(), err)
			}
			f.mu.Lock()
			left, stops := len(f.sandboxes), 0
			if left == 1 {
				stops = f.sandboxes[0].stops
			}
			f.mu.Unlock()
			if !tc.fails {
				if err != nil {
					t.Fatalf("a sandbox that stopped at the second ask: %v", err)
				}
				if got, err := d.State(ctx, inst); err != nil || got != machine.StateStopped {
					t.Fatalf("its VM: %q, %v; want stopped", got, err)
				}
				return
			}
			if err == nil {
				t.Fatal("create succeeded with a guest that never stopped")
			}
			if !errors.Is(err, errNotStopped) || !strings.Contains(err.Error(), "within 2s of its stop, asked twice: Archil reports it running") || !strings.Contains(err.Error(), "is left") {
				t.Fatalf("create's error: %v; want it to name the bound, Archil's status, and the sandbox left", err)
			}
			if left != 1 || stops != 0 {
				t.Fatalf("%d sandboxes left, stopped %d times; want the running one left, never stopped", left, stops)
			}
			if took > 5*time.Second {
				t.Fatalf("create took %s; its undo must not wait for the stop again", took.Round(time.Second))
			}
		})
	}
}
