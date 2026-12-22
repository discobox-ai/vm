package boxd

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// FromEnv names a committed VM of the pool the real-boxd tests run in,
// livePool, for them to start from. It has to be made with accountInGuest:
// the suite restores its fence targets from it, and boxd restores a VM
// committed from an isolated one as isolated. Unset, they start from a fresh
// VM of boxd's default image.
const FromEnv = "DISCO_VM_BOXD_FROM"

// livePool is the pool the tests against boxd itself make their VMs in, so
// they never list or remove one of someone's own.
const livePool = "conformance"

// TestConformance runs the conformance suite against boxd itself. It needs an
// account, so it runs only where BOXD_API_KEY or BOXD_TOKEN is set, and a
// region, BOXD_REGION. A key
// that issues keys (a `boxd login` session's) runs the issued-key case too;
// an API key cannot issue, and the suite skips it.
func TestConformance(t *testing.T) {
	if !live() {
		t.Skipf("set %s and %s to run the conformance suite against boxd", APIKeyEnv, RegionEnv)
	}
	machinetest.Run(t, envDriver(t, machine.KeyFromEnv("boxd")), machinetest.Config{
		From: os.Getenv(FromEnv),
		// Read back by GetVm once the machine runs. One of the sizes boxd
		// offers, and not 2 vCPU · 8 GiB, the fake's default and maybe the
		// org's, so the read-back proves the size was applied, not defaulted.
		CPUs:    4,
		Memory:  16 << 30,
		Size:    envDriver(t, machine.KeyFromEnv("boxd")).size,
		Timeout: 5 * time.Minute,
		// Not /tmp: Ubuntu clears it at boot, and the suite reads its marker
		// back after one.
		ScratchDir: "/var/lib",
		Pause:      envDriver(t, machine.KeyFromEnv("boxd")).pause,
		// "A guest cannot power its machine off" in docs/drivers/boxd.md.
		SkipPowerOff: "boxd goes on reading a guest that powered itself off as running",
		Keyed: func(keys machine.KeySource) machine.Driver {
			return envDriver(t, keys)
		},
		// TestConformanceFakeAPI runs it against the fake.
		Pool: func(pool string) machine.Driver {
			// The suite's targets, which have to hold the account.
			return holdsAccount(envDriverIn(t, pool, machine.KeyFromEnv("boxd")))
		},
		SkipMaxMachines: "filling the org's machine limit would refuse every other member's machines while the suite holds it",
	})
}

// live reports whether the environment names an account and a region, all
// a test against boxd itself needs; without both it skips, before it
// requires anything.
func live() bool {
	return (os.Getenv(APIKeyEnv) != "" || os.Getenv(TokenEnv) != "") && os.Getenv(RegionEnv) != ""
}

// size reads the size boxd holds the VM's machine to, as someone with
// boxd's API would (GetVm).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	api, err := d.api.API(ctx)
	if err != nil {
		return 0, 0, err
	}
	info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: inst.ID})
	if err != nil {
		return 0, 0, err
	}
	return int(info.GetVcpu()), info.GetMemoryBytes(), nil
}

// pause suspends the VM's machine as someone with boxd's API would
// (SuspendVm), and waits until boxd holds it paused.
func (d *Driver) pause(ctx context.Context, inst machine.Instance) error {
	api, err := d.api.API(ctx)
	if err != nil {
		return err
	}
	if _, err := api.SuspendVm(ctx, &boxdapi.SuspendVmRequest{VmId: inst.ID}); err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: inst.ID})
		if err != nil {
			return err
		}
		if heldPaused(info.GetStatus()) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("boxd: machine " + inst.Name + " is still " + info.GetStatus() + ", not suspended")
		}
		time.Sleep(time.Second)
	}
}

// envDriver is the driver the command line would make in livePool: its
// configuration from the environment, calling boxd with keys.
func envDriver(t *testing.T, keys machine.KeySource) *Driver {
	t.Helper()
	return envDriverIn(t, livePool, keys)
}

