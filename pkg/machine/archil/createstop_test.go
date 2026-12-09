package archil

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestCreateFailsWhenTheNewSandboxWillNotStop: a create whose sandbox takes
// its stop but never powers off fails once the driver's stop bound runs
// out, with an error saying so, rather than waiting out waitLimit; and its
// undo asks the stop again, so a sandbox that stops at the second ask is
// removed, while one that never stops is left, still running, and the
// error says so (vm#295).
func TestCreateFailsWhenTheNewSandboxWillNotStop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hangs int
		left  int
		says  string
	}{
		{"stops at the second ask", 1, 0, ""},
		{"never stops", 2, 1, "is left"},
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
			_, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
			took := time.Since(start)
			if err == nil {
				t.Fatal("create succeeded with a guest that never stopped")
			}
			if took > 10*time.Second || ctx.Err() != nil {
				t.Fatalf("create returned after %s (ctx err %v): %v; want a failure within the stop bound", took.Round(time.Second), ctx.Err(), err)
			}
			if !strings.Contains(err.Error(), "did not stop within 1s") || !strings.Contains(err.Error(), "running") {
				t.Fatalf("create's error: %v; want it to name the bound and the status Archil last reported", err)
			}
			if got := strings.Contains(err.Error(), "is left"); got != (tc.says != "") {
				t.Fatalf("create's error: %v; want it to say a sandbox is left only when one is", err)
			}
			f.mu.Lock()
			left := len(f.sandboxes)
			f.mu.Unlock()
			if left != tc.left {
				t.Fatalf("%d sandboxes left after the failed create, want %d", left, tc.left)
			}
		})
	}
}
