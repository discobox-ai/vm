package engine_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
)

// breaking is a driver whose Start fails as told: it does not resume
// (resume), or the machine it returns fails a copy into its guest (write),
// an orderly shutdown (shutdown), or a kill (kill, or hang: one that waits
// until its ctx ends), as a provider that stopped answering would; onShutdown
// sees the shutdown asked. A machine it attaches to fails the same way.
// Everything else is its Driver's.
type breaking struct {
	machine.Driver
	resume, write, shutdown, kill, destroy error
	hang                                   bool
	// onShutdown, if set, is called as the machine is asked to shut down.
	onShutdown func()
	// killAfter is how long a kill takes, as a provider's asynchronous
	// stop does, before the machine is killed; killLimit, if set, is the
	// driver's Capabilities.KillLimit.
	killAfter, killLimit time.Duration
}

func (d *breaking) Capabilities() machine.Capabilities {
	caps := d.Driver.Capabilities()
	if d.killLimit > 0 {
		caps.KillLimit = d.killLimit
	}
	return caps
}

func (d *breaking) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	m, err := d.Driver.Attach(ctx, inst)
	if err != nil {
		return nil, err
	}
	return &broken{Machine: m, d: d}, nil
}

func (d *breaking) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if d.resume != nil {
		return nil, d.resume
	}
	m, err := d.Driver.Start(ctx, inst, opts)
	if err != nil {
		return nil, err
	}
	return &broken{Machine: m, d: d}, nil
}

func (d *breaking) Destroy(ctx context.Context, inst machine.Instance) error {
	if d.destroy != nil {
		return d.destroy
	}
	return d.Driver.Destroy(ctx, inst)
}

// broken is a machine of breaking's.
type broken struct {
	machine.Machine
	d *breaking
}

func (m *broken) CopyTo(ctx context.Context, dir string, tar io.Reader) error {
	if m.d.write != nil {
		return m.d.write
	}
	return m.Machine.CopyTo(ctx, dir, tar)
}

func (m *broken) Shutdown(ctx context.Context, reboot bool) error {
	if m.d.onShutdown != nil {
		m.d.onShutdown()
	}
	if m.d.shutdown != nil {
		return m.d.shutdown
	}
	return m.Machine.Shutdown(ctx, reboot)
}

