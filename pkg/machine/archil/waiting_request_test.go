package archil

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

// waitingVM is a running VM whose guest serves nothing on its service port,
// and that a request carrying its port token has reached. The fake starts it
// again after every stop, until the token is revoked.
func waitingVM(t *testing.T) (*fakeAPI, *engine.Engine, machine.Instance) {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	f.requestWaits = true
	d := f.driver(t, "waits", "debian:sid")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, service.PoolURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(service.Credential.Header, service.Credential.Token)
	resp, err := f.gatewayClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return f, &engine.Engine{Driver: d, Pool: "waits"}, inst
}

// within runs op and fails the test if it takes longer than limit. The
// request then stops waiting and the VM is stopped, so that op ends.
func within(t *testing.T, f *fakeAPI, limit time.Duration, what string, op func() error) error {
	t.Helper()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- op() }()
	select {
	case err := <-done:
		t.Logf("%s returned after %s: %v", what, time.Since(start).Round(time.Second), err)
		return err
	case <-time.After(limit):
	}
	f.mu.Lock()
	stops, boots := f.sandboxes[0].stops, f.sandboxes[0].boots
	f.requestWaits = false
	if f.sandboxes[0].status == "running" {
		f.halt(f.sandboxes[0])
	}
	f.mu.Unlock()
	t.Errorf("%s had not returned after %s; the VM was stopped %d times and booted %d times", what, limit, stops, boots)
	<-done
	t.FailNow()
	return nil
}

// TestForcedRemoveEndsWhileARequestWaits: a forced remove of a VM that a
// waiting request starts again after every stop removes it.
func TestForcedRemoveEndsWhileARequestWaits(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	err := within(t, f, 20*time.Second, "a forced remove", func() error {
		return e.Remove(context.Background(), inst, true)
	})
	if err != nil {
		t.Fatalf("a forced remove: %v", err)
	}
	if left, err := e.Driver.Instances(context.Background()); err != nil || len(left) != 0 {
		t.Fatalf("after a forced remove: %v, %v; want no VM", left, err)
	}
}

// TestStopEndsWhileARequestWaits: a stop of a VM that a waiting request
// starts again after every stop leaves it stopped, or fails within stopLimit
// with an error that names the request.
func TestStopEndsWhileARequestWaits(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	err := within(t, f, stopLimit, "a stop", func() error {
		return e.Stop(context.Background(), inst, 5*time.Second)
	})
	state, serr := e.Driver.State(context.Background(), inst)
	if serr != nil {
		t.Fatal(serr)
	}
	if state != machine.StateStopped && (err == nil || !strings.Contains(err.Error(), "request")) {
		t.Fatalf("a stop left the VM %s: %v; want it stopped, or an error naming the waiting request", state, err)
	}
}

// TestStopSeesARestartThatComesAfterTheStop: a read that finds the sandbox
// stopped before the waiting request has started it again does not report
// the stop as done.
func TestStopSeesARestartThatComesAfterTheStop(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	f.mu.Lock()
	f.lateReads = 1
	f.mu.Unlock()
	err := within(t, f, stopLimit, "a stop", func() error {
		return e.Stop(context.Background(), inst, 30*time.Second)
	})
	if err == nil || !strings.Contains(err.Error(), "request") {
		t.Fatalf("a stop: %v; want an error naming the waiting request", err)
	}
}

// TestKillEndsWhileARequestWaits: a kill fails as a stop does, well within
// its limit.
func TestKillEndsWhileARequestWaits(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	err = within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) })
	if !errors.Is(err, errStartedAgain) || !strings.Contains(err.Error(), "request") {
		t.Fatalf("a kill: %v; want it to say a request started the VM again", err)
	}
}

// TestASlowStopIsNotARestart: a sandbox still running for a while after its
// stop is taken has not been started again, whatever tokens it has.
func TestASlowStopIsNotARestart(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	f.mu.Lock()
	f.requestWaits = false
	f.slowStop = 5 * time.Second
	f.mu.Unlock()
	if err := e.Stop(context.Background(), inst, 30*time.Second); err != nil {
		t.Fatalf("a slow stop: %v", err)
	}
	if state, err := e.Driver.State(context.Background(), inst); err != nil || state != machine.StateStopped {
		t.Fatalf("after a slow stop the VM is %s, %v", state, err)
	}
}

