package archil

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/served"
)

// TestEngineStopOfAPendingSandboxStopsIt: a stop of a sandbox Archil still
// reports pending, which goes on to run, returns only once the sandbox is
// stopped, or fails; it never reports success while the sandbox runs on.
func TestEngineStopOfAPendingSandboxStopsIt(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := f.driver(t, "pending", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sandboxes[0].status = "pending"
	f.mu.Unlock()
	go func() {
		time.Sleep(2 * time.Second)
		f.mu.Lock()
		f.sandboxes[0].status = "running"
		f.mu.Unlock()
	}()

	e := &engine.Engine{Driver: d, Pool: "pending"}
	err = e.Stop(ctx, inst, 10*time.Second)
	time.Sleep(3 * time.Second) // past the fake's move to running
	got, serr := d.State(context.Background(), inst)
	if serr != nil {
		t.Fatal(serr)
	}
	if err == nil && got != machine.StateStopped {
		t.Fatalf("engine.Stop of a pending sandbox returned nil, and the sandbox is %s; want it stopped, or an error", got)
	}
}

// servedOver is the client of d served on a loopback listener.
func servedOver(t *testing.T, d *Driver) *served.Driver {
	t.Helper()
	h, err := served.Handler(d, served.Options{Version: "v1", Allow: served.Ops})
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	client, err := served.New(t.Context(), served.Config{Version: "v1", Dial: func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", l.Addr().String())
	}})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestAPendingSandboxIsStoppedInOrderOnceItRuns: a stop through the driver,
// and one through the served client, whose Attach goes by State, each wait
// for a pending sandbox to run, then halt its guest and stop it.
func TestAPendingSandboxIsStoppedInOrderOnceItRuns(t *testing.T) {
	for _, name := range []string{"driver", "served"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "stops", "debian:sid")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
			var driver machine.Driver = d
			if name == "served" {
				driver = servedOver(t, d)
			}
			f.mu.Lock()
			s := f.sandboxes[0]
			f.startAgain(s)
			f.mu.Unlock()
			if err := (&engine.Engine{Driver: driver, Pool: "stops"}).Stop(ctx, inst, 10*time.Second); err != nil {
				t.Fatalf("a stop of a pending sandbox that goes on to run: %v", err)
			}
			if got, err := d.State(ctx, inst); err != nil || got != machine.StateStopped {
				t.Fatalf("a pending sandbox once stopped: %q, %v; want stopped", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(s.root, fakeStops)); err != nil || string(got) != "halt\nstop\n" {
				t.Fatalf("before the stop: %q, %v; want the guest halted, then stopped", got, err)
			}
		})
	}
}

// TestASandboxThatStaysPendingIsNotReadAsStopped: a sandbox still pending at
// pendingLimit fails State, Attach, and a stop with machine.ErrUnavailable,
// and a caller that gave up first gets its own ctx's error. A forced remove
// still asks Archil to stop it.
func TestASandboxThatStaysPendingIsNotReadAsStopped(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "stuck", "debian:sid")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	setStatus := func(status string) {
		f.mu.Lock()
		f.sandboxes[0].status = status
		f.mu.Unlock()
	}
	setStatus("pending")
	t.Cleanup(func() { setStatus("running") })

	gone, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := d.State(gone, inst); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("the state of a pending sandbox, its caller gone: %v; want the caller's deadline", err)
	}

	d.pendingLimit = 1500 * time.Millisecond
	if got, err := d.State(ctx, inst); !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("the state of a sandbox that stays pending: %q, %v; want ErrUnavailable", got, err)
	}
	if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrUnavailable) || errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("an attach to a sandbox that stays pending: %v; want ErrUnavailable", err)
	}
	for name, driver := range map[string]machine.Driver{"driver": d, "served": servedOver(t, d)} {
		if err := (&engine.Engine{Driver: driver, Pool: "stuck"}).Stop(ctx, inst, time.Second); !errors.Is(err, machine.ErrUnavailable) {
			t.Errorf("%s: a stop of a sandbox that stays pending: %v; want ErrUnavailable", name, err)
		}
	}
	// The fake refuses a stop of a pending sandbox, so the refusal shows
	// that the stop was asked.
	if err := (&engine.Engine{Driver: d, Pool: "stuck"}).Remove(ctx, inst, true); !isConflict(err) {
		t.Errorf("a forced remove of a sandbox that stays pending: %v; want Archil's answer to its stop", err)
	}
}