func (m *broken) Kill(ctx context.Context) error {
	if m.d.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if m.d.kill != nil {
		return m.d.kill
	}
	if m.d.killAfter > 0 {
		select {
		case <-time.After(m.d.killAfter):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return m.Machine.Kill(ctx)
}

// pausedBehind starts a fake instance and pauses it, and returns an engine
// on a breaking driver over the same fake, which the test sets to fail.
func pausedBehind(t *testing.T, name string) (*engine.Engine, *breaking, engine.Instance) {
	t.Helper()
	return behind(t, name, true)
}

// runningBehind is pausedBehind with the instance left running.
func runningBehind(t *testing.T, name string) (*engine.Engine, *breaking, engine.Instance) {
	t.Helper()
	return behind(t, name, false)
}

func behind(t *testing.T, name string, pause bool) (*engine.Engine, *breaking, engine.Instance) {
	t.Helper()
	ctx := context.Background()
	e, _ := fakeEngine(t)
	inst, err := e.Create(ctx, engine.CreateOptions{From: "app", Name: name})
	if err != nil {
		t.Fatal(err)
	}
	base := e.Driver
	t.Cleanup(func() {
		if m, err := base.Attach(context.Background(), inst); err == nil {
			_ = m.Kill(context.Background())
		}
		_ = base.Destroy(context.Background(), inst)
	})
	if err := e.Start(ctx, inst, engine.StartOptions{Timeout: 30 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if pause {
		if err := fake.Pause(ctx, base, inst); err != nil {
			t.Fatal(err)
		}
	}
	d := &breaking{Driver: base}
	e.Driver = d
	return e, d, inst
}

var (
	errWrite = errors.New("the copy into the guest failed")
	errKill  = errors.New("the provider refused the kill")
	errDown  = errors.New("the provider refused the shutdown")
	errStuck = errors.New("the provider would not resume it")
)

// A resume whose service file cannot be written, and whose kill fails too,
// says plainly that the instance may still be running, with both errors.
func TestResumeThatCannotTellItsServiceNorStopSaysSo(t *testing.T) {
	e, d, inst := pausedBehind(t, "unkillable")
	d.write, d.kill = errWrite, errKill
	err := e.Start(context.Background(), inst, engine.StartOptions{Timeout: 30 * time.Second})
	want := "instance unkillable resumed, but its service file could not be written, and stopping it failed, so it may still be running; stop it: "
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, errWrite) || !errors.Is(err, errKill) {
		t.Fatalf("a resume that can be neither told nor stopped: %v, want %q wrapping both errors", err, want)
	}
	if got := e.State(context.Background(), inst); got != engine.Running {
		t.Fatalf("an instance whose kill failed is %s; this test expects it left running", got)
	}
}

// Stop of a paused instance resumes it and fails closed: one that cannot be
// shut down in order is forced off and ends stopped; one that can be
// neither says plainly it was resumed and may still be running.
func TestStopOfAPausedInstanceFailsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("forced off", func(t *testing.T) {
		e, d, inst := pausedBehind(t, "forced")
		d.shutdown = errDown
		if err := e.Stop(ctx, inst, time.Second); err == nil || !strings.Contains(err.Error(), "forced off") {
			t.Fatalf("stop of a paused instance that would not shut down: %v, want it forced off", err)
		}
		if got := e.State(ctx, inst); got != engine.Stopped {
			t.Fatalf("a paused instance forced off is %s, want stopped", got)
		}
	})
	t.Run("neither", func(t *testing.T) {
		e, d, inst := pausedBehind(t, "stuck")
		d.shutdown, d.kill = errDown, errKill
		err := e.Stop(ctx, inst, time.Second)
		want := "instance stuck was resumed to stop it, but it could not be stopped, so it may still be running; stop it again: "
		if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, errKill) {
			t.Fatalf("stop of a paused instance that can be neither shut down nor killed: %v, want %q", err, want)
		}
		if got := e.State(ctx, inst); got != engine.Running {
			t.Fatalf("an instance whose kill failed is %s; this test expects it left running", got)
		}
	})
}

// Remove with force of a paused instance that does not resume destroys it as
// it is, as is one resumed that could not be stopped. A Destroy that fails
// keeps it.
func TestRemoveForceOfAPausedInstance(t *testing.T) {
	ctx := context.Background()
	t.Run("does not resume", func(t *testing.T) {
		e, d, inst := pausedBehind(t, "frozen")
		d.resume = errStuck
		if err := e.Remove(ctx, inst, true); err != nil {
			t.Fatalf("remove --force of a paused instance that does not resume: %v", err)
		}
		if _, err := e.Get(ctx, inst.Name); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("a paused instance removed with force: %v, want ErrNotFound", err)
		}
	})
	t.Run("resumed and not stopped", func(t *testing.T) {
		e, d, inst := pausedBehind(t, "stubborn")
		d.shutdown, d.kill = errDown, errKill
		if err := e.Remove(ctx, inst, true); err != nil {
			t.Fatalf("remove --force of an instance resumed and not stopped: %v", err)
		}
		if _, err := e.Get(ctx, inst.Name); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("an instance removed with force: %v, want ErrNotFound", err)
		}
	})
	t.Run("neither stopped nor destroyed", func(t *testing.T) {
		e, d, inst := pausedBehind(t, "immovable")
		d.shutdown, d.kill, d.destroy = errDown, errKill, errStuck
		err := e.Remove(ctx, inst, true)
		if !errors.Is(err, errStuck) || !strings.Contains(err.Error(), "may still be running") {
			t.Fatalf("remove --force that can neither stop nor destroy: %v, want both errors", err)
		}
		if _, err := e.Get(ctx, inst.Name); err != nil {
			t.Fatalf("an instance remove refused is gone: %v", err)
		}
		if got := e.State(ctx, inst); got != engine.Running {
			t.Fatalf("an instance remove refused is %s, want running", got)
		}
	})
}

// hanging is a machine that will not stop in order and whose Kill waits until
// its ctx ends, as a provider that never reports the machine stopped does.
type hanging struct {
	machine.Machine
	done chan struct{}
}

func (m *hanging) Done() <-chan struct{} { return m.done }
func (m *hanging) Err() error            { return nil }
func (m *hanging) Shutdown(_ context.Context, _ bool) error {
	return errors.New("the guest did not answer")
}
func (m *hanging) Kill(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

func TestShutdownEndsWithItsContextWhileKillWaits(t *testing.T) {
	engine.SetKillBudget(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	b := &engine.Booted{Machine: &hanging{done: make(chan struct{})}}
	ended := make(chan error, 1)
	go func() { ended <- b.Shutdown(ctx, time.Minute) }()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("Shutdown of a machine that never stopped returned nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return when its ctx ended: Kill waits on a ctx the caller cannot end")
	}
}

// killable is a machine that will not stop in order, and is killed only by a
// Kill whose ctx has not already ended.
type killable struct {
	machine.Machine
	done chan struct{}
}

func (m *killable) Done() <-chan struct{} { return m.done }
func (m *killable) Err() error            { return nil }
func (m *killable) Shutdown(_ context.Context, _ bool) error {
	return errors.New("the guest did not answer")
}
func (m *killable) Kill(ctx context.Context) error { return ctx.Err() }

// A caller whose ctx has already ended still gets its machine forced off.
func TestShutdownKillsAfterItsContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (&engine.Booted{Machine: &killable{done: make(chan struct{})}}).Shutdown(ctx, time.Minute)
	if err == nil || !strings.HasPrefix(err.Error(), "forced off: ") {
		t.Fatalf("shutdown with an ended ctx: %v, want it forced off", err)
	}
}