// envDriverIn is envDriver in another pool.
func envDriverIn(t *testing.T, pool string, keys machine.KeySource) *Driver {
	t.Helper()
	config, err := machine.ConfigFromValues("boxd", machine.ConfigFromEnv("boxd"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: pool, Keys: keys, DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestConformanceFakeAPI runs the conformance suite against an in-process fake
// of boxd's API, which proves the driver's use of the API and the command
// lines it sends, not boxd: in the home region, at the home endpoint, and in
// another region, at its own. Its guests' commands run on this host, and the
// suite checks that a guest reports linux, so it runs on Linux.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	for _, c := range []struct {
		name, region string
		holds        bool
	}{{name: "region=fra", region: "fra"}, {name: "region=nyc", region: "nyc"}, {name: "accountInGuest", region: "fra", holds: true}} {
		region := c.region
		t.Run(c.name, func(t *testing.T) {
			// A short directory: unix socket paths are limited to about 100
			// bytes.
			dir, err := os.MkdirTemp("", "boxd")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			d, home := fakeDriver(t, dir)
			// Small, so the suite fills it: the org's, in every region.
			home.maxVMs.Store(4)
			served := home
			if region != "fra" {
				served = fakeRegion(t, home, dir, region, "enabled")
				d = fakeIn(t, home, region, machine.DefaultPool, d.api.keys)
			}
			d.accountInGuest = c.holds
			inPool := func(pool string, keys machine.KeySource) *Driver {
				driver := fakeIn(t, home, region, pool, keys)
				driver.accountInGuest = c.holds
				return driver
			}
			// Registered first, so it runs once the suite's own cleanups
			// have.
			t.Cleanup(func() {
				for _, fake := range []*fakeAPI{home, served} {
					fake.mu.Lock()
					if left := len(fake.vms); left != 0 {
						t.Errorf("%d machines were left behind in %s", left, fake.region)
					}
					if left := len(fake.snapshots); left != 0 {
						t.Errorf("%d snapshots were left behind in %s", left, fake.region)
					}
					fake.mu.Unlock()
				}
			})
			// Every machine and snapshot is the region's.
			t.Cleanup(func() {
				if region == "fra" {
					return
				}
				home.mu.Lock()
				defer home.mu.Unlock()
				if len(home.vms) != 0 || len(home.snapshots) != 0 {
					t.Errorf("the home region has %d machines and %d snapshots of a driver in %s", len(home.vms), len(home.snapshots), region)
				}
			})

			machinetest.Run(t, d, machinetest.Config{
				PoolURLUnfenced: c.holds,
				// Not the fake's default size, so every clone is made at its
				// own.
				CPUs:       4,
				Memory:     16 << 30,
				Size:       d.size,
				Timeout:    30 * time.Second,
				ScratchDir: "/scratch",
				Pause:      d.pause,
				// A stand-in's guest is a host process: a stop leaves it, and a
				// power-off would end this host.
				StopKeepsGuest: "the stand-in's guest is a process on this host, which a stop does not end",
				SkipPowerOff:   "the stand-in's guest is a process on this host: powering it off would power off this host",
				// The stand-in's guest is a host process, on the host's clock.
				PauseHold: 2 * time.Second,
				// The stand-in's proxies are at names under boxd.test.
				UnreachedIngress: true,
				SkipFenceProbe:   "the stand-in's guest is a process on this host, which reaches what the host reaches, fenced or not",
				Keyed: func(keys machine.KeySource) machine.Driver {
					return inPool(machine.DefaultPool, keys)
				},
				// The suite's targets, which have to hold the account.
				Pool: func(pool string) machine.Driver { return holdsAccount(inPool(pool, d.api.keys)) },
			})
		})
	}
}

// holdsAccount is d with accountInGuest on: the driver that makes the VMs
// others are fenced to, since boxd peers no fenced VM with an isolated one.
func holdsAccount(d *Driver) *Driver {
	return &Driver{api: d.api, pool: d.pool, base: d.base, accountInGuest: true}
}

// fencedTarget makes a VM to fence others to.
func fencedTarget(t *testing.T, d *Driver) machine.Instance {
	t.Helper()
	target, err := holdsAccount(d).Create(t.Context(), machine.InstanceSpec{Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// commitFresh makes the committed VM name, as every boxd one is made: a
// fresh VM of the driver's image, committed.
func commitFresh(ctx context.Context, d *Driver, name string) (machine.Instance, error) {
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: name})
	if err != nil {
		return machine.Instance{}, err
	}
	return d.Commit(ctx, inst)
}

// TestCommittedVMsAreSnapshots checks that a committed VM is a snapshot under
// its name and no machine, that its name is taken from machines too, that a
// VM created from it outlives its removal, that a committed VM never boots or
// commits again, and that what disco-vm or anyone else named otherwise is
// not listed.
func TestCommittedVMsAreSnapshots(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	dir, err := os.MkdirTemp("", "boxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, fake := fakeDriver(t, dir)
	ctx := context.Background()

	// Every call is reported, with its answer and its time.
	var calls strings.Builder
	machine.SetDebug(&calls)
	t.Cleanup(func() { machine.SetDebug(nil) })
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	machine.SetDebug(nil)
	for _, want := range []string{"boxd CreateVm {name:\"dvm-default--base\"", "image_ref:\"ubuntu-24.04\"", "boxd CreateSnapshot {vm:", "status:\"ready\"", "boxd DestroyVm {vm_id:"} {
		if !strings.Contains(calls.String(), want) {
			t.Errorf("debug output lacks %q:\n%s", want, calls.String())
		}
	}
	if base.Name != "base" || base.ID == "" || base.GuestOS != machine.Linux {
		t.Fatalf("committed %+v", base)
	}
	state := func() (vms, snaps []string) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, v := range fake.vms {
			vms = append(vms, v.name)
		}
		for name := range fake.snapshots {
			snaps = append(snaps, name)
		}
		slices.Sort(vms)
		slices.Sort(snaps)
		return vms, snaps
	}
	if vms, snaps := state(); len(vms) != 0 || !slices.Equal(snaps, []string{"dvm-default--base"}) {
		t.Fatalf("machines %v and snapshots %v, want none and the committed VM's", vms, snaps)
	}
	fake.mu.Lock()
	snapID := fake.snapshots["dvm-default--base"].id
	fake.mu.Unlock()
	if base.ID != snapID {
		t.Fatalf("the committed VM's ID is %s, not its snapshot's, %s", base.ID, snapID)
	}
	if got, err := d.Instance(ctx, "base"); err != nil || got.ID != base.ID {
		t.Fatalf("instance base = %+v, %v; want the snapshot", got, err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "base"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a fresh VM of a committed VM's name: %v, want ErrExists", err)
	}
	if _, err := d.Boot(ctx, base, machine.BootOptions{}); !errors.Is(err, machine.ErrCommitted) {
		t.Fatalf("boot of a committed VM: %v, want ErrCommitted", err)
	}
	if _, err := d.Commit(ctx, base); !errors.Is(err, machine.ErrCommitted) {
		t.Fatalf("commit of a committed VM: %v, want ErrCommitted", err)
	}
	if _, err := d.Attach(ctx, base); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach to a committed VM: %v, want ErrNotRunning", err)
	}
	// Whatever boxd answers GetVm of a snapshot's ID, a committed VM is not
	// running, so the engine reads it as stopped.
	fake.snapshotIDRefused.Store(true)
	if _, err := d.Attach(ctx, base); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach to a committed VM whose ID GetVm refuses: %v, want ErrNotRunning", err)
	}
	fake.snapshotIDRefused.Store(false)
	if _, err := d.Service(ctx, base); !errors.Is(err, machine.ErrCommitted) {
		t.Fatalf("the service of a committed VM: %v, want ErrCommitted", err)
	}

	// What is not a VM's name in the pool is not listed: an image's
	// snapshot and a tag's from before, another pool's, and one the
	// account made by hand.
	fake.mu.Lock()
	for _, name := range []string{
		"dvm-default--" + strings.Repeat("ab", 32),
		"dvm-default--0123456789abcdef--t-discobox-2fbase-3alatest",
		"dvm-other--base",
		"hand-made",
	} {
		fake.snapshots[name] = &fakeSnapshot{id: "snap_" + name, name: name, dir: t.TempDir()}
	}
	fake.mu.Unlock()
	all, err := d.Instances(ctx)
	if err != nil || len(all) != 1 || all[0].Name != "base" {
		t.Fatalf("instances %+v, %v; want base alone", all, err)
	}

	copied, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), copied) })
	if copied.ID == base.ID || copied.From != "" {
		t.Fatalf("a VM created from a committed one: %+v", copied)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "copy-of-copy", From: &copied}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a VM created from a machine, which boxd cannot restore: %v, want ErrNotFound", err)
	}
	if err := d.Destroy(ctx, base); err != nil {
		t.Fatal(err)
	}
	if vms, snaps := state(); !slices.Equal(vms, []string{"dvm-default--copy"}) || slices.Contains(snaps, "dvm-default--base") {
		t.Fatalf("machines %v and snapshots %v after removing the committed VM", vms, snaps)
	}
	if _, err := d.Instance(ctx, "copy"); err != nil {
		t.Fatalf("the copy after its committed VM's removal: %v", err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "again", From: &base}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a VM created from a removed committed VM: %v, want ErrNotFound", err)
	}
}