// TestAPendingSandboxStoppedElsewhereIsWaitedFor: a stop of a pending sandbox
// that something else stops returns once it has stopped, not while it is
// still stopping.
func TestAPendingSandboxStoppedElsewhereIsWaitedFor(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "elsewhere", "debian:sid")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	setStatus := func(status string) {
		f.mu.Lock()
		f.sandboxes[0].status = status
		f.mu.Unlock()
	}
	setStatus("pending")
	time.AfterFunc(500*time.Millisecond, func() { setStatus("stopping") })
	time.AfterFunc(2500*time.Millisecond, func() { setStatus("stopped") })
	if err := (&engine.Engine{Driver: d, Pool: "elsewhere"}).Stop(ctx, inst, 10*time.Second); err != nil {
		t.Fatalf("a stop of a pending sandbox stopped elsewhere: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.sandboxes[0].status; got != "stopped" {
		t.Fatalf("the stop returned with the sandbox %s; want stopped", got)
	}
}

// TestAPendingSandboxThatPausesReadsPausedAndStops: a sandbox that the driver
// reads as pending, then pausing, then paused is paused to State and Attach. A
// stop resumes it, halts its guest, and stops it. Archil pauses a sandbox only
// once it runs, so the driver sees this when the sandbox ran only between two
// of its reads.
func TestAPendingSandboxThatPausesReadsPausedAndStops(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "pauses", "debian:sid")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	s := f.sandboxes[0]
	f.mu.Unlock()
	// pause plays the sandbox pending, then pausing, then paused. Each of the
	// first two lasts longer than the driver waits between its reads.
	pause := func() {
		move := func(from, to string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			if s.status != from {
				return false
			}
			s.status = to
			return true
		}
		f.mu.Lock()
		s.status = "pending"
		f.mu.Unlock()
		time.AfterFunc(1500*time.Millisecond, func() {
			if move("pending", "pausing") {
				time.AfterFunc(1500*time.Millisecond, func() { move("pausing", "paused") })
			}
		})
	}
	waitPaused := func() {
		if _, err := d.api.waitFor(ctx, s.id, "paused"); err != nil {
			t.Fatal(err)
		}
	}

	pause()
	if got, err := d.State(ctx, inst); err != nil || got != machine.StatePaused {
		t.Errorf("the state of a pending sandbox that pauses: %q, %v; want paused", got, err)
	}
	waitPaused()

	pause()
	if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrPaused) {
		t.Errorf("an attach to a pending sandbox that pauses: %v; want ErrPaused", err)
	}
	waitPaused()

	pause()
	if err := (&engine.Engine{Driver: d, Pool: "pauses"}).Stop(ctx, inst, 10*time.Second); err != nil {
		t.Fatalf("a stop of a pending sandbox that pauses: %v", err)
	}
	f.mu.Lock()
	got := s.status
	f.mu.Unlock()
	if got != "stopped" {
		t.Fatalf("the stop returned with the sandbox %s; want stopped", got)
	}
	if got, err := os.ReadFile(filepath.Join(s.root, fakeStops)); err != nil || string(got) != "halt\nstop\n" {
		t.Fatalf("before the stop: %q, %v; want the guest halted, then stopped", got, err)
	}
}

// TestAttachTakesItsWaitOffTheKill: the time Attach waits for a pending
// sandbox comes off the machine's killLimit, so a stop is not held longer
// than it was before Attach waited.
func TestAttachTakesItsWaitOffTheKill(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "limits", "debian:sid")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	f.startAgain(f.sandboxes[0])
	f.mu.Unlock()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.(*guestMachine).killLimit; got > waitLimit-time.Second {
		t.Fatalf("a kill after an attach that waited over a second is bounded by %s; want at least a second less than %s", got, waitLimit)
	}
}