// A kill that does not finish within its budget ends Shutdown, saying the
// machine may still be running.
func TestShutdownWhoseKillOutlastsItsBudgetSaysSo(t *testing.T) {
	engine.SetKillBudget(t, 100*time.Millisecond)
	err := (&engine.Booted{Machine: &hanging{done: make(chan struct{})}}).Shutdown(context.Background(), time.Minute)
	want := "not stopped in order (the guest did not answer), nor forced off, so it may still be running: not forced off within 100ms: "
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown whose kill never ends: %v, want %q", err, want)
	}
}

// A start whose guest cannot be told, and whose kill never ends, returns
// once the kill's budget is spent, saying the instance may still be running.
func TestResumeWhoseKillOutlastsItsBudgetSaysSo(t *testing.T) {
	engine.SetKillBudget(t, 100*time.Millisecond)
	e, d, inst := pausedBehind(t, "hung")
	d.write, d.hang = errWrite, true
	err := e.Start(context.Background(), inst, engine.StartOptions{Timeout: 30 * time.Second})
	want := "instance hung resumed, but its service file could not be written, and stopping it failed, so it may still be running; stop it: "
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, errWrite) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a resume that can be neither told nor stopped in time: %v, want %q", err, want)
	}
}

// deaf is a machine that will not stop in order and whose Kill ignores its
// ctx, waiting for the machine to end as vz's and libkrun's do, until ended
// is closed.
type deaf struct {
	machine.Machine
	done, ended chan struct{}
}

func (m *deaf) Done() <-chan struct{} { return m.done }
func (m *deaf) Err() error            { return nil }
func (m *deaf) Shutdown(_ context.Context, _ bool) error {
	return errors.New("the guest did not answer")
}
func (m *deaf) Kill(context.Context) error { <-m.ended; return nil }

// A Kill that does not return when its ctx ends still holds Shutdown no
// longer than the kill's budget.
func TestShutdownWhoseKillIgnoresItsContextEndsWithItsBudget(t *testing.T) {
	engine.SetKillBudget(t, 100*time.Millisecond)
	m := &deaf{done: make(chan struct{}), ended: make(chan struct{})}
	t.Cleanup(func() { close(m.ended) })
	ended := make(chan error, 1)
	go func() { ended <- (&engine.Booted{Machine: m}).Shutdown(context.Background(), time.Minute) }()
	select {
	case err := <-ended:
		want := "not stopped in order (the guest did not answer), nor forced off, so it may still be running: not forced off within 100ms: "
		if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown whose kill ignores its ctx: %v, want %q", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return within the kill's budget: it waits on a Kill that ignores its ctx")
	}
}

// A paused instance whose caller's ctx ends while it is stopped is forced
// off, and told so, not that it may still be running.
func TestStopOfAPausedInstanceWhoseContextEndsIsForcedOff(t *testing.T) {
	e, d, inst := pausedBehind(t, "late")
	ctx, cancel := context.WithCancel(context.Background())
	d.shutdown, d.onShutdown = errDown, cancel
	err := e.Stop(ctx, inst, time.Minute)
	if err == nil || !strings.HasPrefix(err.Error(), "forced off: ") || strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("stop of a paused instance whose ctx ended: %v, want it forced off", err)
	}
	if got := e.State(context.Background(), inst); got != engine.Stopped {
		t.Fatalf("an instance forced off is %s", got)
	}
}

// A Kill that outlasts the engine's default budget but not the driver's own
// Capabilities.KillLimit, as an Archil stop that takes two minutes does
// (vm#385), is waited out: Stop says the machine was forced off, not that it
// may still be running, and it ends stopped. A driver that reports no
// KillLimit still has the default budget.
func TestStopWaitsOutAKillWithinTheDriversLimit(t *testing.T) {
	engine.SetKillBudget(t, 100*time.Millisecond)
	t.Run("within the driver's limit", func(t *testing.T) {
		e, d, inst := runningBehind(t, "slow")
		d.shutdown, d.killAfter, d.killLimit = errDown, 500*time.Millisecond, time.Minute
		err := e.Stop(context.Background(), inst, time.Second)
		if err == nil || !strings.HasPrefix(err.Error(), "forced off: ") || strings.Contains(err.Error(), "may still be running") {
			t.Fatalf("stop whose kill takes longer than the default budget but within the driver's limit: %v, want it forced off", err)
		}
		if got := e.State(context.Background(), inst); got != engine.Stopped {
			t.Fatalf("an instance forced off is %s", got)
		}
	})
	t.Run("no limit of the driver's", func(t *testing.T) {
		e, d, inst := runningBehind(t, "slower")
		d.shutdown, d.killAfter = errDown, 500*time.Millisecond
		err := e.Stop(context.Background(), inst, time.Second)
		want := "not stopped in order (" + errDown.Error() + "), nor forced off, so it may still be running: not forced off within 100ms: "
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("stop whose kill outlasts the default budget: %v, want %q", err, want)
		}
	})
}