// TestFreshVMsUseTheConfiguredImage checks that a fresh VM is made from the
// driver's configured image, and from boxd's default one when none is.
func TestFreshVMsUseTheConfiguredImage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	dir, err := os.MkdirTemp("", "boxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, fake := fakeDriver(t, dir)
	ctx := context.Background()
	for _, base := range []string{"", "debian-13"} {
		d.base = base
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: "fresh"})
		if err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		image := fake.vms[inst.ID].imageRef
		fake.mu.Unlock()
		want := base
		if want == "" {
			want = fake.defaultImage
		}
		if image != want {
			t.Errorf("configured %q: made from %q, want %q", base, image, want)
		}
		if err := d.Destroy(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCopyFromMissing checks that copying out a path the guest does not have
// over boxd's exec is an error from CopyFrom itself, carrying the guest's message, not an
// empty tar.
func TestCopyFromMissing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, _ := fakeDriver(t, t.TempDir())
	api, _ := d.api.API(context.Background())
	ctx := context.Background()
	created, err := api.CreateVm(ctx, &boxdapi.CreateVmRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
	defer m.stop()
	if _, err := m.CopyFrom(ctx, "/no/such/file"); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("copy from a missing path: %v", err)
	}
}

// TestCommand checks that a request becomes one line the guest's shell reads
// back word for word, quotes and all, run through sudo as root by default,
// and that its variables are on the line envLine sends on stdin instead.
func TestCommand(t *testing.T) {
	req := machine.ExecRequest{Argv: []string{"sh", "-c", `echo "it's $HOME"`, "a b"}, Env: []string{"K=it's", "L=a\nb"}, Dir: "/tmp/a dir", User: "alice"}
	got := command(req, "TOKEN")
	want := `'sudo' '-n' '-H' '-u' 'alice' '--' 'sh' '-c' ` + quote(envScript) + ` 'sh' '/tmp/a dir' 'DISCO_VM_EXEC=TOKEN' 'sh' '-c' 'echo "it'\''s $HOME"' 'a b'`
	if got != want {
		t.Fatalf("command:\n got %s\nwant %s", got, want)
	}
	line := envLine(req.Env)
	if want := `'K=it'\''s' 'L=a'"$nl"'b'` + "\n"; string(line) != want {
		t.Fatalf("variables line:\n got %q\nwant %q", line, want)
	}
	back, err := parseCommand(got)
	if err == nil {
		err = readEnvLine(bytes.NewReader(line), &back)
	}
	if err != nil || !slices.Equal(back.Argv, req.Argv) || !slices.Equal(back.Env, append(req.Env, "DISCO_VM_EXEC=TOKEN")) || back.Dir != req.Dir || back.User != req.User {
		t.Fatalf("read back %+v, %v", back, err)
	}
	if def := command(machine.ExecRequest{Argv: []string{"true"}}, "TOKEN"); def != `'sudo' '-n' '-H' '-u' 'root' '--' 'sh' '-c' `+quote(envScript)+` 'sh' '/' 'DISCO_VM_EXEC=TOKEN' 'true'` {
		t.Fatalf("default command: %s", def)
	}
	if def := envLine(nil); string(def) != "\n" {
		t.Fatalf("no variables: %q", def)
	}
}

// TestCommandKeepsVariablesOffSudosLine checks that an exec's variables
// reach its process without being in sudo's own command line or its
// environment, which sudo writes to the guest's journal (COMMAND=..., and
// ENV=... for a variable it lets through). The line runs through a real
// shell, with envLine on its stdin as startExec sends it, and a sudo on PATH
// that records its arguments and environment and then runs what follows its
// "--".
func TestCommandKeepsVariablesOffSudosLine(t *testing.T) {
	needGuestShell(t)
	bin := t.TempDir()
	logged := filepath.Join(bin, "sudo.log")
	sudo := "#!/bin/sh\n{ printf '%s\\n' \"$*\"; env; } >" + quote(logged) + "\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(sudo), 0o755); err != nil {
		t.Fatal(err)
	}
	const secret = "s3cret-value"
	req := machine.ExecRequest{Argv: []string{"sh", "-c", `printf '%s %s' "$API_TOKEN" "$DISCO_VM_EXEC"`}, Env: []string{"API_TOKEN=" + secret}, User: "root"}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command(req, "TOKEN")) //nolint:gosec // G204: the test's own line
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdin = bytes.NewReader(envLine(req.Env))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := string(out); got != secret+" TOKEN" {
		t.Fatalf("process saw %q, want %q", got, secret+" TOKEN")
	}
	line, err := os.ReadFile(logged)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(line), secret) {
		t.Fatalf("sudo's command line or environment, which it logs, holds the variable: %s", strings.TrimSpace(string(line)))
	}
}