// TestServedStopAndRemoveEndWhileARequestWaits: through the served client, a
// stop fails and a forced remove removes the VM without waiting out either
// one's timeout, since the server's Shutdown answers with the restart.
func TestServedStopAndRemoveEndWhileARequestWaits(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	d, ok := e.Driver.(*Driver)
	if !ok {
		t.Fatalf("the engine's driver is %T", e.Driver)
	}
	client := &engine.Engine{Driver: servedOver(t, d), Pool: "waits"}
	ctx := context.Background()
	err := within(t, f, stopLimit, "a served stop", func() error {
		return client.Stop(ctx, inst, time.Minute)
	})
	if err == nil || !strings.Contains(err.Error(), "request") {
		t.Fatalf("a served stop: %v; want an error naming the waiting request", err)
	}
	err = within(t, f, 20*time.Second, "a served forced remove", func() error {
		return client.Remove(ctx, inst, true)
	})
	if err != nil {
		t.Fatalf("a served forced remove: %v", err)
	}
}

// TestKillAgainAfterTheTokenIsRevoked: a kill judges the stop it asked, so
// the machine that was told of a restart kills the VM once nothing starts it,
// and is not done before that.
func TestKillAgainAfterTheTokenIsRevoked(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	done := m.Done()
	err = within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) })
	if !errors.Is(err, errStartedAgain) {
		t.Fatalf("a kill: %v; want it to say the VM started again", err)
	}
	f.mu.Lock()
	f.requestWaits = false
	f.mu.Unlock()
	if err := m.Kill(context.Background()); err != nil {
		t.Fatalf("a kill once nothing starts the VM: %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("Done is open after a kill")
	}
}

// TestKillSeesARestartAfterAReadFails: one failed read before a stop does not
// leave the stop unable to tell a restart.
func TestKillSeesARestartAfterAReadFails(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.failReads = 2
	f.mu.Unlock()
	err = within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) })
	if !errors.Is(err, errStartedAgain) {
		t.Fatalf("a kill: %v; want it to say the VM started again", err)
	}
}

// TestShutdownEndsWithItsContext: a shutdown waiting to see its stop through
// gives up with its ctx, and leaves the rest to Done.
func TestShutdownEndsWithItsContext(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	f.mu.Lock()
	f.requestWaits = false
	f.hangStops = 1
	f.mu.Unlock()
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := within(t, f, 10*time.Second, "a shutdown", func() error { return m.Shutdown(ctx, false) }); err != nil {
		t.Fatalf("a shutdown whose stop was not seen through: %v", err)
	}
}

// TestShutdownThatSeesItsStopThroughClosesDone: a caller with little of its
// timeout left does not wait for the watcher to find the stop again.
func TestShutdownThatSeesItsStopThroughClosesDone(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	f.mu.Lock()
	f.requestWaits = false
	f.mu.Unlock()
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	g, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("the machine is %T", m)
	}
	g.watching.Do(func() {}) // no watcher can close it now
	select {
	case <-m.Done():
	default:
		t.Fatal("Done is open after a shutdown that saw the VM stopped")
	}
}

// TestAStartUnderWayIsNotARestart: a stop of a sandbox still starting, which
// Archil takes, waits for the start, and does not take it for a restart.
func TestAStartUnderWayIsNotARestart(t *testing.T) {
	t.Parallel()
	for name, op := range map[string]func(context.Context, machine.Machine) error{
		"kill":     func(ctx context.Context, m machine.Machine) error { return m.Kill(ctx) },
		"shutdown": func(ctx context.Context, m machine.Machine) error { return m.Shutdown(ctx, false) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, e, inst := waitingVM(t)
			m, err := e.Driver.Attach(context.Background(), inst)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.requestWaits = false
			f.takePendingStop = true
			f.slowStop = 4 * time.Second
			f.sandboxes[0].status = "pending"
			f.mu.Unlock()
			started := make(chan struct{})
			go func() {
				defer close(started)
				time.Sleep(time.Second)
				f.mu.Lock()
				defer f.mu.Unlock()
				_ = f.boot(f.sandboxes[0])
			}()
			if err := within(t, f, stopLimit, "a "+name, func() error { return op(context.Background(), m) }); err != nil {
				t.Fatalf("a %s of a starting sandbox: %v", name, err)
			}
			<-started
			if state, err := e.Driver.State(context.Background(), inst); err != nil || state != machine.StateStopped {
				t.Fatalf("after a %s the VM is %s, %v", name, state, err)
			}
		})
	}
}

