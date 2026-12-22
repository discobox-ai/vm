package archil

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestABaseWithoutSystemdIsRefused: a base with no systemd and nothing to
// install it with fails Create, naming what it lacks, and leaves nothing
// behind.
func TestABaseWithoutSystemdIsRefused(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "nosystemd", "alpine:3")
	_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "dev"})
	if err == nil || !strings.Contains(err.Error(), "/lib/systemd/systemd") {
		t.Fatalf("Create of a base without systemd: %v, want an error naming /lib/systemd/systemd", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sandboxes) != 0 || len(f.disks) != 0 {
		t.Errorf("a refused Create left %d sandboxes and %d disks", len(f.sandboxes), len(f.disks))
	}
}

// TestAStartRegistersNothing: a start installs and registers nothing, so a
// VM whose guest has no systemd service fails it, once systemd has not been
// launched, and is not left running.
func TestAStartRegistersNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	limit := launchLimit
	launchLimit = 2 * time.Second
	t.Cleanup(func() { launchLimit = limit })
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "nostart", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	f.mu.Lock()
	s := f.sandboxes[0]
	f.mu.Unlock()
	service := filepath.Join(s.root, fakeServices, systemdService)
	if err := os.Remove(service); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "systemd is not running") {
		t.Fatalf("Start of a VM with no systemd service: %v, want systemd not running", err)
	}
	if fileExists(service) {
		t.Error("a start registered systemd")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.status != "stopped" {
		t.Errorf("a refused start left the sandbox %s", s.status)
	}
}

// TestCreateAndStartWaitOnlyForSystemdToLaunch: Create and Start return once
// Archil's supervisor has launched systemd, which the fake does a while after
// each boot, and not once its boot has finished, which the fake's never does.
// A guest command right after either runs in systemd's namespaces.
func TestCreateAndStartWaitOnlyForSystemdToLaunch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	f.launchDelay = time.Second
	ctx := context.Background()
	d := f.driver(t, "booting", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatalf("Create of a VM whose systemd is still booting: %v", err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	start := time.Now()
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatalf("Start of a VM whose systemd is still booting: %v", err)
	}
	if took := time.Since(start); took < f.launchDelay {
		t.Errorf("Start returned in %s, before systemd was launched", took)
	}
	var out, stderr bytes.Buffer
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"echo", "hi"}}, nil, &out, &stderr); err != nil || code != 0 || out.String() != "hi\n" {
		t.Fatalf("a command right after Start: exit %d, %v: %q %s", code, err, out.String(), stderr.String())
	}
	out.Reset()
	if code, _ := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"systemctl", "is-system-running"}}, nil, &out, io.Discard); code == 0 || strings.TrimSpace(out.String()) != "starting" {
		t.Errorf("the fake's systemd after Start: exit %d, %q, want it still starting", code, out.String())
	}
}