// TestCommandCarriesVariables checks, through a real shell and a sudo that
// passes on its environment, that envScript gives the process each variable
// unchanged, whatever its value holds, in the request's directory, with the
// token after the request's own so a DISCO_VM_EXEC of the request's does not
// replace it, none of envScript's own variables, and the request's input
// whole after envLine's line; and that without the line it runs nothing.
func TestCommandCarriesVariables(t *testing.T) {
	needGuestShell(t)
	bin := t.TempDir()
	sudo := "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(sudo), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "a dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	odd := "it's /a %s \"$HOME\" \"$nl\" `x` \\\nline two\n"
	req := machine.ExecRequest{
		Argv: []string{"sh", "-c", `printf '%s|%s|%s|%s|%s|' "$ODD" "$EMPTY" "$DISCO_VM_EXEC" "${v-unset}${d-unset}${nl-unset}" "$PWD"; cat`},
		Env:  []string{"ODD=" + odd, "EMPTY=", "DISCO_VM_EXEC=theirs"},
		Dir:  dir,
	}
	const input = "first line\nsecond line\n"
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command(req, "TOKEN")) //nolint:gosec // G204: the test's own line
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdin = io.MultiReader(bytes.NewReader(envLine(req.Env)), strings.NewReader(input))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := string(out), odd+"||TOKEN|unsetunsetunset|"+dir+"|"+input; got != want {
		t.Fatalf("process saw %q, want %q", got, want)
	}

	// A stdin that ends before the line's newline runs nothing.
	cmd = exec.CommandContext(t.Context(), "sh", "-c", command(req, "TOKEN")) //nolint:gosec // G204: the test's own line
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader("'ODD=cut short'")
	out, err = cmd.Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 127 || len(out) != 0 {
		t.Fatalf("no variables line: output %q, %v; want nothing, exit 127", out, err)
	}
}

// needGuestShell skips a test that runs command's line here unless this is
// Linux with an sh, as a boxd guest is: the line needs GNU env's -C.
func needGuestShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("command's line runs in a Linux guest")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
}

// TestKillGivesUp checks that Kill returns, and Done closes with an error that
// says so, when boxd stops answering: an orderly stop's fallback
// (Booted.Shutdown) calls Kill with no deadline and then waits on Done.
func TestKillGivesUp(t *testing.T) {
	defer func(poll, limit time.Duration) { pollEvery, killLimit = poll, limit }(pollEvery, killLimit)
	pollEvery, killLimit = 100*time.Millisecond, time.Second
	d, fake := fakeDriver(t, t.TempDir())
	api, _ := d.api.API(context.Background())
	created, err := api.CreateVm(context.Background(), &boxdapi.CreateVmRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
	fake.down.Store(true)

	returned := make(chan error, 1)
	go func() { returned <- m.Kill(context.Background()) }()
	select {
	case err := <-returned:
		if err == nil || !strings.Contains(err.Error(), "may still be running") {
			t.Fatalf("kill with boxd down: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Kill did not give up")
	}
	select {
	case <-m.Done():
	default:
		t.Fatal("Done is open after Kill gave up")
	}
	if m.Err() == nil {
		t.Fatal("a machine given up reports no error")
	}
}

// TestShutdownFlushesFirst stops a machine only once the guest's writes are
// flushed. A flush that fails is Shutdown's error, with no stop asked, so the
// caller falls back to Kill and cuts no snapshot from the disk.
func TestShutdownFlushesFirst(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	defer func(poll time.Duration) { pollEvery = poll }(pollEvery)
	pollEvery = 50 * time.Millisecond
	for _, fails := range []bool{false, true} {
		d, fake := fakeDriver(t, t.TempDir())
		fake.syncFails.Store(fails)
		api, _ := d.api.API(context.Background())
		ctx := context.Background()
		created, err := api.CreateVm(ctx, &boxdapi.CreateVmRequest{})
		if err != nil {
			t.Fatal(err)
		}
		m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
		t.Cleanup(m.stop)
		err = m.Shutdown(ctx, false)
		if (err != nil) != fails {
			t.Fatalf("with the flush failing %v, Shutdown = %v", fails, err)
		}
		want := "stopped"
		if fails {
			want = "running"
		} else {
			select {
			case <-m.Done():
			case <-time.After(30 * time.Second):
				t.Fatal("the machine did not stop")
			}
			if err := m.Err(); err != nil {
				t.Fatalf("an orderly stop ended in %v", err)
			}
		}
		fake.mu.Lock()
		v, _ := fake.vm(created.GetVmId())
		state := v.status
		fake.mu.Unlock()
		if state != want {
			t.Fatalf("with the flush failing %v, the machine is %s, want %s", fails, state, want)
		}
	}
}

// TestCreateUndone leaves nothing of an instance whose create failed partway,
// so the name can be made again, with its URL.
func TestCreateUndone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	dir, err := os.MkdirTemp("", "boxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, fake := fakeDriver(t, dir)
	ctx := context.Background()
	spec := machine.InstanceSpec{Name: "first"}
	fake.mu.Lock()
	fake.proxyErr = errors.New("proxy unavailable")
	fake.mu.Unlock()
	if _, err := d.Create(ctx, spec); err == nil {
		t.Fatal("a create with no proxy succeeded")
	}
	fake.mu.Lock()
	left := len(fake.vms)
	fake.proxyErr = nil
	fake.mu.Unlock()
	if left != 0 {
		t.Fatalf("a failed create left %d machines", left)
	}
	inst, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("the next create: %v", err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if svc, err := d.Service(ctx, inst); err != nil || svc.IngressURL == "" {
		t.Fatalf("the next create's service = %+v, %v", svc, err)
	}
	if _, err := d.Create(ctx, spec); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a second instance of the name: %v, want ErrExists", err)
	}
}

// TestCreateAndCommitOutlastAGuestThatDoesNotAnswer creates and commits a VM
// whose first ask of each boot whether the guest is settled never answers,
// as `systemctl is-system-running --wait` sent early in a boot has hung until
// its timeout though the guest booted seconds in: each asks again once
// readyAttempt is up, and finishes within seconds of that.
func TestCreateAndCommitOutlastAGuestThatDoesNotAnswer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, fake := fakeDriver(t, t.TempDir())
	within := func(what string, step func(context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), readyAttempt+15*time.Second)
		defer cancel()
		fake.readyHangs.Store(1)
		began := time.Now()
		if err := step(ctx); err != nil {
			t.Fatalf("%s after %s: %v", what, time.Since(began).Round(time.Second), err)
		}
		if took := time.Since(began); took > readyAttempt+5*time.Second {
			t.Errorf("%s took %s; want it within seconds of the unanswered ask's %s", what, took.Round(time.Second), readyAttempt)
		}
		if left := fake.readyHangs.Load(); left > 0 {
			t.Errorf("%s did not wait for a settled guest", what)
		}
	}
	var inst machine.Instance
	within("create", func(ctx context.Context) (err error) {
		inst, err = d.Create(ctx, machine.InstanceSpec{Name: "early"})
		return err
	})
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	within("commit", func(ctx context.Context) (err error) {
		inst, err = d.Commit(ctx, inst)
		return err
	})
}

