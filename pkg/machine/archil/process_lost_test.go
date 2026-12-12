package archil

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// flakyVM is a started VM of a fake's, attached.
func flakyVM(t *testing.T) (*fakeAPI, *Driver, machine.Instance, machine.Machine) {
	t.Helper()
	ctx := t.Context()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	return f, d, inst, m
}

// set changes the fake's faults.
func (f *fakeAPI) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// losing matches the first n commands that hold part, and counts all that do.
func losing(part string, n int32) (func(string) bool, *atomic.Int32) {
	seen := &atomic.Int32{}
	return func(command string) bool {
		return strings.Contains(command, part) && seen.Add(1) <= n
	}, seen
}

// TestARefusedDialDoesNotFailAStart: a VM's create, start, and exec each get
// past a signed URL Archil refuses.
func TestARefusedDialDoesNotFailAStart(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		ctx := t.Context()
		f := newFakeAPI(t, t.TempDir())
		d := f.driver(t, "p", "debian:sid")
		refuse := func() { f.set(func() { f.refuseDials, f.refuseDialStatus = 1, status }) }
		refuse()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
		if err != nil {
			t.Fatalf("%d: create: %v", status, err)
		}
		refuse()
		if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
			t.Fatalf("%d: start: %v", status, err)
		}
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		refuse()
		if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard); code != 0 || err != nil {
			t.Fatalf("%d: exec: %d, %v", status, code, err)
		}
	}
}

// TestADialIsTriedABoundedNumberOfTimes: a handshake always refused is tried
// dialTries times.
func TestADialIsTriedABoundedNumberOfTimes(t *testing.T) {
	f, d, inst, _ := flakyVM(t)
	before := 0
	f.set(func() { before, f.refuseDials, f.refuseDialStatus = f.dials, 1<<30, http.StatusUnauthorized })
	sb, err := d.api.sandboxes(t.Context(), nil)
	if err != nil || len(sb) != 1 {
		t.Fatalf("%s: %v, %v", inst.Name, sb, err)
	}
	_, err = d.api.dialProcess(t.Context(), sb[0].ID)
	if !errors.Is(err, machine.ErrUnavailable) || errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("dial: %v, want ErrUnavailable and not ErrUnauthorized", err)
	}
	f.set(func() {
		if got := f.dials - before; got != dialTries {
			t.Errorf("handshakes: %d, want %d", got, dialTries)
		}
		f.refuseDials = 0
	})
}

// TestARefusedKeyIsNotDialedAgain: a 401 where the URL is signed is the key
// refused, and is asked once.
func TestARefusedKeyIsNotDialedAgain(t *testing.T) {
	var signs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		signs.Add(1)
		fail(w, http.StatusUnauthorized, "", "no such key")
	}))
	t.Cleanup(srv.Close)
	a := &api{base: srv.URL, keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "k"}), http: srv.Client()}
	_, err := a.dialProcess(t.Context(), "sb1")
	if !errors.Is(err, machine.ErrUnauthorized) || errors.Is(err, machine.ErrUnavailable) || signs.Load() != 1 {
		t.Fatalf("a refused key: %v after %d calls, want ErrUnauthorized after 1", err, signs.Load())
	}
}

// TestACommandLostBeforeItsExitIsNotRunAgain: a command that may have done
// its work is run once, and reported unavailable rather than failed.
func TestACommandLostBeforeItsExitIsNotRunAgain(t *testing.T) {
	f, _, _, m := flakyVM(t)
	ran := filepath.Join(t.TempDir(), "ran")
	lose, seen := losing(ran, 1)
	f.set(func() { f.loseExit = lose })
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", `echo ran >>"$1"`, "sh", ran}}, nil, io.Discard, io.Discard)
	if !errors.Is(err, machine.ErrUnavailable) || code != -1 {
		t.Fatalf("a command lost before its exit: %d, %v, want -1, ErrUnavailable", code, err)
	}
	if b, err := os.ReadFile(ran); err != nil || string(b) != "ran\n" || seen.Load() != 1 {
		t.Fatalf("it ran %d times, writing %q, %v, want once", seen.Load(), b, err)
	}
}

// TestAStartOfAProcessLostIsUnavailable: a connection that ends before
// "started" says nothing of whether the command ran.
func TestAStartOfAProcessLostIsUnavailable(t *testing.T) {
	f, _, _, m := flakyVM(t)
	lose, seen := losing("make", 1)
	f.set(func() { f.loseStart = lose })
	_, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"make"}})
	if !errors.Is(err, machine.ErrUnavailable) || seen.Load() != 1 {
		t.Fatalf("a start lost: %v after %d starts, want ErrUnavailable after 1", err, seen.Load())
	}
}

// TestAStartCanceledIsItsContexts: a connection this side gave up on was not
// lost by Archil.
func TestAStartCanceledIsItsContexts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lost(ctx, context.Canceled); errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("a canceled read: %v, want the context's error alone", err)
	}
}

// TestAShutdownFlushesAgainAfterALostConnection: haltScript is safe to run
// again, so a stop does not fail for one lost connection.
func TestAShutdownFlushesAgainAfterALostConnection(t *testing.T) {
	f, _, _, m := flakyVM(t)
	lose, seen := losing("archil sync", 1)
	f.set(func() { f.loseExit = lose })
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatalf("shutdown after one lost connection: %v", err)
	}
	if seen.Load() != 2 {
		t.Errorf("the flush ran %d times, want 2", seen.Load())
	}
}

// TestAReportAsksAgainAfterALostConnection: the supervisor's probes only
// read.
func TestAReportAsksAgainAfterALostConnection(t *testing.T) {
	f, d, inst, _ := flakyVM(t)
	lose, _ := losing("services", 1)
	f.set(func() { f.loseExit = lose })
	report, err := d.Report(t.Context(), inst)
	if err != nil || len(report.Components) != 1 {
		t.Fatalf("report: %+v, %v", report, err)
	}
	for _, detail := range report.Components[0].Details {
		if detail.Error != "" {
			t.Errorf("%s: %s, want it asked again", detail.Source, detail.Error)
		}
	}
}

// TestInfoGivesUpAfterEveryTryIsLost: the reruns are bounded.
func TestInfoGivesUpAfterEveryTryIsLost(t *testing.T) {
	f, _, _, m := flakyVM(t)
	lose, seen := losing("uname -m", 1<<30)
	f.set(func() { f.loseExit = lose })
	if _, err := m.Info(t.Context()); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("info always lost: %v, want ErrUnavailable", err)
	}
	if seen.Load() != lostTries {
		t.Errorf("info ran %d times, want %d", seen.Load(), lostTries)
	}
}