// TestSystemdInAContainer runs the driver against the fake whose sandboxes
// are Docker containers of ContainerImageEnv's image, whose PID 1 is sh, not
// systemd, as an Archil guest's is Archil's own init: a fresh VM of a base
// with no systemd gets it installed at Create; systemd is PID 1 where guest
// operations run, systemctl reaches it, a unit sees a file copied under /run,
// the data volume, and a mount made after systemd started; systemd runs
// again after a stop and a start, and in a VM made from a committed one;
// and a fenced VM can't install it, so its Create fails.
func TestSystemdInAContainer(t *testing.T) {
	image := os.Getenv(ContainerImageEnv)
	if image == "" {
		t.Skipf("set %s (an image with apt-get and no systemd, such as debian:sid) to run archil's guests as Docker containers", ContainerImageEnv)
	}
	if err := exec.CommandContext(context.Background(), "docker", "version").Run(); err != nil {
		t.Fatalf("%s is set and docker does not answer: %v", ContainerImageEnv, err)
	}
	f := newFakeAPI(t, t.TempDir())
	f.containers = newFakeContainers(t, f, image)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			f.containers.remove(s)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	d := f.driver(t, "ctr", image)

	run := func(t *testing.T, m machine.Machine, argv ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: argv}, nil, &out, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("%q: exit %d, %v: %s", argv, code, err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}
	copyIn := func(t *testing.T, m machine.Machine, dir, name, text string) {
		t.Helper()
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(text)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := m.CopyTo(ctx, dir, &b); err != nil {
			t.Fatal(err)
		}
	}
	// pid1 checks that systemd is PID 1 where guest operations run, and
	// that systemctl reaches it. Start returns before systemd's boot is
	// done, so it waits for that itself, asking again rather than with
	// --wait, which early in a boot returns offline or a bus error.
	pid1 := func(t *testing.T, m machine.Machine) {
		t.Helper()
		if got := run(t, m, "cat", "/proc/1/comm"); got != "systemd" {
			t.Errorf("PID 1 where guest operations run is %q, not systemd", got)
		}
		if got := run(t, m, "sh", "-c", `for i in $(seq 600); do s=$(systemctl is-system-running 2>/dev/null); case $s in running|degraded) break;; esac; sleep 0.2; done; echo "$s"`); got != "running" && got != "degraded" {
			t.Errorf("systemctl is-system-running: %q", got)
		}
	}

	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pid1(t, m)
	// Another account's command runs there too, under runuser.
	var out bytes.Buffer
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "id -un; cat /proc/1/comm"}, User: "nobody"}, nil, &out, io.Discard); err != nil || code != 0 || out.String() != "nobody\nsystemd\n" {
		t.Errorf("exec as nobody: exit %d, %v: %q", code, err, out.String())
	}

	f.mu.Lock()
	ctr := containerOf(f.sandboxes[0])
	f.mu.Unlock()
	// The container's own PID 1 is sh, running fakeInit.
	if out, err := exec.CommandContext(ctx, "docker", "exec", ctr, "readlink", "/proc/1/exe").Output(); err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "sh") {
		t.Errorf("the container's own PID 1 is %q (%v), not sh", out, err)
	}
	copyIn(t, m, "/run/disco-vm-test", "marker", "from-run\n")
	copyIn(t, m, "/.discobox/data", "data", "from-data\n")
	// A mount made outside systemd's namespaces once it runs, as Archil's
	// client may mount a disk.
	if out, err := exec.CommandContext(ctx, "docker", "exec", ctr, "sh", "-c",
		"mkdir -p /mnt/late && mount -t tmpfs late /mnt/late && echo from-late > /mnt/late/f").CombinedOutput(); err != nil {
		t.Fatalf("a late mount: %v: %s", err, out)
	}
	got := run(t, m, "systemd-run", "--quiet", "--wait", "--pipe", "--", "cat", "/run/disco-vm-test/marker", "/.discobox/data/data", "/mnt/late/f")
	if got != "from-run\nfrom-data\nfrom-late" {
		t.Errorf("a unit read %q, want the file copied under /run, the data volume's, and the late mount's", got)
	}

	// A guest restart: stopped, then started again.
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
	case <-ctx.Done():
		t.Fatal("the VM did not stop")
	}
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	pid1(t, m)
	if got := run(t, m, "cat", "/.discobox/data/data"); got != "from-data" {
		t.Errorf("the data volume after a restart holds %q", got)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	// A VM made from the committed one runs systemd with nothing installed.
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := d.Start(ctx, copied, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pid1(t, cm)
	// The report's guest-init answers for systemd's service while it runs,
	// and once it is stopped, when no guest operation can enter systemd.
	// Archil's stop disables the service, so no later boot runs systemd.
	guestInit := func(t *testing.T) machine.Component {
		t.Helper()
		report, err := d.Report(ctx, copied)
		if err != nil || len(report.Components) != 1 || len(report.Components[0].Details) != 3 {
			t.Fatalf("Report: %+v, %v; want one guest-init with state, events, and logs", report, err)
		}
		return report.Components[0]
	}
	if c := guestInit(t); c.Health != machine.HealthOK || !strings.Contains(c.Details[1].Text, `"event":"started"`) || c.Details[2].Error != "" {
		t.Errorf("guest-init of a running VM: %+v", c)
	}
	f.mu.Lock()
	copyCtr := containerOf(f.sandboxes[len(f.sandboxes)-1])
	f.mu.Unlock()
	if out, err := exec.CommandContext(ctx, "docker", "exec", copyCtr, archilClient, "services", "stop", systemdService).CombinedOutput(); err != nil {
		t.Fatalf("services stop: %v: %s", err, out)
	}
	if code, err := machine.Run(ctx, cm, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard); !errors.Is(err, machine.ErrGuestNotRunning) {
		t.Errorf("exec once systemd's service is stopped: exit %d, %v; want machine.ErrGuestNotRunning", code, err)
	}
	c := guestInit(t)
	if c.Health != machine.HealthDown || c.Reason != "" || c.Summary != "systemd's service is inactive, disabled" || !strings.HasSuffix(c.Details[1].Text, `"event":"stopped","message":"stopped"}`+"\n") {
		t.Errorf("guest-init once systemd's service is stopped: %+v", c)
	}
	t.Logf("guest-init once systemd's service is stopped: %s, %s; state %s; events %q", c.Health, c.Summary, c.Details[0].Text, c.Details[1].Text)

	if err := cm.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	// A start of the copy, whose service is there and disabled, so nothing
	// runs systemd, fails without machine.ErrGuestInitMissing. Once the
	// service is gone from the root, a start fails with it, and so does the
	// report of the VM while it runs. Each start leaves the VM stopped.
	limit := launchLimit
	launchLimit = 5 * time.Second
	defer func() { launchLimit = limit }()
	refused := func(t *testing.T, missing bool) {
		t.Helper()
		_, err := d.Start(ctx, copied, machine.BootOptions{})
		t.Logf("Start with its service missing=%t: %v", missing, err)
		if err == nil || errors.Is(err, machine.ErrGuestInitMissing) != missing {
			t.Errorf("Start: %v; want missing init = %t", err, missing)
		}
		if state, err := d.State(ctx, copied); err != nil || state != machine.StateStopped {
			t.Errorf("a refused start left the VM %s, %v", state, err)
		}
	}
	refused(t, false)
	sb, err := d.sandboxOf(ctx, copied)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.api.start(ctx, sb.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.api.waitFor(ctx, sb.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "docker", "exec", copyCtr, "sh", "-c", "rm -r /var/lib/fake-archil/services").CombinedOutput(); err != nil {
		t.Fatalf("losing the services: %v: %s", err, out)
	}
	if c := guestInit(t); c.Health != machine.HealthDown || c.Reason != machine.ReasonInitMissing {
		t.Errorf("guest-init once systemd's service is gone: %+v; want down, %s", c, machine.ReasonInitMissing)
	}
	if err := d.stopAndWait(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	refused(t, true)
	// Fenced to one VM, a base without systemd can't install it.
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "fenced", Egress: &machine.EgressTo{Instance: copied.Name}})
	if err == nil || !strings.Contains(err.Error(), "/lib/systemd/systemd") {
		t.Errorf("Create of a fenced VM of a base without systemd: %v, want an error naming /lib/systemd/systemd", err)
	}
	for _, i := range []machine.Instance{copied, committed} {
		if err := d.Destroy(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSystemdServiceEndsAtItsStopSignal: Archil's stop signals each service
// of its supervisor and waits out a grace period before it kills them, so
// the service that runs systemd ends at that signal, SIGTERM, promptly
// rather than holding every stop for the grace period (vm#217). A stop the
// driver asks for (Shutdown, Kill, Commit's) and one it does not (sent
// straight to the API, as Archil's console or a session's limit stops a
// sandbox) each end every service within the fake's grace, or the fake's
// halt fails the test, and the data volume keeps what was written to it
// across them.
func TestSystemdServiceEndsAtItsStopSignal(t *testing.T) {
	image := os.Getenv(ContainerImageEnv)
	if image == "" {
		t.Skipf("set %s (an image with apt-get and no systemd, such as debian:sid) to run archil's guests as Docker containers", ContainerImageEnv)
	}
	f := newFakeAPI(t, t.TempDir())
	f.containers = newFakeContainers(t, f, image)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			f.containers.remove(s)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	d := f.driver(t, "sig", image)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	ctr := containerOf(f.sandboxes[0])
	id := f.sandboxes[0].id
	f.mu.Unlock()

	// The service's process, as the fake's supervisor records it, is sent
	// SIGTERM, as Archil's supervisor sends it, and the systemd it ran must
	// be gone within a few seconds.
	const signal = `for d in /proc/[0-9]*; do
	[ "$(cat "$d/comm" 2>/dev/null)" = systemd ] || continue
	grep -Eq '^NSpid:[[:space:]]+[0-9]+[[:space:]]+1$' "$d/status" 2>/dev/null || continue
	p=${d#/proc/}; break
done
svc=$(cat /var/lib/fake-archil/services/disco-vm-systemd.pid)
kill -TERM "$svc" || exit
for i in $(seq 50); do kill -0 "$p" 2>/dev/null || { echo "systemd ended after $i tenths of a second"; exit 0; }; sleep 0.1; done
echo "systemd ($p) still runs 5s after its service ($svc, $(cat /proc/$svc/comm)) was sent SIGTERM"; exit 1`
	start := time.Now()
	out, err := exec.CommandContext(ctx, "docker", "exec", ctr, "sh", "-c", signal).CombinedOutput()
	if err != nil {
		t.Fatalf("%s (%v, after %s)", bytes.TrimSpace(out), err, time.Since(start).Round(100*time.Millisecond))
	}
	t.Log(string(bytes.TrimSpace(out)))
	// The supervisor runs the service again.
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	write := func(t *testing.T, m machine.Machine, text string) {
		t.Helper()
		if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo " + text + " > /.discobox/data/f"}}, nil, io.Discard, io.Discard); err != nil || code != 0 {
			t.Fatalf("write to the data volume: exit %d, %v", code, err)
		}
	}
	read := func(t *testing.T, m machine.Machine) string {
		t.Helper()
		var out bytes.Buffer
		if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"cat", "/.discobox/data/f"}}, nil, &out, io.Discard); err != nil || code != 0 {
			t.Fatalf("read the data volume: exit %d, %v", code, err)
		}
		return strings.TrimSpace(out.String())
	}
	timed := func(t *testing.T, what string, stop func() error) {
		t.Helper()
		start := time.Now()
		if err := stop(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if _, err := d.api.waitFor(ctx, id, "stopped"); err != nil {
			t.Fatal(err)
		}
		// The fake's halt fails the test where a service outlived its
		// grace; the time is a box's under load, logged.
		t.Logf("%s took %s", what, time.Since(start).Round(100*time.Millisecond))
	}

	// The driver's Shutdown: flushed, systemd killed, then Archil's stop.
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	write(t, m, "one")
	timed(t, "Shutdown", func() error { return m.Shutdown(ctx, false) })

	// Archil's stop alone, which the driver did not ask for.
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, m); got != "one" {
		t.Errorf("the data volume holds %q after a Shutdown, want one", got)
	}
	write(t, m, "two")
	timed(t, "Archil's own stop", func() error { return d.api.stop(ctx, id) })

	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, m); got != "two" {
		t.Errorf("the data volume holds %q after Archil's stop, want two", got)
	}
	timed(t, "Kill", func() error { return m.Kill(ctx) })
	// Commit starts the sandbox with no mounts and stops it again, a stop
	// of the driver's own.
	timed(t, "Commit", func() error { _, err := d.Commit(ctx, inst); return err })
}