// TestCommitWaitsForASettledGuest commits a VM whose guest is still booting
// when it is first asked, with systemd's bus not up and then systemd
// starting, and that finishes with a unit failed: the commit waits for
// systemd to finish starting it, and a degraded guest is settled.
func TestCommitWaitsForASettledGuest(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "booting"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	booting := []string{
		"|Failed to connect to bus: No such file or directory|1",
		"initializing||1",
		"starting||1",
		"degraded||1",
	}
	fake.mu.Lock()
	fake.readyAnswers = slices.Clone(booting)
	fake.mu.Unlock()
	if inst, err = d.Commit(ctx, inst); err != nil {
		t.Fatalf("commit: %v", err)
	}
	fake.mu.Lock()
	left := len(fake.readyAnswers)
	fake.mu.Unlock()
	if left != 0 {
		t.Errorf("the commit snapshotted the guest with %d of systemd's %d answers unasked", left, len(booting))
	}
}

// TestCreateWaitsForAMachineNotYetSeen checks that a create whose machine
// boxd does not find for a moment after CreateVm succeeds: the NotFound boxd
// answered the idle-timer call with (region fra, 2026-11-15) is made again,
// not taken for a machine gone, with the egress fence set first or not.
func TestCreateWaitsForAMachineNotYetSeen(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	// accountInGuest skips the isolation read, which would otherwise answer
	// both NotFounds before the calls after it.
	for _, c := range []struct {
		egress *machine.EgressTo
		holds  bool
	}{{}, {egress: &machine.EgressTo{Instance: "target"}}, {holds: true}} {
		egress := c.egress
		dir, err := os.MkdirTemp("", "boxd")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		d, fake := fakeDriver(t, dir)
		d.accountInGuest = c.holds
		ctx := context.Background()
		if egress != nil {
			fencedTarget(t, d)
		}
		spec := machine.InstanceSpec{Name: "unseen", Egress: egress, URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}}
		// The first call on the machine, and the one made again after it.
		fake.unseen.Store(2)
		inst, err := d.Create(ctx, spec)
		if err != nil {
			t.Fatalf("egress %+v: a create whose machine boxd did not find at first: %v", egress, err)
		}
		t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
		fake.mu.Lock()
		v, err := fake.vm(inst.ID)
		fake.mu.Unlock()
		if err != nil || v.status != "stopped" {
			t.Fatalf("egress %+v: the created VM's machine is %+v, %v; want it stopped", egress, v, err)
		}
	}
}

// TestCreateUndoneSaysWhatItLeft checks that a failed create whose machine
// cannot be shown destroyed says so, naming the machine, rather than dropping
// the destroy's error: boxd refuses the destroy, answers it NotFound while it
// still lists the machine, or never finds the machine at all.
func TestCreateUndoneSaysWhatItLeft(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	defer func(limit time.Duration) { appearLimit = limit }(appearLimit)
	appearLimit = time.Second
	defer func(limit time.Duration) { writeShows = limit }(writeShows)
	writeShows = time.Second
	for _, tc := range []struct {
		name       string
		unseen     bool
		destroyErr error
		want       string
	}{
		{name: "refused", destroyErr: status.Error(codes.Unavailable, "boxd is unreachable"), want: "is left: destroy"},
		{name: "not found but listed", destroyErr: status.Error(codes.NotFound, "vm not found"), want: "may be left"},
		{name: "never found", unseen: true, want: "may be left"},
	} {
		dir, err := os.MkdirTemp("", "boxd")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		d, fake := fakeDriver(t, dir)
		ctx := context.Background()
		target := fencedTarget(t, d)
		if tc.unseen {
			fake.unseen.Store(1 << 30)
		} else {
			// The fence is read back unset, and the create fails.
			fake.egressIgnored.Store(true)
		}
		fake.mu.Lock()
		fake.destroyErr = tc.destroyErr
		fake.mu.Unlock()
		_, err = d.Create(ctx, machine.InstanceSpec{Name: "left", Egress: &machine.EgressTo{Instance: target.Name}})
		fake.unseen.Store(0)
		fake.mu.Lock()
		fake.destroyErr = nil
		var left []string
		for _, v := range fake.vms {
			if v.id != target.ID {
				left = append(left, v.id)
			}
		}
		fake.mu.Unlock()
		if len(left) != 1 {
			t.Fatalf("%s: the fake has machines %v beside the target, want the one left", tc.name, left)
		}
		if err == nil || !strings.Contains(err.Error(), "undo the create of") || !strings.Contains(err.Error(), "machine "+left[0]+" "+tc.want) {
			t.Fatalf("%s: a create that left %s failed with %v", tc.name, left[0], err)
		}
	}
}

