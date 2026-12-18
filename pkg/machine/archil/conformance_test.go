package archil

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
	"github.com/discobox-ai/vm/pkg/machine/served"
)

// ImageEnv names the OCI image the conformance suite runs on Archil as the
// driver's base (machine.Config.Base), such as debian:sid.
const ImageEnv = "DISCO_VM_ARCHIL_IMAGE"

// TestConformance exercises root-backed VMs and retention of an
// unrelated legacy disk on Archil. It needs APIKeyEnv, RegionEnv and ImageEnv.
func TestConformance(t *testing.T) {
	image := os.Getenv(ImageEnv)
	if image == "" || os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s, %s (such as aws-us-east-1), and %s (an image, such as debian:sid) to run the conformance suite against Archil", APIKeyEnv, RegionEnv, ImageEnv)
	}
	values := machine.ConfigFromEnv("archil")
	config, err := machine.ConfigFromValues("archil", values)
	if err != nil {
		t.Fatal(err)
	}
	d, err := machine.New("archil", machine.Config{Pool: "conformance", Base: image, Keys: machine.KeyFromEnv("archil"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("retained-disk", func(t *testing.T) {
		exerciseRetainedDisk(t, d.(*Driver))
	})
	t.Run("data-disk-vm", func(t *testing.T) {
		exerciseDataDiskVM(t, d.(*Driver))
	})
	machinetest.Run(t, d, machinetest.Config{
		CPUs:        2,
		Memory:      2 << 30,
		Size:        d.(*Driver).size,
		Timeout:     5 * time.Minute,
		ScratchDir:  "/var/lib",
		Credentials: d.(*Driver).honoredTokens,
		Pause:       d.(*Driver).pause,
		// Read from the DESIGN, not run: State reads only the sandbox's
		// status, and Archil goes on reporting running a sandbox whose guest
		// powered itself off.
		SkipPowerOff: "Archil goes on reporting a sandbox running after its guest powers itself off (archil/DESIGN.md)",
	})
}

// size reads the size Archil holds a VM's sandbox to, as someone with
// Archil's API would (GET /api/sandboxes/{id}).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	s, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return s.VCPUs, s.MemoryMiB << 20, nil
}

// pause pauses a VM's sandbox as Archil does at its session's limit, by
// Archil's own pause (POST .../pause), which answers 202 and goes through
// pausing.
func (d *Driver) pause(ctx context.Context, inst machine.Instance) error {
	return d.api.call(ctx, http.MethodPost, "/api/sandboxes/"+url.PathEscape(inst.ID)+"/pause", nil, nil, nil)
}

// honoredTokens lists the port tokens Archil still honors for a VM's
// sandbox, by ID: none for a sandbox gone, since Archil lists no tokens of
// a sandbox it deleted. After a commit, of a sandbox still there, it tells;
// after a destroy, the fake's own count, which outlives the sandbox, does.
func (d *Driver) honoredTokens(ctx context.Context, inst machine.Instance) ([]string, error) {
	tokens, err := d.api.portTokens(ctx, inst.ID)
	if isNotFound(err) {
		return nil, nil
	}
	var ids []string
	for _, t := range tokens {
		ids = append(ids, t.ID)
	}
	return ids, err
}

// TestConformanceFakeAPI exercises root-backed VMs against the paginated
// fake Archil API and checks that no resources remain.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			t.Errorf("sandbox %s (%s) was left behind", s.name, s.status)
		}
		for _, d := range f.disks {
			t.Errorf("disk %s was left behind", d.name)
		}
		for _, tok := range f.tokens {
			if tok.honored() {
				t.Errorf("a port token of sandbox %s was left honored", tok.sandbox)
			}
		}
	})
	d := f.driver(t, machine.DefaultPool, "debian:sid")
	machinetest.Run(t, d, machinetest.Config{
		// Not Archil's default size, so a size not kept shows.
		CPUs:       3,
		Memory:     3 << 30,
		Size:       d.size,
		Timeout:    30 * time.Second,
		ScratchDir: "/var/lib",
		URLClient:  f.gatewayClient(),
		// Its tokens as the fake keeps them, past their sandbox's delete.
		Credentials: func(_ context.Context, inst machine.Instance) ([]string, error) {
			return f.honoredTokens(inst.ID), nil
		},
		HostGuest: "the fake Archil's guest is a process on this host, on its network and its mounts",
		Pause:     d.pause,
		// The fake's guest is a host process, on the host's clock.
		PauseHold: 2 * time.Second,
	})
}