// TestAStopKillsSystemdThenFlushes: every stop of a running VM first runs
// haltScript, which kills systemd and flushes, so that Archil's stop waits
// for no shutdown in the guest. This case exercises root-backed guests.
func TestAStopKillsSystemdThenFlushes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	ctx := context.Background()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "halt", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	root := f.sandboxes[0].root
	f.mu.Unlock()
	stops := func(t *testing.T, want ...string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, fakeStops))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Fields(strings.ReplaceAll(string(b), " ", "_")); !slices.Equal(got, want) {
			t.Errorf("before each stop, the guest saw %q, want %q", got, want)
		}
	}
	// Create stops the sandbox it booted, with no data volume mounted.
	stops(t, "halt", "stop")

	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
	stops(t, "halt", "stop", "halt", "stop")

	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	stops(t, "halt", "stop", "halt", "stop", "halt", "stop")

	// A start whose systemd does not launch stops the sandbox it started.
	limit := launchLimit
	launchLimit = 2 * time.Second
	t.Cleanup(func() { launchLimit = limit })
	if err := os.Remove(filepath.Join(root, fakeServices, systemdService)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err == nil {
		t.Fatal("Start of a VM whose systemd does not run succeeded")
	}
	stops(t, "halt", "stop", "halt", "stop", "halt", "stop", "halt", "stop")
}