// TestCreateUndoneTrustsAListedDestroy checks that a failed create's
// cleanup counts its machine gone when DestroyVm answers NotFound and ListVms
// no longer lists it, once a step of the create had found it: the create
// fails at its proxy, after the idle timers.
func TestCreateUndoneTrustsAListedDestroy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	defer func(limit time.Duration) { appearLimit = limit }(appearLimit)
	appearLimit = time.Second
	dir, err := os.MkdirTemp("", "boxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, fake := fakeDriver(t, dir)
	fake.destroyNotFound.Store(true)
	fake.mu.Lock()
	fake.proxyErr = errors.New("proxy unavailable")
	fake.mu.Unlock()
	_, err = d.Create(context.Background(), machine.InstanceSpec{Name: "gone"})
	if err == nil || !strings.Contains(err.Error(), "proxy unavailable") || strings.Contains(err.Error(), "undo the create of") {
		t.Fatalf("a create whose machine was destroyed failed with %v, want its proxy's error alone", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.vms) != 0 {
		t.Fatalf("a failed create left %d machines", len(fake.vms))
	}
}

// fakeDriver serves a fake boxd API on loopback, the home region "fra", and
// returns a driver bound to it in fra, which calls it as the owner's
// interactive session.
func fakeDriver(t *testing.T, dir string) (*Driver, *fakeAPI) {
	t.Helper()
	fake := newFakeAPI(dir)
	fake.region = "fra"
	serveFake(t, fake)
	tokens := fake.tokenServer()
	t.Cleanup(tokens.Close)
	fake.tokenURL = tokens.URL
	fake.regions = []*boxdapi.Region{{Id: "fra", Name: "Frankfurt", ApiEndpoint: fake.addr, Home: true, OrgState: "enabled"}}
	return fakeKeyed(t, fake, machine.DefaultPool, machine.StaticKey(machine.Key{Driver: "boxd", Secret: fakeSession})), fake
}

// fakeRegion serves another region of home's boxd, which the org has in
// state ("enabled", "available"), at an api_endpoint given as a URL, and
// returns its API. Its keys and tokens are home's.
func fakeRegion(t *testing.T, home *fakeAPI, dir, id, state string) *fakeAPI {
	t.Helper()
	region := newFakeAPI(dir)
	region.region, region.account, region.tokenURL = id, home, home.tokenURL
	serveFake(t, region)
	home.mu.Lock()
	defer home.mu.Unlock()
	home.regions = append(home.regions, &boxdapi.Region{Id: id, ApiEndpoint: "https://" + region.addr, OrgState: state})
	return region
}

// serveFake serves fake's API on loopback, at fake.addr.
func serveFake(t *testing.T, fake *fakeAPI) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(fake.unaryAuth), grpc.StreamInterceptor(fake.streamAuth))
	boxdapi.RegisterBoxdApiServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	fake.addr = listener.Addr().String()
}

// fakeKeyed is a driver of the fake API home for a pool, with a key, in
// home's own region.
func fakeKeyed(t *testing.T, home *fakeAPI, pool string, keys machine.KeySource) *Driver {
	t.Helper()
	return fakeIn(t, home, home.region, pool, keys)
}

// fakeIn is a driver of the fake boxd whose home endpoint is home, in a
// region, for a pool, with a key. It dials in plain text
// and through no proxy.
func fakeIn(t *testing.T, home *fakeAPI, region, pool string, keys machine.KeySource) *Driver {
	t.Helper()
	c := &client{addr: home.addr, tokenURL: home.tokenURL, region: region, keys: keys, creds: insecure.NewCredentials(), http: http.DefaultClient}
	t.Cleanup(func() {
		c.dialMu.Lock()
		defer c.dialMu.Unlock()
		for _, conn := range c.conns {
			_ = conn.Close()
		}
	})
	return &Driver{api: c, pool: pool}
}

// TestDestroyRemovesItsMachinesSnapshot checks that destroying a machine also
// removes a snapshot of its name that is not ready, so a pool can be emptied
// while a Commit is in flight: pending, which nothing lists and boxd makes
// ready once the machine is destroyed, and failed, which nothing lists
// either.
func TestDestroyRemovesItsMachinesSnapshot(t *testing.T) {
	for _, status := range []string{"pending", "failed"} {
		t.Run(status, func(t *testing.T) {
			d, fake := fakeDriver(t, t.TempDir())
			ctx := context.Background()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
			if err != nil {
				t.Fatal(err)
			}
			name := "dvm-default--build"
			fake.mu.Lock()
			fake.snapshots[name] = &fakeSnapshot{id: "snap_build", name: name, dir: t.TempDir(), status: status}
			fake.mu.Unlock()
			if err := d.Destroy(ctx, inst); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			_, left := fake.snapshots[name]
			machines := len(fake.vms)
			fake.mu.Unlock()
			if left || machines != 0 {
				t.Fatalf("a %s snapshot left: %v, machines left: %d, after the machine's Destroy", status, left, machines)
			}
		})
	}
}

// TestDestroyedCommittedVMIsNotFound checks that a committed VM is not found
// once its Destroy has returned, though boxd's reads still find its snapshot
// for a few reads after the delete, or do not find it just before.
func TestDestroyedCommittedVMIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name                string
		gets, lists, unseen int
	}{
		{name: "read by name after the delete", gets: 3},
		{name: "listed after the delete", lists: 3},
		{name: "not found before the delete", unseen: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, fake := fakeDriver(t, t.TempDir())
			ctx := context.Background()
			fake.mu.Lock()
			fake.snapshots["dvm-default--base"] = &fakeSnapshot{id: "snap_base", name: "dvm-default--base", dir: t.TempDir()}
			fake.mu.Unlock()
			base, err := d.Instance(ctx, "base")
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.deletedGets, fake.deletedLists, fake.snapshotsUnseen = tc.gets, tc.lists, tc.unseen
			fake.mu.Unlock()
			if err := d.Destroy(ctx, base); err != nil {
				t.Fatal(err)
			}
			if found, err := d.Instance(ctx, "base"); !errors.Is(err, machine.ErrNotFound) {
				t.Fatalf("a removed committed VM: found %+v, %v; want ErrNotFound", found, err)
			}
		})
	}
}

// TestDestroyedMachineIsNotFound checks that a machine is not found once its
// Destroy has returned, though boxd's reads still find it for a few reads
// after DestroyVm answered.
func TestDestroyedMachineIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gets, lists int
	}{
		{name: "read by name", gets: 3},
		{name: "listed", lists: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, fake := fakeDriver(t, t.TempDir())
			ctx := context.Background()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.destroyedGets, fake.destroyedLists = tc.gets, tc.lists
			fake.mu.Unlock()
			if err := d.Destroy(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if found, err := d.Instance(ctx, "build"); !errors.Is(err, machine.ErrNotFound) {
				t.Fatalf("a removed VM: found %+v, %v; want ErrNotFound", found, err)
			}
		})
	}
}