// TestFreshVMsUseTheConfiguredImage: a fresh VM is a sandbox of the driver's
// base, or of Archil's default image when it has none, and a VM made from
// another carries the other's.
func TestFreshVMsUseTheConfiguredImage(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	for _, c := range []struct{ base, want string }{{"", fakeDefaultImage}, {"debian:sid", "debian:sid"}} {
		d := f.driver(t, "images", c.base)
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "fresh"})
		if err != nil {
			t.Fatal(err)
		}
		copied, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &inst})
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		for _, s := range f.sandboxes {
			if s.image != c.want {
				t.Errorf("base %q: sandbox %s runs %s, want %s", c.base, s.name, s.image, c.want)
			}
		}
		f.mu.Unlock()
		for _, inst := range []machine.Instance{copied, inst} {
			if err := d.Destroy(ctx, inst); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestCommandLinesAreWhatShRuns: every line the driver makes, as sh reads it
// in the fake, enters systemd's namespaces with the request's directory
// ("/" for none), its account for another, and its argv, whatever a word
// holds.
func TestCommandLinesAreWhatShRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	argv := []string{"printf", "%s\n", "it's", "two words", "", "$HOME", "`id`", "a\\b", "line\nbreak", "--", "*"}
	for _, user := range []string{"", "disco", "o'neil"} {
		for _, dir := range []string{"", "/a dir/it's"} {
			gotDir, gotUser, got, entered, err := parseLine(command(machine.ExecRequest{Argv: argv, User: user, Dir: dir}))
			if err != nil {
				t.Fatal(err)
			}
			if !entered || gotDir != cmp.Or(dir, "/") || gotUser != user || !slices.Equal(got, argv) {
				t.Errorf("as %q in %q: sh read %q in %q as %q (entered %v), want %q", user, dir, got, gotDir, gotUser, entered, argv)
			}
		}
	}
}

// TestStateReadsPausedAndWakesNothing: a sandbox Archil paused, or is
// pausing, reads as paused, one running as running, and any other as
// stopped, and reading it leaves it as it was.
func TestStateReadsPausedAndWakesNothing(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "states", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	for status, want := range map[string]machine.State{
		"running": machine.StateRunning, "paused": machine.StatePaused, "pausing": machine.StatePaused,
		"pending": machine.StateRunning, "stopping": machine.StateStopped, "stopped": machine.StateStopped,
	} {
		f.mu.Lock()
		f.sandboxes[0].status = status
		f.mu.Unlock()
		if got, err := d.State(ctx, inst); err != nil || got != want {
			t.Errorf("a sandbox %s: state %q, %v; want %q", status, got, err, want)
		}
		f.mu.Lock()
		after := f.sandboxes[0].status
		f.mu.Unlock()
		if after != status {
			t.Errorf("a sandbox %s is %s once its state is read", status, after)
		}
	}
	f.mu.Lock()
	f.sandboxes[0].status = "stopped"
	f.mu.Unlock()
}

// TestStopOfAPendingSandbox exercises both paths: the served client
// decides whether to attach from State alone, before the server calls Attach.
func TestStopOfAPendingSandbox(t *testing.T) {
	for path, next := range map[string]string{
		"direct": "running", "served": "running", "deadline": "",
		"stopped": "stopped", "deleted": "deleted", "gone": "gone",
	} {
		t.Run(path, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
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
			e := &engine.Engine{Driver: d, Pool: "pending"}
			if path == "served" {
				h, err := served.Handler(d, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields})
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewServer(h)
				t.Cleanup(server.Close)
				dial := func(ctx context.Context) (net.Conn, error) {
					var dialer net.Dialer
					return dialer.DialContext(ctx, "tcp", server.Listener.Addr().String())
				}
				e.Driver, err = served.New(ctx, served.Config{Dial: dial, Version: "v1"})
				if err != nil {
					t.Fatal(err)
				}
			}
			f.mu.Lock()
			f.sandboxes[0].status = "pending"
			f.sandboxes[0].afterPending = next
			f.mu.Unlock()
			if next == "stopped" || next == "deleted" || next == "gone" {
				if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
					t.Fatalf("attach after %s: %v, want ErrNotRunning", next, err)
				}
				return
			}
			if path == "deadline" {
				short, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				if err := e.Stop(short, inst, 10*time.Second); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("stop while pending: %v, want deadline exceeded", err)
				}
				return
			}
			if err := e.Stop(ctx, inst, 10*time.Second); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			status := f.sandboxes[0].status
			f.mu.Unlock()
			if status != "stopped" {
				t.Fatalf("stop returned nil with sandbox %s, want stopped", status)
			}
		})
	}
}