// TestKillOfASandboxThatStaysPendingAsksItsStop: a kill does not wait on a
// start that never ends.
func TestKillOfASandboxThatStaysPendingAsksItsStop(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("the machine is %T", m)
	}
	g.startLimit = time.Second
	f.mu.Lock()
	f.requestWaits = false
	f.takePendingStop = true
	f.sandboxes[0].status = "pending"
	f.mu.Unlock()
	if err := within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) }); err != nil {
		t.Fatalf("a kill of a sandbox that stays pending: %v", err)
	}
}

// TestKillSeesARestartOfASandboxAskedToStopWhilePending: a stop asked of a
// sandbox that stayed pending still tells a restart that follows it.
func TestKillSeesARestartOfASandboxAskedToStopWhilePending(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("the machine is %T", m)
	}
	g.startLimit = time.Second
	f.mu.Lock()
	f.takePendingStop = true
	f.sandboxes[0].status = "pending"
	f.mu.Unlock()
	err = within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) })
	if !errors.Is(err, errStartedAgain) {
		t.Fatalf("a kill: %v; want it to say the VM started again", err)
	}
}

// TestKillReportsAStopAskedAgainThatFails: the stop asked again of a sandbox
// that was starting fails the kill with its own error.
func TestKillReportsAStopAskedAgainThatFails(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("the machine is %T", m)
	}
	g.startLimit = time.Second
	f.mu.Lock()
	f.takePendingStop = true
	f.slowStop = time.Hour // the first stop is not carried out
	f.sandboxes[0].status = "pending"
	f.mu.Unlock()
	go func() {
		time.Sleep(2 * time.Second)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.refuseStop = true
		_ = f.boot(f.sandboxes[0])
	}()
	err = within(t, f, stopLimit, "a kill", func() error { return m.Kill(context.Background()) })
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a kill: %v; want the refused stop", err)
	}
}

// TestShutdownEndedBetweenItsReadsLeavesDoneOpen: a shutdown whose ctx ends
// after one read found its stop done leaves Done to the watcher, which does
// not close it on one read either: the waiting request starts the VM again
// after the second.
func TestShutdownEndedBetweenItsReadsLeavesDoneOpen(t *testing.T) {
	t.Parallel()
	f, e, inst := waitingVM(t)
	f.mu.Lock()
	f.lateReads = 2
	f.mu.Unlock()
	m, err := e.Driver.Attach(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	done := m.Done() // watched from before the stop, as engine.Booted does
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Ends ctx once a read has found the sandbox stopped.
		for ctx.Err() == nil {
			f.mu.Lock()
			read := f.sandboxes[0].restarts == 1
			f.mu.Unlock()
			if read {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := within(t, f, stopLimit, "a shutdown", func() error { return m.Shutdown(ctx, false) }); err != nil {
		t.Fatalf("a shutdown ended between its reads: %v", err)
	}
	select {
	case <-done:
		t.Fatal("Done is closed for a VM that a request starts again")
	case <-time.After(8 * time.Second):
	}
}

// TestAForcedRemoveThatCannotStopKeepsTheVM: a forced remove whose stop
// Archil refuses fails, and leaves the sandbox and its data disk.
func TestAForcedRemoveThatCannotStopKeepsTheVM(t *testing.T) {
	t.Parallel()
	f, d := fakeDriver(t, "p")
	inst, disk := dataDiskVM(t, d, "vm")
	m := startDataDiskVM(t, d, inst, disk)
	f.mu.Lock()
	f.refuseStop = true
	f.mu.Unlock()
	// The fake carries no refused stop out, so the cleanup needs one taken.
	t.Cleanup(func() {
		f.mu.Lock()
		f.refuseStop = false
		f.mu.Unlock()
		_ = m.Kill(context.Background())
	})
	e := &engine.Engine{Driver: d, Pool: "p"}
	err := e.Remove(context.Background(), inst, true)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a forced remove whose stop is refused: %v; want the refusal", err)
	}
	if state, err := d.State(context.Background(), inst); err != nil || state != machine.StateRunning {
		t.Fatalf("after it the VM is %s, %v; want it running", state, err)
	}
	wantDisk(t, d, "vm", disk)
}