// committedBase puts a ready snapshot of the default pool's VM base in the
// fake, and returns it as a VM.
func committedBase(t *testing.T, d *Driver, fake *fakeAPI) machine.Instance {
	t.Helper()
	fake.mu.Lock()
	fake.snapshots["dvm-default--base"] = &fakeSnapshot{id: "snap_base", name: "dvm-default--base", dir: t.TempDir()}
	fake.mu.Unlock()
	base, err := d.Instance(context.Background(), "base")
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// TestDestroyDeletesAgainWhatNotFoundLeft checks that a DeleteSnapshot
// answered NotFound for a snapshot boxd still finds is made again.
func TestDestroyDeletesAgainWhatNotFoundLeft(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	base := committedBase(t, d, fake)
	fake.mu.Lock()
	fake.snapshotDeletesUnseen = 1
	fake.mu.Unlock()
	if err := d.Destroy(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.snapshots) != 0 || fake.snapshotDeletes != 2 {
		t.Fatalf("%d snapshots left after %d deletes, want none after 2", len(fake.snapshots), fake.snapshotDeletes)
	}
}

// TestDestroyFailsWhileItsSnapshotIsFound checks that a Destroy whose
// snapshot boxd goes on finding fails once its limit has passed, naming the
// snapshot and its ID, and asks for the delete boxd answered only once.
func TestDestroyFailsWhileItsSnapshotIsFound(t *testing.T) {
	defer func(limit, every time.Duration) { goneLimit, goneEvery = limit, every }(goneLimit, goneEvery)
	goneLimit, goneEvery = 200*time.Millisecond, 10*time.Millisecond
	d, fake := fakeDriver(t, t.TempDir())
	base := committedBase(t, d, fake)
	fake.mu.Lock()
	fake.deletedGets = 1 << 30
	fake.mu.Unlock()
	err := d.Destroy(context.Background(), base)
	if err == nil || !strings.Contains(err.Error(), "snapshot dvm-default--base (snap_base)") {
		t.Fatalf("a Destroy whose snapshot is still found = %v, want a failure naming it", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.snapshotDeletes != 1 {
		t.Fatalf("the snapshot was deleted %d times, want once", fake.snapshotDeletes)
	}
}

// TestDestroyLeavesANewSnapshotOfItsName checks that a snapshot taken under
// the name of the one a Destroy deletes, just after the delete, is neither
// waited for nor deleted: when boxd answers the delete, and when another
// caller made it first, so boxd answers NotFound while a read still lists the
// old snapshot and Destroy deletes again.
func TestDestroyLeavesANewSnapshotOfItsName(t *testing.T) {
	for _, elsewhere := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted elsewhere %v", elsewhere), func(t *testing.T) {
			d, fake := fakeDriver(t, t.TempDir())
			base := committedBase(t, d, fake)
			fake.mu.Lock()
			fake.snapshotOnDelete = &fakeSnapshot{id: "snap_new", name: "dvm-default--base", dir: t.TempDir()}
			fake.deletedElsewhere, fake.deletedLists = elsewhere, 1
			fake.mu.Unlock()
			if err := d.Destroy(context.Background(), base); err != nil {
				t.Fatal(err)
			}
			got, err := d.Instance(context.Background(), "base")
			if err != nil || got.ID != "snap_new" {
				t.Fatalf("the VM committed under the removed one's name = %+v, %v; want snap_new", got, err)
			}
		})
	}
}

// TestDestroyRemovesALeftMachineNotListed checks that removing a committed
// VM also destroys the machine its Commit left when GetVm finds it and
// ListVms does not.
func TestDestroyRemovesALeftMachineNotListed(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "base"}); err != nil {
		t.Fatal(err)
	}
	base := committedBase(t, d, fake)
	fake.unlisted.Store(1)
	if err := d.Destroy(ctx, base); err != nil {
		t.Fatal(err)
	}
	if found, err := d.Instance(ctx, "base"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a removed committed VM: found %+v, %v; want ErrNotFound", found, err)
	}
}

// TestDestroyOfAMachineKeepsACommitNotFoundAtFirst checks that destroying a
// machine keeps the ready snapshot of its name though GetSnapshot answers
// NotFound for it at first: taken for none, it would be deleted after as one
// its Commit made meanwhile.
func TestDestroyOfAMachineKeepsACommitNotFoundAtFirst(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "base"})
	if err != nil {
		t.Fatal(err)
	}
	committedBase(t, d, fake)
	fake.mu.Lock()
	fake.snapshotsUnseen = 1
	fake.mu.Unlock()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.snapshots) != 1 || len(fake.vms) != 0 {
		t.Fatalf("snapshots kept: %d, machines left: %d; want 1 and 0", len(fake.snapshots), len(fake.vms))
	}
}

// TestDestroyRemovesASnapshotTakenMeanwhile checks that a snapshot of the
// machine's name that appears while Destroy destroys it, its Commit's, goes
// too.
func TestDestroyRemovesASnapshotTakenMeanwhile(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	fake.snapshotOnDestroy.Store(true)
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	left := len(fake.snapshots)
	fake.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d snapshots left after a Destroy during which one was taken", left)
	}
}

// TestDestroyOfAMachineKeepsAFinishedCommit checks that destroying a machine
// leaves a snapshot of its name that was ready before: a Commit that
// finished, whether or not it has deleted the machine yet, whose committed VM
// Instances lists.
func TestDestroyOfAMachineKeepsAFinishedCommit(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	name := "dvm-default--build"
	fake.mu.Lock()
	fake.snapshots[name] = &fakeSnapshot{id: "snap_build", name: name, dir: t.TempDir()}
	fake.mu.Unlock()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	_, left := fake.snapshots[name]
	machines := len(fake.vms)
	fake.mu.Unlock()
	if !left || machines != 0 {
		t.Fatalf("snapshot kept: %v, machines left: %d; want the snapshot kept and the machine gone", left, machines)
	}
}

// TestDestroyOfACommittedMachineKeepsTheSnapshot checks that destroying a
// machine a Commit has already deleted leaves the committed VM, its snapshot.
func TestDestroyOfACommittedMachineKeepsTheSnapshot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, _ := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	got, err := d.Instance(ctx, "build")
	if err != nil || got.ID != committed.ID {
		t.Fatalf("the committed VM after its old machine's Destroy = %+v, %v; want %s", got, err, committed.ID)
	}
}