// TestPauseWaitsOutPausingAndReturnsARefusal: a pause of a sandbox Archil is
// still pausing waits until it is paused, and one Archil refuses while the
// sandbox runs is that refusal at once, the sandbox still running.
func TestPauseWaitsOutPausingAndReturnsARefusal(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "pauses", "debian:sid")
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
	m := newMachine(d.api, f.sandboxes[0].id, inst.Name)

	setStatus("running")
	f.mu.Lock()
	f.refusePause = true
	f.mu.Unlock()
	refusedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := m.Pause(refusedCtx); err == nil || !isConflict(err) {
		t.Fatalf("a pause Archil refuses: %v, want its conflict", err)
	}
	if got, err := d.State(ctx, inst); err != nil || got != machine.StateRunning {
		t.Fatalf("a sandbox refused a pause: %q, %v; want running", got, err)
	}
	f.mu.Lock()
	f.refusePause = false
	f.mu.Unlock()

	setStatus("pausing")
	go func() {
		time.Sleep(1500 * time.Millisecond)
		setStatus("paused")
	}()
	if err := m.Pause(ctx); err != nil {
		t.Fatalf("a pause of a sandbox pausing: %v", err)
	}
	if got, err := d.State(ctx, inst); err != nil || got != machine.StatePaused {
		t.Fatalf("a sandbox paused once it was pausing: %q, %v; want paused", got, err)
	}
	setStatus("stopped")
}

// TestKillReturnsAStopArchilRefuses: a kill whose stop Archil answers 409,
// the sandbox still running, says so at once rather than waiting for a stop
// that was never accepted.
func TestKillReturnsAStopArchilRefuses(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "kills", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	f.sandboxes[0].status = "running"
	f.refuseStop = true
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.refuseStop = false
		f.sandboxes[0].status = "stopped"
		f.mu.Unlock()
	})
	m := newMachine(d.api, f.sandboxes[0].id, inst.Name)
	killCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	err = m.Kill(killCtx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("a kill whose stop Archil refuses: %v after %s, want the refusal at once", err, time.Since(start).Round(time.Second))
	}
	if got, err := d.State(ctx, inst); err != nil || got != machine.StateRunning {
		t.Fatalf("a sandbox whose stop was refused: %q, %v; want running", got, err)
	}
}

// TestKillIsBoundedWhenTheSandboxNeverStops: a kill of a sandbox Archil
// keeps reporting stopping returns, under a caller with no deadline, once
// its own bound runs out, with an error naming that status; and a stop
// Archil answers 409 for a sandbox already stopping is taken, not refused.
func TestKillIsBoundedWhenTheSandboxNeverStops(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "kills", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	f.sandboxes[0].status = "stopping"
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.sandboxes[0].status = "stopped"
		f.mu.Unlock()
	})
	m := newMachine(d.api, f.sandboxes[0].id, inst.Name)
	m.killLimit = 5 * time.Second
	start := time.Now()
	err = m.Kill(ctx)
	if err == nil || !strings.Contains(err.Error(), "stopping") || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("a kill of a sandbox that stays stopping: %v, want an error naming stopping", err)
	}
	if took := time.Since(start); took < m.killLimit || took > m.killLimit+5*time.Second {
		t.Fatalf("a kill bounded by %s returned after %s", m.killLimit, took.Round(time.Second))
	}
	select {
	case <-m.Done():
		t.Fatal("a sandbox still stopping is done")
	default:
	}
}

// TestStopAndWaitReturnsAStopArchilRefuses: the driver's own stop, refused
// with a 409 while the sandbox runs or is still pending, fails with the
// refusal rather than wait for a stop that was never accepted.
func TestStopAndWaitReturnsAStopArchilRefuses(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "stops", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	f.sandboxes[0].status = "running"
	f.refuseStop = true
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.refuseStop = false
		f.sandboxes[0].status = "stopped"
		f.mu.Unlock()
	})
	stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	err = d.stopAndWait(stopCtx, inst.ID)
	if err == nil || !isConflict(err) || time.Since(start) > 10*time.Second {
		t.Fatalf("a stop Archil refuses: %v after %s, want its conflict at once", err, time.Since(start).Round(time.Second))
	}

	// A sandbox still pending, whose stop the fake answers 409 as it does
	// any state but running and paused, is a refusal too, not a stop.
	f.mu.Lock()
	f.refuseStop = false
	f.sandboxes[0].status = "pending"
	f.mu.Unlock()
	start = time.Now()
	err = d.stopAndWait(stopCtx, inst.ID)
	if err == nil || !isConflict(err) || time.Since(start) > 10*time.Second {
		t.Fatalf("a stop of a sandbox pending, answered 409: %v after %s, want its conflict at once", err, time.Since(start).Round(time.Second))
	}
}