// TestAStartSaysWhenTheGuestHasNoInitService: a Start of a VM whose
// service is gone fails with machine.ErrGuestInitMissing. One whose systemd
// exits with its service still there, or whose supervisor cannot be reached
// or does not answer, fails without it. So does one whose caller gives up
// before launchLimit, when the supervisor may not have read its services
// yet. Each leaves the sandbox stopped.
func TestAStartSaysWhenTheGuestHasNoInitService(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	limit, wait := launchLimit, supervisorWait
	supervisorWait = 2 * time.Second
	t.Cleanup(func() { launchLimit, supervisorWait = limit, wait })
	for name, c := range map[string]struct {
		lose    func(service string) error
		missing bool
		gaveUp  bool
	}{
		"gone":   {lose: os.Remove, missing: true},
		"left":   {lose: os.Remove, gaveUp: true},
		"exited": {lose: func(s string) error { return os.WriteFile(s+fakeExited, nil, 0o600) }},
		"unreachable": {lose: func(s string) error {
			return errors.Join(os.WriteFile(s+fakeExited, nil, 0o600), os.WriteFile(s+".unreachable", nil, 0o600))
		}},
		"silent": {lose: func(s string) error {
			return errors.Join(os.WriteFile(s+fakeExited, nil, 0o600), os.WriteFile(s+".get-hangs", nil, 0o600))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			ctx := context.Background()
			d := f.driver(t, name, "debian:sid")
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
			f.mu.Lock()
			s := f.sandboxes[0]
			f.mu.Unlock()
			if err := c.lose(filepath.Join(s.root, fakeServices, systemdService)); err != nil {
				t.Fatal(err)
			}
			launchLimit = 2 * time.Second
			if c.gaveUp {
				launchLimit = time.Minute
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
			}
			_, err = d.Start(ctx, inst, machine.BootOptions{})
			t.Logf("Start: %v", err)
			if err == nil || errors.Is(err, machine.ErrGuestInitMissing) != c.missing {
				t.Errorf("Start: %v; want missing init = %t", err, c.missing)
			}
			if err != nil && !strings.Contains(err.Error(), "systemd was not launched in dev") {
				t.Errorf("Start: %v; want it to say systemd was not launched", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if s.status != "stopped" {
				t.Errorf("a refused start left the sandbox %s", s.status)
			}
		})
	}
}

// TestAGuestOperationWithoutSystemdIsAnError: once a running VM's systemd is
// gone, every guest operation fails with machine.ErrGuestNotRunning, not an
// exit status a command of the caller's could have returned, while a
// command of the caller's that exits 125 itself is still its exit status.
func TestAGuestOperationWithoutSystemdIsAnError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "gone", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo out; exit 125"}}, nil, &out, io.Discard)
	if err != nil || code != 125 || out.String() != "out\n" {
		t.Errorf("a command that exits 125 itself: exit %d, %q, %v; want exit 125, \"out\\n\", no error", code, out.String(), err)
	}

	f.mu.Lock()
	s := f.sandboxes[0]
	f.mu.Unlock()
	if err := os.Remove(filepath.Join(s.root, fakeServices, systemdService)); err != nil {
		t.Fatal(err)
	}
	notRunning := regexp.MustCompile("^archil: process [^ :]+: systemd is not running in the guest: " +
		regexp.QuoteMeta(machine.ErrGuestNotRunning.Error()) + "$")
	for op, call := range map[string]func() error{
		"exec": func() error {
			code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
			if err == nil {
				return fmt.Errorf("exit %d and no error", code)
			}
			return err
		},
		"copy to": func() error { return m.CopyTo(ctx, "/scratch", bytes.NewReader(nil)) },
		"copy from": func() error {
			r, err := m.CopyFrom(ctx, "/etc")
			if err == nil {
				_ = r.Close()
			}
			return err
		},
		"info": func() error { _, err := m.Info(ctx); return err },
	} {
		err := call()
		if !errors.Is(err, machine.ErrGuestNotRunning) {
			t.Errorf("%s on a VM whose systemd is gone: %v, want machine.ErrGuestNotRunning", op, err)
		}
		if errors.Is(err, machine.ErrNotRunning) {
			t.Errorf("%s on a VM whose systemd is gone: %v reads as stopped", op, err)
		}
		if err != nil && !strings.Contains(err.Error(), "systemd is not running in the guest") {
			t.Errorf("%s on a VM whose systemd is gone: %v, want the guest's own words", op, err)
		}
		// An exec's error is its leased process's, with nothing added.
		if op == "exec" && err != nil && !notRunning.MatchString(err.Error()) {
			t.Errorf("exec on a VM whose systemd is gone: %q, want it to match %q", err, notRunning)
		}
	}
}

// Even when the sandbox response omits the mount, the guest can see it.
func TestLegacyWorkspaceFlushUsesGuestMount(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil guest runs on Linux")
	}
	ctx := t.Context()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "legacy-stop", "debian:sid")
	id, fresh, err := d.api.createDisk(ctx, d.dataDiskName("workspace"))
	if err != nil || !fresh {
		t.Fatalf("seed legacy disk %q, fresh=%t: %v", id, fresh, err)
	}
	labels := d.labels(machine.InstanceSpec{Name: "workspace"})
	delete(labels, labelRootOnly)
	sb, err := d.api.createSandbox(ctx, createSandbox{
		Name: d.sandboxName("workspace"), Labels: labels,
		Mounts: []mount{{DiskID: id, Path: dataDiskPath}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	root := f.sandboxes[0].root
	f.sandboxes[0].mounts = nil
	f.mu.Unlock()
	if reported, err := d.api.sandbox(ctx, sb.ID); err != nil || len(reported.Mounts) != 0 {
		t.Fatalf("expected an omitted mount: %+v, %v", reported.Mounts, err)
	}
	marker := filepath.Join(root, fakeSyncFails)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, machine.Instance{ID: sb.ID, Name: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err == nil || !strings.Contains(err.Error(), "archil sync "+dataDiskPath) {
		t.Fatalf("failed flush: %v", err)
	}
	if status, err := d.api.sandbox(ctx, sb.ID); err != nil || status.Status != "running" {
		t.Fatalf("failed flush stopped the sandbox: %+v, %v", status, err)
	}
	logPath := filepath.Join(root, fakeStops)
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed flush sent a stop: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(logPath); err != nil || string(got) != "halt "+dataDiskPath+"\nstop\n" {
		t.Fatalf("flush must precede stop: %q, %v", got, err)
	}
}

// TestTheReportAnswersWhenSystemdIsGone: Report gives, while the sandbox
// runs, a guest-init component of systemd's service, its details Archil's
// supervisor's get, events, and logs, run outside systemd's namespaces, so
// they answer once systemd has exited and every guest operation is
// machine.ErrGuestNotRunning: its health then down. Each detail is its last
// machine.ReportDetailLimit bytes from its first whole line; one that does
// not answer is its Error,
// and the rest still answer; a service the supervisor does not have is
// down. A stopped VM's report is empty, and a gone one machine.ErrNotFound.
func TestTheReportAnswersWhenSystemdIsGone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Archil's guests run on the host, and Archil's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "report", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if report, err := d.Report(ctx, inst); err != nil || len(report.Components) != 0 {
		t.Errorf("Report of a stopped VM: %+v, %v; want it empty", report, err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	guestInit := func(t *testing.T) machine.Component {
		t.Helper()
		report, err := d.Report(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Components) != 1 || report.Components[0].Kind != machine.ComponentGuestInit || report.Components[0].Name != systemdService {
			t.Fatalf("Report: %+v; want one %s component, %s", report, machine.ComponentGuestInit, systemdService)
		}
		return report.Components[0]
	}
	if c := guestInit(t); c.Health != machine.HealthOK || c.Summary != "systemd's service is active" {
		t.Errorf("guest-init of a running VM: %+v; want ok, active", c)
	}

	// systemd exits: the supervisor keeps the service, inactive, with what
	// it saw, as Archil's events say it (2026-12-09), and a log longer than
	// the bound.
	f.mu.Lock()
	s := f.sandboxes[0]
	f.mu.Unlock()
	service := filepath.Join(s.root, fakeServices, systemdService)
	events := `{"service":"disco-vm-systemd","event":"started","message":"started"}
{"service":"disco-vm-systemd","event":"failed","message":"exit-code"}
{"service":"disco-vm-systemd","event":"stopped","message":"stopped"}
`
	var b strings.Builder
	for i := 0; b.Len() <= machine.ReportDetailLimit; i++ {
		fmt.Fprintf(&b, "systemd[1]: line %d é\n", i)
	}
	logs := b.String()
	// What the report keeps of it: its last ReportDetailLimit bytes, from
	// the first whole line.
	kept := logs[len(logs)-machine.ReportDetailLimit:]
	kept = kept[strings.IndexByte(kept, '\n')+1:]
	for name, content := range map[string]string{service + ".events": events, service + ".logs": logs, service + fakeExited: ""} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard); !errors.Is(err, machine.ErrGuestNotRunning) {
		t.Fatalf("exec once systemd is gone: exit %d, %v; want machine.ErrGuestNotRunning", code, err)
	}
	c := guestInit(t)
	if c.Health != machine.HealthDown || c.Reason != "" || c.Summary != "systemd's service is inactive" {
		t.Errorf("guest-init once systemd is gone: %s, %q; want down, inactive", c.Health, c.Summary)
	}
	if len(c.Details) != 3 {
		t.Fatalf("guest-init's details: %+v; want state, events, logs", c.Details)
	}
	for i, w := range []struct{ name, sub, mediaType, text string }{
		{"state", "get", "application/json", `{"enabled":true,"name":"disco-vm-systemd","state":{"restart_count":0,"status":"inactive"}}` + "\n"},
		{"events", "events", "application/x-ndjson", events},
		{"logs", "logs", "text/plain", kept},
	} {
		got := c.Details[i]
		source := archilClient + " services " + w.sub + " " + systemdService
		if w.sub != "get" {
			source = archilClient + " services " + w.sub + " --lines 1000 " + systemdService
		}
		if got.Name != w.name || got.Source != source || got.MediaType != w.mediaType {
			t.Errorf("detail %d: %q from %q as %q; want %q from %q as %q", i, got.Name, got.Source, got.MediaType, w.name, source, w.mediaType)
		}
		if got.Error != "" || got.Text != w.text {
			t.Errorf("%s once systemd is gone: %q, %d bytes ending %q; want no error, %d bytes ending %q", w.name, got.Error, len(got.Text), tail(got.Text), len(w.text), tail(w.text))
		}
	}

	// A detail that does not answer (a log that follows, say) is its Error,
	// within supervisorWait, and the others still answer.
	defer func(wait time.Duration) { supervisorWait = wait }(supervisorWait)
	supervisorWait = 2 * time.Second
	if err := os.WriteFile(service+".logs-hangs", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c = guestInit(t)
	if took := time.Since(start); took > 3*supervisorWait {
		t.Errorf("Report whose logs hang took %s, past its bound of %s", took, supervisorWait)
	}
	if c.Health != machine.HealthDown || c.Details[2].Error == "" || c.Details[0].Error != "" || c.Details[1].Text != events {
		t.Errorf("Report whose logs hang: %+v; want logs' Error, and state and events answered", c)
	}
	// A state that does not answer is unknown, and still no error.
	if err := os.WriteFile(service+".get-hangs", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if c := guestInit(t); c.Health != machine.HealthUnknown || c.Details[0].Error == "" {
		t.Errorf("Report whose state hangs: %+v; want unknown, state's Error", c)
	}
	// A caller that gives up first has its own error, not a health.
	short, cancel := context.WithTimeout(ctx, supervisorWait/2)
	defer cancel()
	if report, err := d.Report(short, inst); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Report whose caller gave up: %+v, %v; want context.DeadlineExceeded", report, err)
	}
	for _, sub := range []string{"get", "logs"} {
		if err := os.Remove(service + "." + sub + "-hangs"); err != nil {
			t.Fatal(err)
		}
	}

	// A service the supervisor does not have is down, and the supervisor's
	// words are its state's.
	if err := os.Remove(service); err != nil {
		t.Fatal(err)
	}
	c = guestInit(t)
	if c.Health != machine.HealthDown || c.Reason != machine.ReasonInitMissing || c.Details[0].Error != "exit 1" || c.Details[0].MediaType != "text/plain" || c.Details[1].MediaType != "text/plain" || !strings.Contains(c.Details[0].Text, "service not found") {
		t.Errorf("guest-init with no service: %+v; want down, its reason the missing service, exit 1 and the supervisor's words", c)
	}

	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Report(ctx, inst); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("Report of a destroyed VM: %v, want machine.ErrNotFound", err)
	}
}

// getActive and getInactive are Archil's whole answers to `services get
// disco-vm-systemd`, verbatim, each the state detail's text of a `disco-vm
// inspect` of one VM on Archil (2026-12-10, aws-us-east-1, debian:sid):
// getActive just after `run`, getInactive once `services stop` had run.
const (
	getActive = `{
  "after": [],
  "command": [
    "sh",
    "-c",
    "trap 'exit 143' TERM INT HUP\nmount --make-rshared / || exit\nunshare --pid --fork --mount-proc --propagation slave --kill-child /lib/systemd/systemd --system --unit=multi-user.target </dev/null &\nu=$!\ntrap 'kill -KILL \"$u\"; exit 143' TERM INT HUP\nwait \"$u\""
  ],
  "enabled": true,
  "env": {},
  "name": "disco-vm-systemd",
  "state": {
    "exit_status": null,
    "pid": 860,
    "restart_count": 0,
    "result": null,
    "status": "active"
  },
  "tcp_port": null,
  "working_dir": null
}

`
	getInactive = `{
  "after": [],
  "command": [
    "sh",
    "-c",
    "trap 'exit 143' TERM INT HUP\nmount --make-rshared / || exit\nunshare --pid --fork --mount-proc --propagation slave --kill-child /lib/systemd/systemd --system --unit=multi-user.target </dev/null &\nu=$!\ntrap 'kill -KILL \"$u\"; exit 143' TERM INT HUP\nwait \"$u\""
  ],
  "enabled": false,
  "env": {},
  "name": "disco-vm-systemd",
  "state": {
    "exit_status": null,
    "pid": null,
    "restart_count": 0,
    "result": null,
    "status": "inactive"
  },
  "tcp_port": null,
  "working_dir": null
}

`
)

// TestGuestInitHealth reads the supervisor's state as Archil answers it:
// active ok and inactive down, Archil's answers verbatim; activating, which
// Archil was seen to say just after a start, degraded, and a restart count,
// each that answer with its status or count changed; a service it lacks
// down, with the reason machine.ReasonInitMissing; and a state that could not be read, or that is not Archil's JSON,
// unknown.
func TestGuestInitHealth(t *testing.T) {
	activating := strings.Replace(getActive, `"status": "active"`, `"status": "activating"`, 1)
	restarted := strings.Replace(getActive, `"restart_count": 0`, `"restart_count": 1`, 1)
	for _, c := range []struct {
		text, err string
		code      int
		health    machine.Health
		reason    machine.Reason
		summary   string
	}{
		{getActive, "", 0, machine.HealthOK, "", "systemd's service is active"},
		{restarted, "", 0, machine.HealthOK, "", "systemd's service is active, restarted 1 time"},
		{strings.Replace(activating, `"restart_count": 0`, `"restart_count": 3`, 1), "", 0, machine.HealthDegraded, "", "systemd's service is activating, restarted 3 times"},
		{getInactive, "", 0, machine.HealthDown, "", "systemd's service is inactive, disabled"},
		{"archil-sandbox: service not found\n", "exit 1", 1, machine.HealthDown, machine.ReasonInitMissing, "Archil's supervisor has no service disco-vm-systemd, so nothing runs systemd"},
		{"archil-sandbox: connect management socket: No such file or directory (os error 2)\n", "exit 1", 1, machine.HealthUnknown, "", "Archil's supervisor's state of disco-vm-systemd could not be read: exit 1"},
		{"", "context deadline exceeded", -1, machine.HealthUnknown, "", "Archil's supervisor's state of disco-vm-systemd could not be read: context deadline exceeded"},
		{"not json", "", 0, machine.HealthUnknown, "", "Archil's supervisor's state of disco-vm-systemd has no status"},
	} {
		health, reason, summary := guestInitHealth(machine.Detail{Text: c.text, Error: c.err}, c.code)
		if health != c.health || reason != c.reason || summary != c.summary {
			t.Errorf("%q (%s, %d): %s, %q, %q; want %s, %q, %q", tail(c.text), c.err, c.code, health, reason, summary, c.health, c.reason, c.summary)
		}
	}
}

func tail(s string) string { return s[max(0, len(s)-40):] }