// TestCommitFailsWhenItsSnapshotIsDeleted checks that a Commit's wait for its
// snapshot ends, failing, once the snapshot is deleted under it (a Destroy of
// its machine), rather than waiting out its limit.
func TestCommitFailsWhenItsSnapshotIsDeleted(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	api, err := d.api.API(ctx)
	if err != nil {
		t.Fatal(err)
	}
	name := "dvm-default--build"
	fake.mu.Lock()
	fake.snapshots[name] = &fakeSnapshot{id: "snap_build", name: name, dir: t.TempDir(), status: "pending"}
	fake.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := waitSnapshot(ctx, api, name, 1)
		done <- err
	}()
	// Delete it once the wait has seen it.
	for fake.snapshotGets.Load() == 0 {
		select {
		case err := <-done:
			t.Fatalf("waitSnapshot of a pending snapshot ended: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	fake.mu.Lock()
	delete(fake.snapshots, name)
	fake.mu.Unlock()
	if err := <-done; err == nil || ctx.Err() != nil {
		t.Fatalf("waitSnapshot of a deleted snapshot = %v (context %v), want a failure before the deadline", err, ctx.Err())
	}
}

// TestARefusedRestoreFails checks that a create from a committed VM that boxd
// refuses fails with boxd's refusal, at once, and leaves nothing: one whose
// refusal was dropped went on as made, and every step after it named a
// machine "" (vm#247).
func TestARefusedRestoreFails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.restoreErr = status.Error(codes.InvalidArgument, "the fake refuses this restore")
	fake.mu.Unlock()
	fake.takeCalls()
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &base})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "the fake refuses this restore") {
		t.Fatalf("a refused restore: %v, want boxd's refusal", err)
	}
	if calls := fake.takeCalls(); slices.Contains(calls, "GetVm") || slices.Contains(calls, "DestroyVm") {
		t.Fatalf("a refused restore went on: calls %v", calls)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.vms) != 0 {
		t.Fatalf("a refused restore left %d machines", len(fake.vms))
	}
}

// TestASizedCopyIsResized checks that a VM created from a committed one at
// another size than the snapshot's has that size, stopped, and once started:
// boxd restores a snapshot only at its own size, and refuses a restore asked
// for another (fra, 2026-12-01), as the fake does.
func TestASizedCopyIsResized(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, fake := fakeDriver(t, t.TempDir())
	ctx := context.Background()
	base, err := commitFresh(ctx, d, "base")
	if err != nil {
		t.Fatal(err)
	}
	for _, start := range []bool{false, true} {
		spec := machine.InstanceSpec{Name: fmt.Sprintf("copy-%t", start), From: &base, CPUs: 4, Memory: 16 << 30}
		if start {
			spec.Start = &machine.BootOptions{}
		}
		copied, err := d.Create(ctx, spec)
		if err != nil {
			t.Fatalf("create a copy at 4 vCPU, 16 GiB (started %t): %v", start, err)
		}
		t.Cleanup(func() { _ = d.Destroy(context.Background(), copied) })
		if copied.CPUs != 4 || copied.Memory != 16<<30 {
			t.Fatalf("a copy asked for 4 vCPU, 16 GiB (started %t) is %d vCPU, %d bytes", start, copied.CPUs, copied.Memory)
		}
		fake.mu.Lock()
		var vcpu uint32
		var memory uint64
		for _, v := range fake.vms {
			if v.id == copied.ID {
				vcpu, memory = v.vcpu, v.memory
			}
		}
		fake.mu.Unlock()
		if vcpu != 4 || memory != 16<<30 {
			t.Fatalf("the fake's copy (started %t) is %d vCPU, %d bytes, want 4, %d", start, vcpu, memory, 16<<30)
		}
	}
}

// TestExecCloseSaysWhetherTheProcessIsGone: boxd's Exec has no kill that
// answers, so Close of a running process looks for it by its token
// (killScript) and is nil once it is gone; a process killScript still finds
// makes Close an error, and every Close after it; and a process that exited
// is nil with no second Exec (machine.Process.Close).
func TestExecCloseSaysWhetherTheProcessIsGone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake boxd's guests run on the host, and boxd guests are linux")
	}
	d, fake := fakeDriver(t, t.TempDir())
	api, _ := d.api.API(context.Background())
	ctx := context.Background()
	created, err := api.CreateVm(ctx, &boxdapi.CreateVmRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
	defer m.stop()

	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of a running process: %v", err)
	}

	fake.killFails.Store(true)
	p, err = m.Exec(ctx, machine.ExecRequest{Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.Close(); err == nil || !strings.Contains(err.Error(), "still runs") {
			t.Fatalf("Close of a process killScript still finds: %v, want an error", err)
		}
	}

	// killFails still set: an exited process is not looked for, nor a
	// copy out read to its end.
	fake.kills.Store(0)
	fake.mu.Lock()
	root := fake.root(fake.vms[created.GetVmId()])
	fake.mu.Unlock()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := m.CopyFrom(ctx, "/f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tar.NewReader(rc).Next(); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	p, err = m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.CloseStdin()
	if code, err := p.Wait(io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of an exited process: %v", err)
	}
	if n := fake.kills.Load(); n != 0 {
		t.Fatalf("a copy out and an exited process ran killScript %d times, want none", n)
	}
	fake.killFails.Store(false)
}

// TestKillScriptFindsOnlyItsToken runs killScript in this host's shell, as
// boxd's guest does: it kills the process holding its token in its
// environment, leaves one with another token, and does not find itself.
func TestKillScriptFindsOnlyItsToken(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("killScript reads /proc")
	}
	start := func(token string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), "sleep", "60")
		cmd.Env = append(os.Environ(), execVar+"="+token)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	target, other := start("TARGETTOKEN"), start("OTHERTOKEN")
	reaped := make(chan error, 1)
	go func() { reaped <- target.Wait() }()
	out, err := exec.CommandContext(t.Context(), "sh", "-c", killScript, "sh", "TARGETTOKEN").CombinedOutput()
	if err != nil {
		t.Fatalf("killScript: %v: %s", err, out)
	}
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("the process with the token still runs")
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the process with another token is gone: %v", err)
	}
}

// The engine waits longer for a kill than Kill's own bound, so a boxd stop
// still under way is not abandoned and a Kill that runs out returns its own
// error (vm#385).
func TestKillLimitOutlastsKillsOwnBound(t *testing.T) {
	if limit := (&Driver{}).Capabilities().KillLimit; limit <= defaultKillLimit {
		t.Fatalf("Capabilities.KillLimit %s, want more than Kill's own bound, %s", limit, defaultKillLimit)
	}
}
