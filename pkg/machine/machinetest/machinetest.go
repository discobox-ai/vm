// Package machinetest is the conformance suite every machine.Driver must pass.
// It is the definition of done for a driver: the fake driver passes it in CI on
// every OS, and the hcs and vz drivers run it on real hardware.
//
// The suite speaks only the machine interfaces, so it checks exactly the
// contract the engine relies on (ADR 26-11-03-606): a VM is made fresh from
// the driver's base, or installed, found, listed, booted, and reached; a VM
// is found and listed by its name, which no second VM can take, committed or
// not; a booted machine's guest operations answer, and exec carries stdin,
// stdout, stderr, the environment, the working directory, and the exit code;
// an orderly shutdown stops the machine; a running instance is held to the
// size it was created with, where the driver sizes one; a driver that caps
// running guests of an OS boots that many and refuses one more until one
// stops; a driver
// that caps the VMs its provider has refuses a create past the cap until one
// is destroyed; on a driver that reports
// Capabilities.Commit, a committed VM carries its writes to VMs created from
// it and to no one else, and a copy of a copy outlives the first's removal,
// or the driver refuses the removal with ErrInUse, while a driver that does
// not refuses a commit and a copy and changes nothing (ADR 26-11-03-868),
// and every other subtest starts from a fresh VM, so needs no commit; VMs
// run side by side; Kill always works; a VM fenced to one instance at
// create reaches that instance's service and nothing else, across a stop and
// a start, or the driver refuses the fence; a started machine is
// attached to from another call, its service has an ingress URL this process
// connects to where the driver gives one, and a pool URL that is an HTTP URL
// or the ingress one where it has one, and it is found stopped once its
// guest powers off, asked by the driver, or by itself unless
// Config.SkipPowerOff says why not; nothing that ran before a stop runs after the
// start that follows it at once; a
// guest's agent port is dialed through an attached machine and no port but
// the agent's and the service's is, or the driver refuses both; a
// workspace stays on the root across a boot and a refused root replacement;
// and a key
// the driver issues runs the pool's machines, cannot issue another, and
// works no more once it is revoked. That a VM is committed is the caller's
// to record, so the suite never boots one again. Every VM the suite
// makes it removes, a removal that fails fails the case that made it, and
// the suite ends by failing on, and removing, any of its run still in a pool
// it used.
package machinetest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// Config adapts the suite to a driver. The suite starts from From, else
// from an Install on a driver that lists Capabilities.Install, else from a
// fresh VM of the driver's base.
type Config struct {
	// Install makes the committed VM the suite starts from.
	Install machine.InstallSpec
	// From names a committed VM already made to start from, which is how a
	// real driver keeps the suite from reinstalling an OS on every run.
	From string
	// CPUs and Memory size every instance the suite makes.
	CPUs   int
	Memory uint64
	// Size reads the size the provider holds a running instance to, as
	// someone with the provider would (the fake's record of its boot, a
	// container's limits, a stand-in's machine, the launcher's
	// configuration): the suite holds a driver whose definition declares
	// Definition.Sizes to applying CPUs and Memory, and fails one that
	// passes neither Size nor SkipSize.
	Size func(ctx context.Context, inst machine.Instance) (cpus int, memory uint64, err error)
	// SkipSize, when set, says why no Size reads a declaring driver's
	// size back, and the suite skips that subtest saying so.
	SkipSize string
	// Timeout bounds each boot until the guest answers, and each shutdown.
	Timeout time.Duration
	// ScratchDir is a guest directory the suite may write into.
	ScratchDir string
	// UnreachedIngress says an instance's ingress URL names a host this
	// process does not reach, as a stand-in of the provider's API gives:
	// the suite checks the URL, and does not connect to it.
	UnreachedIngress bool
	// URLClient is the HTTP client the suite reaches a credentialed URL
	// with (URLCapabilities.Credential): one that trusts a stand-in's TLS.
	// Nil is a client of the system's roots, speaking HTTP/1.1.
	URLClient *http.Client
	// Credentials lists the credentials the provider still honors for an
	// instance, by ID: on a driver that reports URLCapabilities.Credential,
	// the suite reads it after a commit and after a destroy, and wants
	// none. Nil skips those reads. A provider that lists nothing for a
	// machine it deleted shows nothing after a destroy, so there the read
	// after a commit, of a machine still there, is the one that tells; a
	// stand-in that keeps a deleted machine's credentials tells both.
	Credentials func(ctx context.Context, inst machine.Instance) ([]string, error)
	// URLRefusalStatus is what the provider's edge answers, besides 401 and
	// 403, to a URL that holds a token it does not honor: a wrong one, or
	// one of a machine gone (Daytona's 404). A URL as given must not answer
	// it, so a guest's own answer of that status never passes for the
	// edge's. Zero takes none. It says nothing of a credential in a header.
	URLRefusalStatus int
	// URLRemovedStatus is what the edge answers, in place of
	// URLRefusalStatus, to a URL whose token is removed rather than wrong,
	// where that leaves a hostname the edge fails on instead (Daytona's
	// 502). A guest with nothing listening may answer a URL as given the
	// same, so the driver's own tests show the guest never sees it. Zero
	// is as for a wrong token.
	URLRemovedStatus int
	// HostGuest, when set, says why the guest is no machine of its own: a
	// stand-in whose guest is this host's process, on its network and its
	// mounts. The suite then looks from inside it for nothing only a machine
	// of its own shows: no process ended by a stop, and no host, resolver, or
	// instance beyond a fence (egress-to). The fence is still checked as the
	// driver reports it, and through the relay of a driver that has one
	// (GuestAgent).
	HostGuest string
	// StopKeepsGuest, when set, says why a stop of this stand-in ends no
	// process of its guest, which is a process of this host that the stand-in
	// does not stop. The suite skips the check that a start right after a
	// stop is a new boot, and no other that HostGuest would also skip.
	StopKeepsGuest string
	// FencedAddress, when set, is where egress-to has a fenced guest dial its
	// target's pool URL, by the URL's hostname in TLS: a driver whose fence
	// leaves the guest no resolver, and whose provider connects it by that name
	// whatever address it dials.
	FencedAddress string
	// SkipFenceProbe, when set, says why a fence is not asked from inside
	// this stand-in's guest, which reaches what this host reaches: a fenced
	// guest would reach every target, as no fence is between it and them.
	// The fence is still checked as the driver reports it, and no other check
	// that HostGuest would also skip is skipped.
	SkipFenceProbe string
	// GuestAgent is where the disco-vm agent is in the guest, on a driver
	// whose fenced guest reaches its target through the host, at
	// guest.TargetPort: the suite runs it as `dial-host` to ask the target.
	// Empty is a driver whose fenced guest reaches its target at the target's
	// pool URL, which the suite asks with the guest's curl.
	GuestAgent string
	// Keyed is the driver again, for the same pool, calling its
	// provider with the key keys answers. A driver whose Capabilities.Keys
	// issues needs it.
	Keyed func(keys machine.KeySource) machine.Driver
	// Pool is the driver again, as its owner, for another pool of the
	// same provider (root). A driver that lists Capabilities.EgressTo
	// needs it, or OnePool.
	Pool func(pool string) machine.Driver
	// OnePool says the driver reaches its own pool alone, as a served one
	// does: a target of another pool is refused with ErrUnauthorized, and the
	// suite fences to one of the driver's own.
	OnePool bool
	// Pause pauses a running instance as its provider would (fake's Pause,
	// a stand-in's paused sandbox). Nil skips the subtest of a paused
	// instance, for a driver that cannot be made to pause one.
	Pause func(ctx context.Context, inst machine.Instance) error
	// PauseHold is how long the suite holds an instance paused by
	// Machine.Pause before it resumes it, and checks that the guest's clock
	// caught up: 30 seconds unless set. A driver whose guests read the
	// host's own clock (fake) may hold it less.
	PauseHold time.Duration
	// PowerOff is the command that powers the guest off from inside it, such
	// as systemctl poweroff: the suite runs it with no word to the driver,
	// and wants the instance found stopped, and started again. A run that
	// sets neither it, SkipPowerOff, nor HostGuest fails. A stand-in whose
	// guest is this host's process (HostGuest) would power off this host, and
	// the suite refuses the two together.
	PowerOff []string
	// SkipPowerOff, when set, says why the suite must not power a guest off:
	// a provider that never tells that one is off (boxd), or a guest the case
	// can't run in (hcs's, Windows). A driver it has not been run on yet sets
	// PowerOff, so that its first run tells.
	SkipPowerOff string
	// SharedKernel, when set, says why the guest's boot ID
	// (/proc/sys/kernel/random/boot_id) outlives its stop: it is no machine
	// with a kernel of its own (docker's, a container on its host's). Without
	// it a start after a stop must give a Linux guest another boot ID.
	SharedKernel string
	// SkipMaxMachines, when set, says why the suite must not fill the
	// provider's Capabilities.MaxMachines: a cap others share, such as an
	// account's, would refuse their creates while the suite holds it.
	SkipMaxMachines string
}

// Run runs the suite. The driver is one pool's, and the suite makes and
// removes VMs in it, every name its own.
func Run(t *testing.T, driver machine.Driver, cfg Config) {
	t.Helper()
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.PauseHold == 0 {
		cfg.PauseHold = 30 * time.Second
	}
	ctx := context.Background()
	// Check first: a driver may learn a cap from its provider there
	// (Capabilities.MaxMachines).
	if err := driver.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	caps := driver.Capabilities()
	// What the driver declares of itself, with no driver: its registration.
	def, err := machine.DefinitionOf(driver.Name())
	if err != nil {
		t.Fatalf("the %s driver's definition: %v", driver.Name(), err)
	}

	t.Run("capabilities", func(t *testing.T) {
		if len(caps.GuestOS) == 0 {
			t.Fatal("no guest OS")
		}
		if caps.EgressTo != (caps.URLs.Pool != machine.URLNever) {
			t.Fatalf("the driver reports EgressTo %t and a pool URL %s: only an instance fenced to another has a use for one", caps.EgressTo, caps.URLs.Pool)
		}
		// A driver that installs makes VMs only from what it installs, by
		// copying it (ADR 26-11-03-868 §3).
		if len(caps.Install) > 0 && !caps.Commit {
			t.Fatalf("the driver installs %v, and does not report Commit", caps.Install)
		}
		// The machine's own token is used only through the setting the
		// definition declares.
		if caps.InMachine && def.InMachine == nil {
			t.Fatal("the driver reports InMachine, and its definition declares no in-machine auth")
		}
	})

	suite := t
	run := randomHex(4)
	// Registered first, so it runs last, once every subtest and every other
	// cleanup has removed what it made: a VM or cache of this run still in
	// a pool the suite used is one a removal left behind, which fails the
	// suite, and is removed again so it does not outlive the run. The
	// other pool egress-to makes is the run's alone.
	suite.Cleanup(func() {
		pools := []sweptPool{{driver, func(name string) bool {
			return name == "conformance-"+run || strings.HasPrefix(name, "conformance-"+run+"-")
		}}}
		if caps.EgressTo && cfg.Pool != nil {
			pools = append(pools, sweptPool{cfg.Pool("conformance-" + run), func(string) bool { return true }})
		}
		sweep(suite, pools)
	})
	names := 0
	newName := func() string {
		names++
		return fmt.Sprintf("conformance-%s-%d", run, names)
	}
	// start is what the first VMs are made from: a committed VM, or the
	// driver's base.
	var start machine.InstanceSpec
	switch {
	case cfg.From != "":
		if !caps.Commit {
			t.Fatalf("Config.From %s, on a driver that does not report Commit", cfg.From)
		}
		from, err := driver.Instance(ctx, cfg.From)
		if err != nil {
			t.Fatalf("committed VM %s: %v", cfg.From, err)
		}
		start.From = &from
	case cfg.Install.GuestOS != "" && caps.Installs(cfg.Install.GuestOS):
		installed, err := driver.Install(ctx, cfg.Install, newName())
		if err != nil {
			t.Fatalf("install: %v", err)
		}
		t.Cleanup(func() { remove(t, driver, installed) })
		if installed.GuestOS != cfg.Install.GuestOS {
			t.Fatalf("installed %+v, want a %s guest", installed, cfg.Install.GuestOS)
		}
		start.From = &installed
	}
	// guestOS is the start's, which a fresh VM learns from the first one.
	var guestOS machine.OS
	if start.From != nil {
		guestOS = start.From.GuestOS
	}
	of := func(from machine.Instance) machine.InstanceSpec { return machine.InstanceSpec{From: &from} }
	// suiteOwned are the VMs committed, which the suite removes, not the
	// subtest that made them.
	suiteOwned := map[string]bool{}
	create := func(t *testing.T, spec machine.InstanceSpec) machine.Instance {
		t.Helper()
		spec.Name = newName()
		if spec.CPUs == 0 {
			spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
		}
		inst, err := driver.Create(ctx, spec)
		if err != nil {
			t.Fatalf("create %s: %v", spec.Name, err)
		}
		// A step that fails before the VM is removed would leave, on a
		// cloud driver, a billed machine.
		t.Cleanup(func() {
			if !suiteOwned[inst.Name] {
				remove(t, driver, inst)
			}
		})
		if inst.Name != spec.Name || inst.ID == "" || inst.Pool == "" {
			t.Fatalf("created %+v for name %s", inst, spec.Name)
		}
		if spec.From != nil && inst.GuestOS != spec.From.GuestOS {
			t.Fatalf("created %+v from a %s guest", inst, spec.From.GuestOS)
		}
		if !caps.Commit && inst.From != "" {
			t.Fatalf("a driver that does not commit created %+v from %s", inst, inst.From)
		}
		if !caps.SupportsOS(inst.GuestOS) {
			t.Fatalf("created a %q guest, which the driver does not run", inst.GuestOS)
		}
		return inst
	}
	// reachable waits until a machine just booted or started answers: a
	// driver may return once its machine runs, its guest operations
	// ErrUnreachable until the guest answers (machine.UntilReachable).
	reachable := func(t *testing.T, m machine.Machine) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		err := machine.UntilReachable(waitCtx, func() error {
			_, err := m.Info(waitCtx)
			return err
		})
		if err != nil {
			t.Fatalf("the guest of a machine just started: %v", err)
		}
	}
	// staysRunning reads an instance a create or a start has just returned
	// running, a few times over a second: each read is running and
	// attaches. A provider still settling may answer a start running and
	// then starting again (Daytona, Dec 8, 2026), and the driver waits
	// that out, so a caller acting on the return is never refused.
	staysRunning := func(t *testing.T, inst machine.Instance, when string) {
		t.Helper()
		for i := range 5 {
			if i > 0 {
				time.Sleep(200 * time.Millisecond)
			}
			wantState(t, driver, inst, machine.StateRunning, when)
			if _, err := driver.Attach(ctx, inst); err != nil {
				t.Fatalf("attach to an instance %s, read %d: %v", when, i+1, err)
			}
		}
	}
	boot := func(t *testing.T, inst machine.Instance) machine.Machine {
		t.Helper()
		bootCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		m, err := driver.Boot(bootCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("boot %s: %v", inst.Name, err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		reachable(t, m)
		return m
	}
	// startNow starts a stopped instance and returns it once its guest
	// answers.
	startNow := func(t *testing.T, inst machine.Instance) machine.Machine {
		t.Helper()
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		m, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start %s: %v", inst.Name, err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		reachable(t, m)
		return m
	}
	shutdown := func(t *testing.T, m machine.Machine) {
		t.Helper()
		if err := m.Shutdown(ctx, false); err != nil {
			t.Fatalf("shutdown request: %v", err)
		}
		select {
		case <-m.Done():
			if err := m.Err(); err != nil {
				t.Fatalf("an orderly shutdown ended in error: %v", err)
			}
		case <-time.After(cfg.Timeout):
			t.Fatal("the guest did not power off after an orderly shutdown")
		}
	}
	// commit freezes a stopped VM, which stays under its name, with no
	// volume. The suite removes it once every subtest is done, since later
	// subtests create from it; a VM created from it is removed first.
	commit := func(t *testing.T, inst machine.Instance) machine.Instance {
		t.Helper()
		committed, err := driver.Commit(ctx, inst)
		if err != nil {
			t.Fatalf("commit %s: %v", inst.Name, err)
		}
		suiteOwned[inst.Name] = true
		suite.Cleanup(func() { remove(suite, driver, committed) })
		if committed.Name != inst.Name || committed.GuestOS != inst.GuestOS {
			t.Fatalf("committed %+v from %+v", committed, inst)
		}
		found, err := driver.Instance(ctx, inst.Name)
		if err != nil || found.ID != committed.ID {
			t.Fatalf("the committed VM %s: %+v, %v; committed %+v", inst.Name, found, err, committed)
		}
		return committed
	}
	marker := strings.TrimRight(cfg.ScratchDir, `/\`) + "/disco-vm-conformance"

	// Boot a VM of the start, write a marker, shut down, and commit. A
	// driver that does not commit refuses, running or stopped, and refuses a
	// copy, and the VM is as it was: still found, and booted again with the
	// marker.
	var committed machine.Instance
	wrote := false
	ran := t.Run("boot-write-commit", func(t *testing.T) {
		inst := create(t, start)
		if start.From == nil {
			guestOS = inst.GuestOS
		}
		m := boot(t, inst)
		info, err := m.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.OS != string(guestOS) {
			t.Fatalf("guest reports OS %q, want %q", info.OS, guestOS)
		}
		t.Run("copies", func(t *testing.T) { checkExecCopy(t, m, info, marker) })
		if err := m.CopyTo(ctx, marker, tarOf(t, "proof.txt", "committed")); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		checkExec(t, m, guestOS, marker)
		checkClose(t, m, guestOS)
		if !caps.Commit {
			if _, err := driver.Commit(ctx, inst); !errors.Is(err, machine.ErrUnsupported) {
				t.Fatalf("a driver that does not commit committed a running VM: %v, want ErrUnsupported", err)
			}
			if got := readMarker(t, m, marker+"/proof.txt"); got != "committed" {
				t.Fatalf("a refused commit left the running VM reading %q", got)
			}
		}
		shutdown(t, m)
		if caps.Commit {
			committed = commit(t, inst)
			wrote = true
			return
		}
		if _, err := driver.Commit(ctx, inst); !errors.Is(err, machine.ErrUnsupported) {
			t.Fatalf("a driver that does not commit committed a stopped VM: %v, want ErrUnsupported", err)
		}
		if found, err := driver.Instance(ctx, inst.Name); err != nil || found.ID != inst.ID {
			t.Fatalf("a refused commit: %s is %+v, %v; created %+v", inst.Name, found, err, inst)
		}
		copied := of(inst)
		copied.Name = fmt.Sprintf("conformance-%s-copied", run)
		if made, err := driver.Create(ctx, copied); !errors.Is(err, machine.ErrUnsupported) {
			if err == nil {
				remove(t, driver, made)
			}
			t.Fatalf("a driver that does not commit made a copy: %v, want ErrUnsupported", err)
		}
		if _, err := driver.Instance(ctx, copied.Name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a refused copy left %s: %v, want ErrNotFound", copied.Name, err)
		}
		m = boot(t, inst)
		if got := readMarker(t, m, marker+"/proof.txt"); got != "committed" {
			t.Fatalf("a VM whose commit was refused reads %q once booted again", got)
		}
		shutdown(t, m)
		wrote = true
	})
	if !wrote {
		if ran {
			t.Fatal("boot-write-commit did not run, and every later case needs it: name it in -run too")
		}
		t.FailNow()
	}
	// copied is a VM of the committed one, where the driver commits, and of
	// the start where it does not.
	copied := start
	if caps.Commit {
		copied = of(committed)
	}

	// A committed VM is listed, and its name is taken, as any VM's.
	t.Run("a-committed-vm-is-found-and-listed", func(t *testing.T) {
		if !caps.Commit {
			t.Skip("the driver does not commit")
		}
		list, err := driver.Instances(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(list, func(i machine.Instance) bool { return i.Name == committed.Name && i.ID == committed.ID }) {
			t.Fatalf("instances do not list the committed VM %s: %+v", committed.Name, list)
		}
		again := of(committed)
		again.Name = committed.Name
		if inst, err := driver.Create(ctx, again); !errors.Is(err, machine.ErrExists) {
			if err == nil {
				remove(t, driver, inst)
			}
			t.Fatalf("a VM named as the committed VM %s: %v, want ErrExists", committed.Name, err)
		}
		if _, err := driver.Attach(ctx, committed); !errors.Is(err, machine.ErrNotRunning) {
			t.Fatalf("attach to a committed VM: %v, want ErrNotRunning", err)
		}
		wantState(t, driver, committed, machine.StateStopped, "committed")
	})

	t.Run("an-instance-is-found-listed-and-its-name-taken", func(t *testing.T) {
		inst := create(t, start)
		got, err := driver.Instance(ctx, inst.Name)
		if err != nil || got.ID != inst.ID || got.Name != inst.Name || got.GuestOS != guestOS || (got.From != "" && (start.From == nil || got.From != start.From.Name)) {
			t.Fatalf("instance %s: %+v, %v; created %+v", inst.Name, got, err, inst)
		}
		list, err := driver.Instances(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(list, func(i machine.Instance) bool { return i.Name == inst.Name && i.ID == inst.ID }) {
			t.Fatalf("instances do not list %s: %+v", inst.Name, list)
		}
		again := start
		again.Name = inst.Name
		if _, err := driver.Create(ctx, again); !errors.Is(err, machine.ErrExists) {
			t.Fatalf("a second instance named %s: %v, want ErrExists", inst.Name, err)
		}
		if _, err := driver.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
			t.Fatalf("attach to a stopped instance: %v, want ErrNotRunning", err)
		}
		wantState(t, driver, inst, machine.StateStopped, "created")
		if err := driver.Destroy(ctx, inst); err != nil {
			t.Fatalf("destroy: %v", err)
		}
		if err := driver.Destroy(ctx, inst); err != nil {
			t.Fatalf("destroy again: %v", err)
		}
		if _, err := driver.Instance(ctx, inst.Name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a destroyed instance: %v, want ErrNotFound", err)
		}
	})

	// A fresh VM is made from the driver's base, and runs a guest OS it
	// lists; a driver with no base refuses it.
	t.Run("a-fresh-vm", func(t *testing.T) {
		spec := machine.InstanceSpec{Name: newName(), CPUs: cfg.CPUs, Memory: cfg.Memory}
		inst, err := driver.Create(ctx, spec)
		if errors.Is(err, machine.ErrUnsupported) {
			if !caps.Commit {
				t.Fatalf("a driver with no base does not report Commit, so makes no VM at all: %v", err)
			}
			t.Skipf("the driver has no base: %v", err)
		}
		if err != nil {
			t.Fatalf("create a fresh VM: %v", err)
		}
		t.Cleanup(func() { remove(t, driver, inst) })
		if inst.From != "" || !caps.SupportsOS(inst.GuestOS) {
			t.Fatalf("a fresh VM %+v", inst)
		}
		m := boot(t, inst)
		info, err := m.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.OS != string(inst.GuestOS) {
			t.Fatalf("a fresh VM reports OS %q, want %q", info.OS, inst.GuestOS)
		}
		shutdown(t, m)
	})

	// A VM created from the committed one sees the marker; one of the start
	// does not; both run at once. Where the driver does not commit, both
	// are of the start.
	t.Run("copies-are-isolated-and-concurrent", func(t *testing.T) {
		child := create(t, copied)
		sibling := create(t, start)
		limit := caps.MaxRunning[guestOS]
		childM := boot(t, child)
		if limit == 1 {
			shutdown(t, childM)
		}
		siblingM := boot(t, sibling)

		if limit != 1 && caps.Commit {
			if got := readMarker(t, childM, marker+"/proof.txt"); got != "committed" {
				t.Fatalf("a VM created from the committed one reads %q", got)
			}
		}
		if _, err := siblingM.CopyFrom(ctx, marker+"/proof.txt"); err == nil {
			t.Fatal("a VM of the start saw a write committed to another")
		}
	})

	// A driver that caps running guests of the OS (Capabilities.MaxRunning)
	// boots that many and refuses one more, by Boot and by Start, with
	// ErrCapacity, until one stops. The cap is the host's, so the suite
	// needs every other guest of the OS stopped.
	t.Run("max-running", func(t *testing.T) {
		limit := caps.MaxRunning[guestOS]
		if limit == 0 {
			t.Skipf("no cap on %s guests", guestOS)
		}
		var running []machine.Machine
		for range limit {
			running = append(running, boot(t, create(t, start)))
		}
		extra := create(t, start)
		if _, err := driver.Boot(ctx, extra, machine.BootOptions{}); !errors.Is(err, machine.ErrCapacity) {
			t.Fatalf("boot past a cap of %d %s guests: %v, want ErrCapacity", limit, guestOS, err)
		}
		if _, err := driver.Start(ctx, extra, machine.BootOptions{}); !errors.Is(err, machine.ErrCapacity) {
			t.Fatalf("start past a cap of %d %s guests: %v, want ErrCapacity", limit, guestOS, err)
		}
		shutdown(t, running[0])
		shutdown(t, boot(t, extra))
		for _, m := range running[1:] {
			shutdown(t, m)
		}
	})

	// A driver that caps the VMs its provider has (Capabilities.MaxMachines)
	// refuses a create past the cap with ErrCapacity, and a destroy makes
	// room. The provider may count VMs the suite does not see, so it creates
	// until refused, never more than the cap.
	t.Run("max-machines", func(t *testing.T) {
		limit := caps.MaxMachines[guestOS]
		switch {
		case limit == 0:
			t.Skipf("no cap on %s VMs", guestOS)
		case cfg.SkipMaxMachines != "":
			t.Skip(cfg.SkipMaxMachines)
		}
		// Each VM's cleanup is the subtest's own, not create's, since one
		// is refused.
		next := func() (machine.Instance, error) {
			spec := start
			spec.Name = newName()
			if spec.CPUs == 0 {
				spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
			}
			return driver.Create(ctx, spec)
		}
		var made []machine.Instance
		t.Cleanup(func() {
			for _, inst := range made {
				remove(t, driver, inst)
			}
		})
		for {
			inst, err := next()
			if errors.Is(err, machine.ErrCapacity) {
				break
			}
			if err != nil {
				t.Fatalf("create under a cap of %d %s VMs: %v", limit, guestOS, err)
			}
			made = append(made, inst)
			if len(made) > limit {
				t.Fatalf("created %d VMs past a cap of %d %s VMs", len(made), limit, guestOS)
			}
		}
		if len(made) == 0 {
			t.Fatalf("the provider is at its cap of %d %s VMs before the suite made one", limit, guestOS)
		}
		if err := driver.Destroy(ctx, made[0]); err != nil {
			t.Fatalf("destroy: %v", err)
		}
		made = made[1:]
		inst, err := next()
		if err != nil {
			t.Fatalf("create once a destroy made room: %v", err)
		}
		made = append(made, inst)
	})

	t.Run("kill", func(t *testing.T) {
		m := boot(t, create(t, start))
		if err := m.Kill(ctx); err != nil {
			t.Fatalf("kill: %v", err)
		}
		select {
		case <-m.Done():
		case <-time.After(time.Minute):
			t.Fatal("Done was not closed after Kill")
		}
	})

	// A driver that sizes a machine (Definition.Sizes) holds a running
	// instance to the size it was created with.
	t.Run("sized", func(t *testing.T) {
		switch {
		case !def.Sizes:
			t.Skip("the driver does not declare that it sizes a machine")
		case cfg.SkipSize != "":
			t.Skip(cfg.SkipSize)
		case cfg.Size == nil:
			t.Fatal("the driver declares that it sizes a machine, and no Config.Size reads the size back, nor Config.SkipSize says why")
		case cfg.CPUs == 0 || cfg.Memory == 0:
			t.Fatal("Config.Size is given, and Config.CPUs and Memory size nothing")
		}
		inst := create(t, start)
		m := boot(t, inst)
		cpus, memory, err := cfg.Size(ctx, inst)
		if err != nil {
			t.Fatalf("read the size of %s: %v", inst.Name, err)
		}
		if cpus != cfg.CPUs || memory != cfg.Memory {
			t.Fatalf("%s runs with %d CPUs and %d bytes of memory, created with %d and %d", inst.Name, cpus, memory, cfg.CPUs, cfg.Memory)
		}
		shutdown(t, m)
	})

	// An instance fenced to one other (InstanceSpec.Egress, ADR 26-12-17-180)
	// reaches that instance's service and nothing else. The target is in
	// another pool where the suite can make one there. The way back is the
	// fenced instance's own pool URL. A create fenced to an instance that does
	// not exist makes nothing; one the target's stop, and its removal, leave
	// reaching nothing; and one made again under the target's name is reached
	// at the next connection through a relay (Config.GuestAgent), and
	// otherwise from the fenced instance's next start. A driver that cannot
	// fence an instance to another refuses.
	t.Run("egress-to", func(t *testing.T) {
		named := func(e machine.EgressTo) machine.InstanceSpec {
			spec := copied
			spec.Name, spec.CPUs, spec.Memory, spec.Egress = newName(), cfg.CPUs, cfg.Memory, &e
			return spec
		}
		if !caps.EgressTo {
			target := create(t, start)
			refusedEgress(ctx, t, driver, named(machine.EgressTo{Instance: target.Name}), machine.ErrUnsupported, "an instance, on a driver that cannot")
			t.Skip("the driver fences no instance to another")
		}
		other := "conformance-" + run
		od, targetSpec := driver, start
		switch {
		case cfg.OnePool:
			refusedEgress(ctx, t, driver, named(machine.EgressTo{Pool: other, Instance: "target"}), machine.ErrUnauthorized, "another pool's instance, on a driver that reaches its own alone")
		case cfg.Pool == nil:
			t.Fatal("the driver fences an instance to another, and Config.Pool is nil")
		case start.From == nil:
			od = cfg.Pool(other)
		case cfg.From == "":
			// Another pool's VM is made from what that pool holds.
			od = cfg.Pool(other)
			installed, err := od.Install(ctx, cfg.Install, "installed")
			if err != nil {
				t.Fatalf("install in pool %s: %v", other, err)
			}
			t.Cleanup(func() { remove(t, od, installed) })
			targetSpec = of(installed)
		default:
			t.Logf("the target is in the driver's own pool: pool %s has no VM to make one from", other)
		}
		refusedEgress(ctx, t, driver, named(machine.EgressTo{Instance: "conformance-" + run + "-missing"}), machine.ErrNotFound, "an instance that does not exist")
		if !cfg.OnePool {
			refusedEgress(ctx, t, driver, named(machine.EgressTo{Pool: other, Instance: "missing"}), machine.ErrNotFound, "an instance another pool does not have")
		}

		run := func(t *testing.T, d machine.Driver, inst machine.Instance) machine.Machine {
			t.Helper()
			startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
			defer cancel()
			m, err := d.Start(startCtx, inst, machine.BootOptions{})
			if err != nil {
				t.Fatalf("start %s of pool %s: %v", inst.Name, inst.Pool, err)
			}
			t.Cleanup(func() { _ = m.Kill(context.Background()) })
			reachable(t, m)
			return m
		}
		serviceOf := func(d machine.Driver, inst machine.Instance) machine.Service {
			t.Helper()
			service, err := d.Service(ctx, inst)
			if err != nil || service.PoolURL == "" {
				t.Fatalf("the service of %s, for its pool URL: %s, %v", inst.Name, redactService(service), err)
			}
			return service
		}
		// makeServing makes and starts an instance of d's pool whose service answers
		// with what it returns, and returns the server's end.
		makeServing := func(d machine.Driver, spec machine.InstanceSpec) (machine.Instance, machine.Machine, string, func()) {
			t.Helper()
			spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
			if spec.Name == "" {
				spec.Name = newName()
			}
			inst, err := d.Create(ctx, spec)
			if err != nil {
				t.Fatalf("create %s: %v", spec.Name, err)
			}
			t.Cleanup(func() { remove(t, d, inst) })
			m := run(t, d, inst)
			answer := "answer-" + randomHex(8)
			return inst, m, answer, serve(ctx, t, cfg, d, inst, m, answer)
		}
		// asks is whether a guest can be asked what it reaches: a stand-in's
		// guest is this host's process, whose reach shows nothing but through
		// the driver's relay. outside is whether it can be asked for what
		// lies beyond its fence.
		asks := cfg.GuestAgent != "" || cfg.HostGuest == "" && cfg.SkipFenceProbe == ""
		outside := cfg.HostGuest == "" && cfg.SkipFenceProbe == "" && guestOS == machine.Linux
		serveOne := func(d machine.Driver, inst machine.Instance, m machine.Machine) (string, func()) {
			t.Helper()
			answer := "answer-" + randomHex(8)
			if !asks {
				return answer, func() {}
			}
			return answer, serve(ctx, t, cfg, d, inst, m, answer)
		}

		targetSpec.Name, targetSpec.CPUs, targetSpec.Memory = "target", cfg.CPUs, cfg.Memory
		if od == driver {
			targetSpec.Name = newName()
		}
		target, err := od.Create(ctx, targetSpec)
		if err != nil {
			t.Fatalf("create the target %s: %v", targetSpec.Name, err)
		}
		// Whichever instance has the target's name at the end.
		t.Cleanup(func() { remove(t, od, target) })
		egress := machine.EgressTo{Pool: target.Pool, Instance: target.Name}
		if caps.Keys.Mode == machine.KeysIssue && caps.Keys.Scope == machine.ScopePool && od != driver {
			key, err := driver.IssueKey(ctx, machine.IssueRequest{Name: other + "-egress", TTL: time.Hour})
			if err != nil {
				t.Fatalf("issue: %v", err)
			}
			t.Cleanup(func() { revoke(t, driver, key) })
			refusedEgress(ctx, t, cfg.Keyed(machine.StaticKey(key)), named(egress), machine.ErrUnauthorized, "another pool's instance, with a key issued for one pool")
		}
		tm := run(t, od, target)
		answer, stopServing := serveOne(od, target, tm)

		// Created running: the fence is there from the first boot.
		spec := named(egress)
		spec.Start = &machine.BootOptions{}
		createCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		inst, err := driver.Create(createCtx, spec)
		cancel()
		if err != nil {
			t.Fatalf("create an instance fenced to %s, started: %v", egress, err)
		}
		t.Cleanup(func() {
			if m, err := driver.Attach(context.Background(), inst); err == nil {
				_ = m.Kill(context.Background())
			}
			if !suiteOwned[inst.Name] {
				remove(t, driver, inst)
			}
		})
		fenced := func(when string) {
			t.Helper()
			got, err := driver.Instance(ctx, inst.Name)
			if err != nil || got.Egress == nil || *got.Egress != egress {
				t.Fatalf("an instance fenced to %s reports %+v %s: %v", egress, got.Egress, when, err)
			}
			list, err := driver.Instances(ctx)
			if err != nil {
				t.Fatalf("list %s: %v", when, err)
			}
			i := slices.IndexFunc(list, func(i machine.Instance) bool { return i.Name == inst.Name && i.ID == inst.ID })
			if i < 0 {
				t.Fatalf("instances do not list the fenced %s %s", inst.Name, when)
			}
			if list[i].Egress != nil {
				t.Fatalf("instances report %s fenced to %s %s, and a list reports no fence", inst.Name, list[i].Egress, when)
			}
		}
		fenced("once created")
		m, err := driver.Attach(ctx, inst)
		if err != nil {
			t.Fatalf("attach to an instance created started: %v", err)
		}
		reachable(t, m)
		// kept is written before a stop, and read after the next start.
		if err := m.CopyTo(ctx, marker, tarOf(t, "fenced.txt", "kept")); err != nil {
			t.Fatalf("write in the fenced guest: %v", err)
		}
		if !asks {
			t.Log("nothing is asked from inside the guest: ", cfg.HostGuest, cfg.SkipFenceProbe)
		} else {
			service := serviceOf(od, target)
			reaches(t, "the target", answer, func() string { return askServiceFenced(ctx, t, cfg, guestOS, m, service) })
			back, stopBack := serveOne(driver, inst, m)
			own := serviceOf(driver, inst)
			reaches(t, "the fenced instance, at its pool URL,", back, func() string {
				if cfg.GuestAgent != "" {
					// The relay's drivers give a socket of this host's, which
					// no guest opens.
					return getSocketURL(ctx, own.PoolURL)
				}
				return askService(ctx, t, cfg, guestOS, tm, own)
			})
			stopBack()
		}
		if cfg.GuestAgent != "" {
			for _, port := range []uint32{guest.AgentPort, guest.DisplayPort, guest.ServicePort} {
				if got := runAsk(ctx, t, m, askPort(cfg, guestOS, port)); strings.Contains(got, "HTTP/1.") {
					t.Fatalf("a fenced guest is answered at the host's port %d: %q", port, got)
				}
			}
		}
		if outside {
			// An open instance is the control, and one no fenced guest reaches.
			open, om, openAnswer, _ := makeServing(driver, start)
			control, err := fenceControl(ctx, t, om, cfg.Timeout)
			if err != nil {
				t.Errorf("what lies beyond the fence is not asked: %v", err)
			} else {
				holdsFence(ctx, t, m, control, egress, cfg.Timeout)
			}
			var out bytes.Buffer
			resolves := machine.ExecRequest{Argv: []string{"bash", "-c", resolveScript}}
			// The open guest finds one, or the fenced one's silence shows less.
			if code, err := machine.Run(ctx, om, resolves, nil, &out, &out); err != nil || code != 1 || !strings.Contains(out.String(), "answered over udp") {
				t.Logf("an open guest finds no resolver over UDP either: exit %d, %v\n%s", code, err, out.String())
			}
			out.Reset()
			if code, err := machine.Run(ctx, m, resolves, nil, &out, &out); err != nil || code != 0 {
				t.Fatalf("a guest fenced to %s finds a resolver: exit %d, %v\n%s", egress, code, err, out.String())
			}
			if cfg.GuestAgent == "" {
				// A pool URL is an address a guest may try. No instance is
				// reached at its own but the target: not an open one of either
				// pool, nor another fenced to the same target.
				type bystander struct {
					what    string
					service machine.Service
					answer  string
				}
				near, _, nearAnswer, _ := makeServing(od, func() machine.InstanceSpec { s := targetSpec; s.Name = ""; return s }())
				sibling, _, siblingAnswer, _ := makeServing(driver, func() machine.InstanceSpec { s := copied; s.Egress = &egress; return s }())
				for _, b := range []bystander{
					{"an open instance of its pool", serviceOf(driver, open), openAnswer},
					{"an open instance of the target's pool", serviceOf(od, near), nearAnswer},
					{"another instance fenced to the same target", serviceOf(driver, sibling), siblingAnswer},
				} {
					// Its service answers its own guest's port, or this shows
					// nothing.
					asked := false
					for deadline := time.Now().Add(30 * time.Second); !asked && time.Now().Before(deadline); time.Sleep(time.Second) {
						asked = strings.Contains(askService(ctx, t, cfg, guestOS, om, b.service), b.answer) ||
							strings.Contains(askService(ctx, t, cfg, guestOS, tm, b.service), b.answer)
					}
					if !asked {
						t.Logf("no other guest reaches %s either, so a fenced one's silence shows less", b.what)
					}
					for range 3 {
						if got := askServiceFenced(ctx, t, cfg, guestOS, m, b.service); strings.Contains(got, b.answer) {
							t.Fatalf("a guest fenced to %s reached %s", egress, b.what)
						}
					}
					if cfg.FencedAddress != "" {
						if got := askFronted(ctx, t, cfg, m, serviceOf(od, target), b.service); strings.Contains(got, b.answer) {
							t.Fatalf("a guest fenced to %s reached %s by naming it in a Host header", egress, b.what)
						}
					}
				}
			}
		}

		// A target stopped, and one removed, is reached by nothing.
		silent := func(when, answer string, service machine.Service) {
			t.Helper()
			if !asks {
				return
			}
			if got := askServiceFenced(ctx, t, cfg, guestOS, m, service); strings.Contains(got, answer) {
				t.Fatalf("a target %s still answers: %q", when, got)
			}
		}
		var before machine.Service
		if asks {
			before = serviceOf(od, target)
		}
		shutdown(t, tm)
		stopServing()
		silent("stopped", answer, before)
		// A request to a stopped target may have started it (archil), and with
		// no server there Archil starts it again after every stop, until its
		// port tokens are revoked. Destroy revokes them, and Kill does not, so
		// it is destroyed as it is.
		if err := od.Destroy(ctx, target); err != nil {
			t.Fatalf("remove the target: %v", err)
		}
		silent("removed", answer, before)
		fenced("once its target is gone")

		// One made again under its name.
		again, err := od.Create(ctx, targetSpec)
		if err != nil {
			t.Fatalf("make the target again: %v", err)
		}
		target = again
		tm = run(t, od, target)
		answer, _ = serveOne(od, target, tm)
		if cfg.GuestAgent != "" {
			reaches(t, "a target made again", answer, func() string { return askServiceFenced(ctx, t, cfg, guestOS, m, machine.Service{}) })
		} else if asks {
			silent("made again, before the fenced instance starts again,", answer, serviceOf(od, target))
		}
		shutdown(t, m)
		fenced("once it stops")
		m = run(t, driver, inst)
		fenced("once started again")
		if got := readMarker(t, m, marker+"/fenced.txt"); got != "kept" {
			t.Fatalf("a fenced instance reads %q after a stop and a start", got)
		}
		if asks {
			service := serviceOf(od, target)
			reaches(t, "a target made again, once the fenced instance started again,", answer, func() string { return askServiceFenced(ctx, t, cfg, guestOS, m, service) })
		}
		shutdown(t, m)

		// The fence is the spec's, never a committed VM's.
		if caps.Commit {
			from := commit(t, inst)
			if made := create(t, of(from)); made.Egress != nil {
				t.Fatalf("a VM made from a fenced one's commit is fenced to %s", made.Egress)
			}
		}
	})

	// A driver whose URLs answer only a credential it mints gives one with
	// every Service, new at each call and finite, or, where it reports the
	// credential Shared, the service's own, the same at each call, with no
	// ID and no expiry (ADR 26-12-08-916); each URL refuses a request
	// with none, or a wrong one, before the guest answers, and passes one
	// with it; a request with none leaves a stopped instance stopped; and a
	// commit and a destroy leave the provider honoring none of its
	// credentials (ADR 26-11-17-311 §§3-5), but for a shared one, which
	// after a commit reaches only the stopped committed VM and does not
	// start it (26-12-08-916 §5). Any other driver gives none.
	t.Run("credentialed-url", func(t *testing.T) {
		if caps.URLs.Shared && !caps.URLs.Credential {
			t.Fatal("a driver reports its URLs' credential shared, and its URLs need none")
		}
		if caps.URLs.Cookie && !caps.URLs.Credential {
			t.Fatal("a driver reports its URLs' credential earns a cookie, and its URLs need none")
		}
		if !caps.URLs.Credential {
			// start-attach-and-stop checks it gives none.
			if err := driver.RevokeCredential(ctx, "none"); !errors.Is(err, machine.ErrUnsupported) {
				t.Fatalf("revoke a credential on a driver that mints none: %v, want ErrUnsupported", err)
			}
			t.Skip("the driver's URLs need no credential")
		}
		inst := create(t, copied)
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		m, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		reachable(t, m)
		service, err := driver.Service(ctx, inst)
		if err != nil {
			t.Fatalf("service of a running instance: %v", err)
		}
		cred := service.Credential
		var urls []string
		for _, u := range []string{service.IngressURL, service.PoolURL} {
			if u != "" && !slices.Contains(urls, u) {
				urls = append(urls, u)
			}
		}
		switch {
		case cred == nil:
			t.Fatal("a driver whose URLs need a credential gave none")
		case cred.Check(urls...) != nil:
			t.Fatalf("a driver whose URLs need a credential gave one a request can't carry: %v", cred.Check(urls...))
		case caps.URLs.Shared && (!cred.Expires.IsZero() || cred.ID != ""):
			t.Fatalf("a shared credential that expires %s, with ID %q: want neither", cred.Expires, cred.ID)
		case !caps.URLs.Shared && (!cred.Expires.After(time.Now()) || cred.Expires.After(time.Now().AddDate(1, 0, 1))):
			t.Fatalf("a credential that expires %s: want a finite life from now", cred.Expires)
		}
		again, err := driver.Service(ctx, inst)
		switch {
		case err != nil || again.Credential == nil:
			t.Fatalf("a second Service gave no credential (error: %v)", err)
		case caps.URLs.Shared && *again.Credential != *cred:
			t.Fatal("a second Service gave a shared credential other than the first's")
		case !caps.URLs.Shared && again.Credential.Token == cred.Token:
			t.Fatal("a second Service gave no credential of its own")
		}
		// The credential carries a handle that revokes it alone, and
		// revoking it twice is not an error (ADR 26-12-08-286). A provider
		// that revokes no single credential (Daytona) gives none an ID, and
		// its RevokeCredential is ErrUnsupported: the credential only
		// expires. Credentials either all carry an ID or none do.
		reach := !cfg.UnreachedIngress
		switch {
		case (cred.ID == "") != (again.Credential.ID == ""):
			t.Fatalf("one credential has an ID and one has none (%q, %q)", cred.ID, again.Credential.ID)
		case cred.ID == "":
			if err := driver.RevokeCredential(ctx, "none"); !errors.Is(err, machine.ErrUnsupported) {
				t.Fatalf("revoke on a driver whose credentials carry no ID: %v, want ErrUnsupported", err)
			}
		case again.Credential.ID == cred.ID:
			t.Fatalf("two credentials share the ID %q", cred.ID)
		default:
			for i := range 2 {
				if err := driver.RevokeCredential(ctx, again.Credential.ID); err != nil {
					t.Fatalf("revoke a credential by its ID (call %d of 2, which must agree): %v", i+1, err)
				}
			}
			if reach {
				for _, u := range urls {
					refused(ctx, t, cfg, again.Credential.InURL(), "with a credential revoked by its ID", u, again.Credential)
				}
			}
		}
		if reach {
			for _, u := range urls {
				if cred.InURL() {
					// The token is the URL's: a request with a wrong one
					// is refused, and so is the URL with it removed.
					refused(ctx, t, cfg, true, "with a wrong token in it", withToken(u, cred.Token, wrongToken(cred.Token)), nil)
					refused(ctx, t, cfg.removed(), true, "with its token removed", withToken(u, cred.Token, ""), nil)
				} else {
					for _, c := range []*machine.Credential{nil, {Header: cred.Header, Token: "not-" + cred.Token}} {
						refused(ctx, t, cfg, false, fmt.Sprintf("with credential %v", c != nil), u, c)
					}
				}
				if code, err := urlStatus(ctx, cfg.URLClient, u, cred); err != nil || code == http.StatusUnauthorized || cred.InURL() && (code == http.StatusForbidden || code == cfg.URLRefusalStatus) {
					// err names the URL, which holds the token where it is
					// the URL's.
					t.Fatalf("GET %s with its credential: %d (failed to connect: %v)", redactURL(u, cred), code, err != nil)
				}
				// A driver reports Cookie exactly where its edge trades the
				// token in the URL for a cookie by a redirect, which a
				// client must then follow (ADR 26-12-08-916 §9).
				if caps.URLs.Cookie && !cred.InURL() {
					t.Fatal("a driver reports its URLs' credential earns a cookie, and its credential is a header, not in the URL")
				}
				if cred.InURL() {
					trades, err := cookieRedirect(ctx, cfg.URLClient, u, cred.Token)
					switch {
					case err != nil:
						t.Fatalf("GET %s with its credential, following no redirect: failed (%v)", redactURL(u, cred), errors.Is(err, context.Canceled))
					case trades != caps.URLs.Cookie:
						t.Fatalf("a driver reporting Cookie %t whose edge trades the URL's token for a cookie by a redirect: %t", caps.URLs.Cookie, trades)
					}
				}
			}
		}
		shutdown(t, m)
		stopped := func(when string) {
			t.Helper()
			if _, err := driver.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
				t.Fatalf("an instance %s attaches: %v, want ErrNotRunning", when, err)
			}
		}
		stopped("once it stopped")
		if reach {
			for _, u := range urls {
				if cred.InURL() {
					refused(ctx, t, cfg, true, "of a stopped instance, with a wrong token in it", withToken(u, cred.Token, wrongToken(cred.Token)), nil)
				} else {
					refused(ctx, t, cfg, false, "of a stopped instance with no credential", u, nil)
				}
			}
			time.Sleep(5 * time.Second)
			stopped("asked for with no credential")
		}
		// fresh fails t unless a copy of the committed VM answers a shared
		// credential of its own: the token a holder of inst's URL has opens
		// no copy (ADR 26-11-17-311 §4's fork answering none of its
		// source's, held for a shared credential by 26-12-08-916 §8). The
		// copy is started and asked, as a driver may give a stopped VM no
		// URL (boat), and none may then answer ErrNotRunning. The committed
		// VM itself is never started (Commit's contract).
		fresh := func(t *testing.T, committed machine.Instance, cred *machine.Credential) {
			t.Helper()
			copied := create(t, of(committed))
			startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
			defer cancel()
			m, err := driver.Start(startCtx, copied, machine.BootOptions{})
			if err != nil {
				t.Fatalf("start a copy of the committed VM: %v", err)
			}
			reachable(t, m)
			s, err := driver.Service(ctx, copied)
			switch {
			case err != nil || s.Credential == nil:
				t.Fatalf("service of a copy of the committed VM: %v (a credential given: %v)", err, s.Credential != nil)
			case s.Credential.Token == cred.Token:
				t.Fatal("a copy of the committed VM answers the token of the VM it was made from")
			}
			if !cfg.UnreachedIngress && s.Credential.InURL() && cred.InURL() {
				for _, u := range []string{s.IngressURL, s.PoolURL} {
					if u != "" {
						refused(ctx, t, cfg, true, "of a copy of the committed VM, with its source's token in it", withToken(u, s.Credential.Token, cred.Token), nil)
					}
				}
			}
			if err := m.Kill(ctx); err != nil {
				t.Fatalf("kill a copy of the committed VM: %v", err)
			}
			if err := driver.Destroy(ctx, copied); err != nil {
				t.Fatalf("destroy a copy of the committed VM: %v", err)
			}
		}
		none := func(when string) {
			t.Helper()
			if cfg.Credentials == nil {
				return
			}
			left, err := cfg.Credentials(ctx, inst)
			if err != nil || len(left) > 0 {
				t.Fatalf("%s, the provider honors credentials %v: %v", when, left, err)
			}
		}
		if caps.Commit {
			committed, err := driver.Commit(ctx, inst)
			if err != nil {
				t.Fatalf("commit %s: %v", inst.Name, err)
			}
			none("once it is committed")
			if reach {
				// A shared credential outlives a commit that keeps its
				// machine (boat, ADR 26-12-08-916 §5): its URL may still be
				// answered by the provider's edge, never 2xx, as no service
				// runs behind it, and it reaches only the stopped committed
				// VM, which it must not start. Any other credential is
				// refused.
				for _, u := range urls {
					if caps.URLs.Shared {
						// No service answers it: nothing runs behind it.
						if code, err := urlStatus(ctx, cfg.URLClient, u, cred); err == nil && code >= 200 && code < 300 {
							t.Fatalf("GET %s of a committed VM with its shared credential from before: %d, want no service's answer", redactURL(u, cred), code)
						}
						continue
					}
					refused(ctx, t, cfg, cred.InURL(), "of a committed VM with a credential from before", u, cred)
				}
				time.Sleep(5 * time.Second)
				stopped("once committed and asked for with an old credential")
			}
			if caps.URLs.Shared {
				fresh(t, committed, cred)
			}
			inst = committed
		}
		if err := driver.Destroy(ctx, inst); err != nil {
			t.Fatalf("destroy %s: %v", inst.Name, err)
		}
		none("once it is destroyed")
	})

	// A bare instance is made where the driver strips one or gives none
	// anything, and reported bare; a driver that cannot refuses it.
	t.Run("bare", func(t *testing.T) {
		spec := copied
		spec.Bare = true
		if !caps.Bare.Strips() {
			spec.Name, spec.CPUs, spec.Memory = newName(), cfg.CPUs, cfg.Memory
			if inst, err := driver.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
				if err == nil {
					remove(t, driver, inst)
				}
				t.Fatalf("a driver whose machines are never bare made a bare one: %v, want ErrUnsupported", err)
			}
		} else {
			inst := create(t, spec)
			if got, err := driver.Instance(ctx, inst.Name); err != nil || !got.Bare {
				t.Fatalf("an instance made bare reports %+v: %v", got, err)
			}
		}
	})

	// A guest port is dialed through a machine another call attached to: the
	// agent's, where an HTTP request for its health is answered. Any port but
	// the agent's and the service's is refused (ADR 26-11-03-247). A driver
	// that reaches no guest port refuses the dial.
	t.Run("a-guest-port", func(t *testing.T) {
		inst := create(t, start)
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		started, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = started.Kill(context.Background()) })
		reachable(t, started)
		m, err := driver.Attach(ctx, inst)
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		dialCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		conn, err := m.Dial(dialCtx, guest.AgentPort)
		if !caps.Ports {
			if !errors.Is(err, machine.ErrUnsupported) {
				t.Fatalf("a driver that reaches no guest port dialed one: %v, want ErrUnsupported", err)
			}
			t.Skip("the driver reaches no guest port")
		}
		if err != nil {
			t.Fatalf("dial the agent's port: %v", err)
		}
		defer conn.Close()
		if other, err := m.Dial(dialCtx, guest.DisplayPort); !errors.Is(err, machine.ErrUnsupported) {
			if err == nil {
				_ = other.Close()
			}
			t.Fatalf("dial guest port %d, neither the agent's nor the service's: %v, want ErrUnsupported", guest.DisplayPort, err)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Minute))
		if _, err := io.WriteString(conn, "GET /v1/health HTTP/1.0\r\nHost: guest\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(conn)
		if !strings.HasPrefix(string(answer), "HTTP/1.0 200") && !strings.HasPrefix(string(answer), "HTTP/1.1 200") {
			t.Fatalf("the agent's port answered %q", answer)
		}
	})

	// A started machine outlives the call that started it: another call
	// attaches to it, its service has an ingress URL this process connects
	// to where the driver gives one, and a pool URL that is an HTTP URL or
	// the ingress one where it has any (ADR 26-11-14-610), its report's
	// components are valid, and a guest that powers itself
	// off while nothing watches is found stopped.
	t.Run("start-attach-and-stop", func(t *testing.T) {
		inst := create(t, start)
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		started, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = started.Kill(context.Background()) })
		staysRunning(t, inst, "started")
		reachable(t, started)
		m, err := driver.Attach(ctx, inst)
		if err != nil {
			t.Fatalf("attach to a running instance: %v", err)
		}
		if info, err := m.Info(ctx); err != nil || info.OS != string(guestOS) {
			t.Fatalf("info through an attached machine: %+v, %v", info, err)
		}
		if listen, err := driver.Listen(ctx, inst); err != nil || listen == "" {
			t.Fatalf("where a running instance's service listens: %q, %v", listen, err)
		}
		service, err := driver.Service(ctx, inst)
		if err != nil {
			t.Fatalf("service of a running instance: %s, %v", redactService(service), err)
		}
		checkServiceURLs(ctx, t, caps.URLs, service, !cfg.UnreachedIngress && !caps.URLs.Credential)
		// Every driver reports a running instance (ADR 26-12-10-732): each
		// component of a kind the seam names or the driver's own, with a
		// health; a guest-init one, where it has one, working and read.
		report, err := driver.Report(ctx, inst)
		if err != nil {
			t.Fatalf("report of a running instance: %v", err)
		}
		checkReport(t, driver.Name(), report, "a running instance")
		for _, c := range report.Components {
			if c.Kind != machine.ComponentGuestInit {
				continue
			}
			if c.Health != machine.HealthOK && c.Health != machine.HealthDegraded {
				t.Fatalf("the guest init of a running instance, %s: %s, %s", c.Name, c.Health, c.Summary)
			}
			for _, d := range c.Details {
				if d.Error != "" {
					t.Fatalf("the guest init of a running instance, %s: %s from %s: %s: %s", c.Name, d.Name, d.Source, d.Error, d.Text)
				}
			}
		}
		if err := m.Shutdown(ctx, false); err != nil {
			t.Fatalf("shutdown request: %v", err)
		}
		deadline := time.Now().Add(cfg.Timeout)
		for {
			_, err := driver.Attach(ctx, inst)
			if errors.Is(err, machine.ErrNotRunning) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("a guest that powered itself off still attaches: %v", err)
			}
			time.Sleep(time.Second)
		}
		wantState(t, driver, inst, machine.StateStopped, "shut down")
		// A stopped instance's guest init runs nowhere to be reported.
		report, err = driver.Report(ctx, inst)
		if err != nil {
			t.Fatalf("report of a stopped instance: %v", err)
		}
		checkReport(t, driver.Name(), report, "a stopped instance")
		for _, c := range report.Components {
			if c.Kind == machine.ComponentGuestInit {
				t.Fatalf("report of a stopped instance: a guest init, %+v", c)
			}
		}
	})

	// A start right after a stop is a new boot: nothing that ran before the
	// stop runs after it, and its kernel is another boot's. A provider may
	// answer the stop before the guest is down, and take the start as calling
	// the stop off. A driver that runs the guest's init
	// itself and ends it at a stop (daytona, archil) leaves no process either
	// way, and only the boot ID tells.
	t.Run("a-quick-restart-is-a-new-boot", func(t *testing.T) {
		if guestOS == machine.Windows {
			t.Skip("looks for the process through /proc or ps, which a Windows guest has neither of")
		}
		if cfg.HostGuest != "" {
			t.Skip(cfg.HostGuest)
		}
		if cfg.StopKeepsGuest != "" {
			t.Skip(cfg.StopKeepsGuest)
		}
		inst := create(t, start)
		m := startNow(t, inst)
		mark := startMarked(t, m)
		before := bootID(t, m)
		shutdown(t, m)
		m = startNow(t, inst)
		if markedRuns(t, m, mark) {
			t.Fatal("a process from before the stop still runs after the start: the guest never went down")
		}
		switch after := bootID(t, m); {
		case before == "":
			t.Log("the guest has no /proc/sys/kernel/random/boot_id to compare")
		case cfg.SharedKernel != "":
			t.Logf("the guest's boot ID is not compared: %s", cfg.SharedKernel)
		case after == before:
			t.Fatalf("the boot ID is %s before the stop and after the start: the guest's kernel never went down", before)
		}
	})

	// A guest that powers itself off, asked by nobody outside it, is found
	// stopped, and starts again.
	t.Run("a-guest-powers-itself-off", func(t *testing.T) {
		switch {
		case cfg.HostGuest != "" && len(cfg.PowerOff) > 0:
			t.Fatalf("Config.PowerOff with Config.HostGuest (%s) would power off this host", cfg.HostGuest)
		case cfg.HostGuest != "":
			t.Skip(cfg.HostGuest)
		case len(cfg.PowerOff) > 0:
		case cfg.SkipPowerOff != "":
			t.Skip(cfg.SkipPowerOff)
		default:
			t.Fatal("no Config.PowerOff powers the guest off from inside it, nor Config.SkipPowerOff says why")
		}
		inst := create(t, start)
		m := startNow(t, inst)
		// The guest may go down before the command is answered, so neither
		// its exit code nor its error says anything.
		offCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := machine.Run(offCtx, m, machine.ExecRequest{Argv: cfg.PowerOff}, nil, io.Discard, io.Discard)
		cancel()
		t.Logf("%s: %v", cfg.PowerOff, err)
		deadline := time.Now().Add(cfg.Timeout)
		for {
			state, err := driver.State(ctx, inst)
			if err == nil && state == machine.StateStopped {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("a guest that powered itself off reads %q, %v; want %q", state, err, machine.StateStopped)
			}
			time.Sleep(time.Second)
		}
		m = startNow(t, inst)
		if out := guestOutput(t, m, []string{"/bin/sh", "-c", "echo back"}); out != "back" {
			t.Fatalf("a command after the guest powered itself off and was started printed %q", out)
		}
		shutdown(t, m)
	})

	// A create asked to start returns its VM running (ADR 26-11-23-458 §6):
	// attached, its guest running a command once reachable, stopped in
	// order, and then stopped; fresh, where the driver has a base, and a
	// copy of the committed VM, carrying its write, where it commits.
	t.Run("created-started", func(t *testing.T) {
		specs := map[string]machine.InstanceSpec{"fresh": {}}
		if caps.Commit {
			specs["copied"] = of(committed)
		}
		for which, spec := range specs {
			t.Run(which, func(t *testing.T) {
				spec.Name = newName()
				spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
				spec.Start = &machine.BootOptions{}
				createCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
				defer cancel()
				inst, err := driver.Create(createCtx, spec)
				if which == "fresh" && errors.Is(err, machine.ErrUnsupported) {
					t.Skipf("the driver has no base: %v", err)
				}
				if err != nil {
					t.Fatalf("create %s started: %v", spec.Name, err)
				}
				t.Cleanup(func() {
					if m, err := driver.Attach(context.Background(), inst); err == nil {
						_ = m.Kill(context.Background())
					}
					remove(t, driver, inst)
				})
				staysRunning(t, inst, "created started")
				m, err := driver.Attach(ctx, inst)
				if err != nil {
					t.Fatalf("attach to a VM created started: %v", err)
				}
				reachable(t, m)
				argv := []string{"/bin/sh", "-c", "echo started"}
				if inst.GuestOS == machine.Windows {
					argv = []string{"cmd", "/c", "echo started"}
				}
				if out := guestOutput(t, m, argv); out != "started" {
					t.Fatalf("a command in a VM created started printed %q", out)
				}
				if which == "copied" {
					checkExec(t, m, inst.GuestOS, marker)
				}
				shutdown(t, m)
				wantState(t, driver, inst, machine.StateStopped, "created started, then shut down")
			})
		}
	})

	// A create asked to start whose options its start refuses, a window on
	// a driver with no display, is refused, and makes nothing.
	t.Run("created-started-refused", func(t *testing.T) {
		if caps.Display {
			t.Skip("the driver shows a display")
		}
		spec := start
		spec.Name = newName()
		spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
		spec.Start = &machine.BootOptions{GUI: true}
		if inst, err := driver.Create(ctx, spec); !errors.Is(err, machine.ErrUnsupported) {
			if err == nil {
				remove(t, driver, inst)
			}
			t.Fatalf("a create started with a window on a driver with no display: %v, want ErrUnsupported", err)
		}
		if _, err := driver.Instance(ctx, spec.Name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a refused create left %s: %v, want ErrNotFound", spec.Name, err)
		}
	})

	// An instance its provider paused reads as paused, however often it is
	// read, attaches to nothing and boots nothing (ErrPaused), and Start
	// alone resumes it, its guest answering; paused again, Destroy removes
	// it (discobox-ai/vm ADR 26-11-21-438 §§3, 5, 6).
	t.Run("paused-read-and-resumed", func(t *testing.T) {
		if cfg.Pause == nil {
			t.Skip("the driver cannot be made to pause an instance")
		}
		inst := create(t, start)
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		started, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = started.Kill(context.Background()) })
		reachable(t, started)
		if err := cfg.Pause(ctx, inst); err != nil {
			t.Fatalf("pause: %v", err)
		}
		wantState(t, driver, inst, machine.StatePaused, "paused")
		wantState(t, driver, inst, machine.StatePaused, "paused, read again")
		if _, err := driver.Attach(ctx, inst); !errors.Is(err, machine.ErrPaused) || errors.Is(err, machine.ErrNotRunning) {
			t.Fatalf("attach to a paused instance: %v, want ErrPaused, not ErrNotRunning", err)
		}
		if m, err := driver.Boot(startCtx, inst, machine.BootOptions{}); !errors.Is(err, machine.ErrPaused) {
			if err == nil {
				_ = m.Kill(context.Background())
			}
			t.Fatalf("boot a paused instance: %v, want ErrPaused", err)
		}
		wantState(t, driver, inst, machine.StatePaused, "refused an attach and a boot")
		resumed, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start a paused instance: %v", err)
		}
		staysRunning(t, inst, "resumed")
		reachable(t, resumed)
		if info, err := resumed.Info(ctx); err != nil || info.OS != string(guestOS) {
			t.Fatalf("info of a resumed instance: %+v, %v", info, err)
		}

		if err := cfg.Pause(ctx, inst); err != nil {
			t.Fatalf("pause again: %v", err)
		}
		wantState(t, driver, inst, machine.StatePaused, "paused again")
		if err := driver.Destroy(ctx, inst); err != nil {
			t.Fatalf("destroy a paused instance: %v", err)
		}
		if _, err := driver.Instance(ctx, inst.Name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a paused instance destroyed: %v, want ErrNotFound", err)
		}
	})

	// A driver that reports Capabilities.Pause pauses a running machine
	// whole when asked: it reads paused, attaches to nothing, and a second
	// pause does nothing. Held paused, then resumed by Start, its processes
	// run on under the same PIDs and its clock is the host's. A paused
	// machine holds its slot under MaxRunning, is stopped by resuming it and
	// shutting it down, and is removed by Destroy (discobox-ai/vm ADR
	// 26-11-21-438 §8).
	t.Run("pause-and-resume", func(t *testing.T) {
		if !caps.Pause {
			t.Skip("the driver does not pause a machine")
		}
		inst := create(t, start)
		// Each start has a timeout of its own, since the hold outlasts one.
		startOf := func() (machine.Machine, error) {
			startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
			defer cancel()
			return driver.Start(startCtx, inst, machine.BootOptions{})
		}
		m, err := startOf()
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		reachable(t, m)
		pid := startSleeper(t, m, guestOS)
		if err := m.Pause(ctx); err != nil {
			t.Fatalf("pause: %v", err)
		}
		wantState(t, driver, inst, machine.StatePaused, "paused")
		if _, err := driver.Attach(ctx, inst); !errors.Is(err, machine.ErrPaused) {
			t.Fatalf("attach to a paused instance: %v, want ErrPaused", err)
		}
		if err := m.Pause(ctx); err != nil {
			t.Fatalf("pause a paused instance: %v, want nil", err)
		}
		select {
		case <-m.Done():
			t.Fatalf("a paused machine reads as stopped: %v", m.Err())
		case <-time.After(cfg.PauseHold):
		}
		wantState(t, driver, inst, machine.StatePaused, "held paused")
		resumed, err := startOf()
		if err != nil {
			t.Fatalf("start a paused instance: %v", err)
		}
		staysRunning(t, inst, "resumed")
		reachable(t, resumed)
		if !sleeperRuns(t, resumed, guestOS, pid) {
			t.Fatalf("process %s did not survive a pause and a resume", pid)
		}
		checkClock(t, resumed, guestOS)
		stopSleeper(t, resumed, guestOS, pid)

		// Stopped while paused, as the engine stops one: resumed, then shut
		// down in order. It boots again.
		if err := resumed.Pause(ctx); err != nil {
			t.Fatalf("pause again: %v", err)
		}
		wantState(t, driver, inst, machine.StatePaused, "paused again")
		toStop, err := startOf()
		if err != nil {
			t.Fatalf("resume to stop: %v", err)
		}
		reachable(t, toStop)
		shutdown(t, toStop)
		wantState(t, driver, inst, machine.StateStopped, "paused, then stopped")
		again, err := startOf()
		if err != nil {
			t.Fatalf("start an instance stopped while paused: %v", err)
		}
		t.Cleanup(func() { _ = again.Kill(context.Background()) })
		reachable(t, again)

		// Paused, it is destroyed whole.
		if err := again.Pause(ctx); err != nil {
			t.Fatalf("pause to destroy: %v", err)
		}
		if err := driver.Destroy(ctx, inst); err != nil {
			t.Fatalf("destroy a paused instance: %v", err)
		}
		if _, err := driver.Instance(ctx, inst.Name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a paused instance destroyed: %v, want ErrNotFound", err)
		}
	})

	// A paused machine keeps its memory on its host, so it holds its slot
	// under MaxRunning.
	t.Run("a-paused-machine-holds-its-slot", func(t *testing.T) {
		limit := caps.MaxRunning[guestOS]
		switch {
		case !caps.Pause:
			t.Skip("the driver does not pause a machine")
		case limit == 0:
			t.Skipf("no cap on %s guests", guestOS)
		}
		var running []machine.Machine
		for range limit {
			running = append(running, boot(t, create(t, start)))
		}
		if err := running[0].Pause(ctx); err != nil {
			t.Fatalf("pause: %v", err)
		}
		extra := create(t, start)
		if m, err := driver.Start(ctx, extra, machine.BootOptions{}); !errors.Is(err, machine.ErrCapacity) {
			if err == nil {
				_ = m.Kill(context.Background())
			}
			t.Fatalf("start past a cap of %d %s guests, one paused: %v, want ErrCapacity", limit, guestOS, err)
		}
	})

	// A driver that does not report Capabilities.Pause refuses a pause, and
	// its machine runs on.
	t.Run("pause-refused", func(t *testing.T) {
		if caps.Pause {
			t.Skip("the driver pauses a machine")
		}
		inst := create(t, start)
		m := boot(t, inst)
		if err := m.Pause(ctx); !errors.Is(err, machine.ErrUnsupported) {
			t.Fatalf("pause on a driver without Capabilities.Pause: %v, want ErrUnsupported", err)
		}
		reachable(t, m)
		if _, err := m.Info(ctx); err != nil {
			t.Fatalf("a machine refused a pause: %v, want it running", err)
		}
	})

	// A strict URL request is met or refused: a URL the driver never gives
	// asked on, or always gives asked off, is refused, and an ingress URL
	// it gives when asked, asked off, is not there.
	t.Run("url-requests", func(t *testing.T) {
		for _, scope := range machine.URLScopes {
			reach := caps.URLs.Of(scope)
			for _, mode := range []machine.URLMode{machine.URLOn, machine.URLOff} {
				if (mode == machine.URLOn && reach != machine.URLNever) || (mode == machine.URLOff && reach != machine.URLAlways) {
					continue
				}
				spec := start
				spec.Name, spec.CPUs, spec.Memory = newName(), cfg.CPUs, cfg.Memory
				req := machine.URLRequest{Mode: mode, Strict: true}
				if scope == machine.URLPool {
					spec.URLs.Pool = req
				} else {
					spec.URLs.Ingress = req
				}
				inst, err := driver.Create(ctx, spec)
				if err == nil {
					remove(t, driver, inst)
				}
				if !errors.Is(err, machine.ErrUnsupported) {
					t.Fatalf("a strict %s URL %s on a driver whose reach is %q: %v, want ErrUnsupported", scope, mode, reach, err)
				}
			}
		}
		if caps.URLs.Ingress != machine.URLOptional {
			return
		}
		spec := start
		spec.URLs.Ingress = machine.URLRequest{Mode: machine.URLOff, Strict: true}
		inst := create(t, spec)
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		started, err := driver.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = started.Kill(context.Background()) })
		reachable(t, started)
		service, err := driver.Service(ctx, inst)
		if err != nil {
			t.Fatalf("service of a running instance: %v", err)
		}
		if service.IngressURL != "" {
			t.Fatalf("an instance whose ingress URL is asked off has service %s, with an ingress URL", redactService(service))
		}
		if caps.URLs.Pool == machine.URLAlways && service.PoolURL == "" {
			t.Fatalf("an instance whose ingress URL is asked off has service %s, with no pool URL, which the driver always gives", redactService(service))
		}
	})

	// A key the driver issues runs the pool's machines from another
	// driver, cannot issue a key, and works no more once revoked. A driver
	// that issues none says so with ErrNoKey or ErrCannotIssue.
	t.Run("an-issued-key", func(t *testing.T) {
		const ttl = time.Hour
		key, err := driver.IssueKey(ctx, machine.IssueRequest{Name: "conformance-" + run, TTL: ttl})
		if caps.Keys.Mode != machine.KeysIssue {
			if !errors.Is(err, machine.ErrNoKey) && !errors.Is(err, machine.ErrCannotIssue) {
				t.Fatalf("a driver that issues no keys issued %v: %v, want ErrNoKey or ErrCannotIssue", key, err)
			}
			return
		}
		if errors.Is(err, machine.ErrCannotIssue) {
			t.Skipf("the driver's key cannot issue keys: %v", err)
		}
		if err != nil {
			t.Fatalf("issue: %v", err)
		}
		t.Cleanup(func() { revoke(t, driver, key) })
		if !key.Issued || key.Secret == "" || key.ID == "" || key.Scope != caps.Keys.Scope {
			t.Fatalf("issued %v (issued %t, a secret %t), want an issued key with a secret, an ID, and scope %s", key, key.Issued, key.Secret != "", caps.Keys.Scope)
		}
		if key.Expires.IsZero() || key.Expires.After(time.Now().Add(ttl+time.Minute)) {
			t.Fatalf("issued %v for %s", key, ttl)
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v %s", key, key, key, key), key.Secret) {
			t.Fatal("a key prints its secret")
		}
		listed, err := driver.IssuedKeys(ctx, key.Name)
		if err != nil {
			t.Fatalf("issued keys: %v", err)
		}
		if len(listed) != 1 || listed[0].ID != key.ID || listed[0].Secret != "" {
			t.Fatalf("issued keys named %s: %v, want %s alone, without its secret", key.Name, listed, key.ID)
		}
		if again, err := driver.IssueKey(ctx, machine.IssueRequest{Name: key.Name, TTL: ttl}); !errors.Is(err, machine.ErrExists) {
			if err == nil {
				revoke(t, driver, again)
			}
			t.Fatalf("a second key named %s: %v, want ErrExists", key.Name, err)
		}
		if cfg.Keyed == nil {
			t.Fatal("the driver issues keys, and Config.Keyed is nil")
		}
		keyed := cfg.Keyed(machine.StaticKey(key))
		if again, err := keyed.IssueKey(ctx, machine.IssueRequest{Name: "conformance-" + run + "-again", TTL: ttl}); err == nil {
			revoke(t, driver, again)
			t.Fatal("an issued key issued another")
		}

		spec := start
		names++
		spec.Name = fmt.Sprintf("conformance-%s-%d", run, names)
		spec.CPUs, spec.Memory = cfg.CPUs, cfg.Memory
		inst, err := keyed.Create(ctx, spec)
		if err != nil {
			t.Fatalf("create with the issued key: %v", err)
		}
		t.Cleanup(func() { remove(t, driver, inst) })
		startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		m, err := keyed.Start(startCtx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start with the issued key: %v", err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		reachable(t, m)
		if err := m.CopyTo(ctx, marker, tarOf(t, "keyed.txt", "keyed")); err != nil {
			t.Fatalf("copy in with the issued key: %v", err)
		}
		if got := readMarker(t, m, marker+"/keyed.txt"); got != "keyed" {
			t.Fatalf("read back %q", got)
		}
		shutdown(t, m)
		if err := keyed.Destroy(ctx, inst); err != nil {
			t.Fatalf("remove with the issued key: %v", err)
		}

		if err := driver.RevokeKey(ctx, key); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if listed, err := driver.IssuedKeys(ctx, key.Name); err != nil || len(listed) != 0 {
			t.Fatalf("issued keys after revoking: %v, %v", listed, err)
		}
		if _, err := keyed.Instances(ctx); !errors.Is(err, machine.ErrUnauthorized) {
			t.Fatalf("a revoked key listing instances: %v, want ErrUnauthorized", err)
		}
		spec.Name += "-revoked"
		if inst, err := keyed.Create(ctx, spec); err == nil {
			remove(t, driver, inst)
			t.Fatal("a revoked key creates an instance")
		}
		if err := driver.RevokeKey(ctx, key); err != nil {
			t.Fatalf("revoking a key already revoked: %v", err)
		}
	})

	// A committed copy of a committed VM keeps both writes, and outlives the
	// first's removal: a VM created from it still boots with both. A driver
	// whose copy still needs the other's disk refuses the removal with
	// ErrInUse instead. Last, since it removes the VM the others are made
	// from.
	t.Run("a-copy-of-a-copy", func(t *testing.T) {
		if !caps.Commit {
			t.Skip("the driver does not commit")
		}
		inst := create(t, of(committed))
		m := boot(t, inst)
		if err := m.CopyTo(ctx, marker, tarOf(t, "second.txt", "second")); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		shutdown(t, m)
		second := commit(t, inst)
		switch err := driver.Destroy(ctx, committed); {
		case errors.Is(err, machine.ErrInUse):
			t.Logf("the driver keeps %s for %s: %v", committed.Name, second.Name, err)
		case err != nil:
			t.Fatalf("remove %s: %v", committed.Name, err)
		default:
			if _, err := driver.Instance(ctx, committed.Name); !errors.Is(err, machine.ErrNotFound) {
				t.Fatalf("a removed committed VM: %v, want ErrNotFound", err)
			}
		}
		m = boot(t, create(t, of(second)))
		if got := readMarker(t, m, marker+"/proof.txt"); got != "committed" {
			t.Fatalf("a VM of the second committed VM reads %q from the first", got)
		}
		if got := readMarker(t, m, marker+"/second.txt"); got != "second" {
			t.Fatalf("a VM of the second committed VM reads %q from its own", got)
		}
	})
}

// startSleeper starts a process in the guest that outlives the exec that
// started it, and returns its PID. It leaves the exec's process group where
// the guest has setsid, since a driver may end the group with the exec
// (archil), and returns only once the process runs sleep, past setsid's
// setsid(2), where the guest has /proc to tell.
func startSleeper(t *testing.T, g machine.Guest, guestOS machine.OS) string {
	t.Helper()
	argv := []string{"/bin/sh", "-c", `run=nohup; command -v setsid >/dev/null 2>&1 && run=setsid
$run sleep 3600 </dev/null >/dev/null 2>&1 &
pid=$!
i=0
while [ -d /proc/$pid ] && [ "$(cat /proc/$pid/comm 2>/dev/null)" != sleep ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done
echo $pid`}
	if guestOS == machine.Windows {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"(Start-Process -PassThru -WindowStyle Hidden -FilePath ping.exe -ArgumentList '-n','3600','127.0.0.1').Id"}
	}
	out := guestOutput(t, g, argv)
	if _, err := strconv.Atoi(out); err != nil {
		t.Fatalf("start a process: %q is not a PID", out)
	}
	return out
}

// bootID is the guest's kernel's boot ID, empty where it has none to read.
func bootID(t *testing.T, g machine.Guest) string {
	t.Helper()
	return strings.TrimSpace(guestOutput(t, g, []string{"/bin/sh", "-c", "cat /proc/sys/kernel/random/boot_id 2>/dev/null || true"}))
}

// startMarked starts a process in the guest that outlives the exec that
// started it, and returns the argument that tells it from any other, once
// it runs: past setsid(2), as startSleeper. A PID wouldn't tell: a guest
// just booted may give the same one to another process.
func startMarked(t *testing.T, g machine.Guest) string {
	t.Helper()
	n, err := strconv.ParseUint(randomHex(4), 16, 32)
	if err != nil {
		t.Fatal(err)
	}
	// macOS's sleep takes no more than an int32's seconds.
	mark := strconv.FormatUint(1_000_000_000+n%1_000_000_000, 10)
	guestOutput(t, g, []string{"/bin/sh", "-c", `run=nohup; command -v setsid >/dev/null 2>&1 && run=setsid
$run sleep "$1" </dev/null >/dev/null 2>&1 &
pid=$!
i=0
while [ -d /proc/$pid ] && [ "$(cat /proc/$pid/comm 2>/dev/null)" != sleep ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done`, "sh", mark})
	for deadline := time.Now().Add(30 * time.Second); !markedRuns(t, g, mark); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a process just started isn't found, so this can't tell whether a stop ends one")
		}
	}
	return mark
}

// markedRuns reports whether startMarked's process runs in the guest. It
// reads /proc where the guest has one, and else asks ps.
func markedRuns(t *testing.T, g machine.Guest, mark string) bool {
	t.Helper()
	out := guestOutput(t, g, []string{"/bin/sh", "-c", `if [ -r /proc/self/cmdline ]; then
	for f in /proc/[0-9]*/cmdline; do tr '\0' ' ' <"$f" 2>/dev/null; echo; done
else
	ps -Ao args
fi | while read -r cmd; do
	case $cmd in "sleep $1"*) echo runs ;; esac
done`, "sh", mark})
	return out != ""
}

// sleeperRuns reports whether the guest's process pid runs.
func sleeperRuns(t *testing.T, g machine.Guest, guestOS machine.OS, pid string) bool {
	t.Helper()
	argv := []string{"/bin/sh", "-c", `kill -0 "$1"`, "sh", pid}
	if guestOS == machine.Windows {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"if (Get-Process -Id " + pid + " -ErrorAction SilentlyContinue) { exit 0 } else { exit 1 }"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, err := machine.Run(ctx, g, machine.ExecRequest{Argv: argv}, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("look for process %s: %v", pid, err)
	}
	return code == 0
}

// stopSleeper ends the guest's process pid.
func stopSleeper(t *testing.T, g machine.Guest, guestOS machine.OS, pid string) {
	t.Helper()
	argv := []string{"/bin/sh", "-c", `kill "$1"`, "sh", pid}
	if guestOS == machine.Windows {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "Stop-Process -Id " + pid}
	}
	guestOutput(t, g, argv)
}

// checkClock fails t unless the guest's wall clock is within five seconds
// of this host's (Capabilities.Pause).
func checkClock(t *testing.T, g machine.Guest, guestOS machine.OS) {
	t.Helper()
	argv := []string{"date", "-u", "+%s"}
	if guestOS == machine.Windows {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "[DateTimeOffset]::UtcNow.ToUnixTimeSeconds()"}
	}
	before := time.Now()
	out := guestOutput(t, g, argv)
	after := time.Now()
	secs, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		t.Fatalf("the guest's clock: %q is not a time", out)
	}
	guest := time.Unix(secs, 0)
	// The guest read its clock between before and after, to the second.
	if guest.Before(before.Add(-6*time.Second)) || guest.After(after.Add(6*time.Second)) {
		t.Fatalf("the guest's clock reads %s, and this host's %s: more than five seconds apart", guest.UTC(), before.UTC())
	}
}

// guestOutput runs argv in the guest, wants it to exit 0, and returns its
// output, trimmed.
func guestOutput(t *testing.T, g machine.Guest, argv []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := machine.Run(ctx, g, machine.ExecRequest{Argv: argv}, nil, &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("%s in the guest: exit %d, %v, stdout %q, stderr %q", argv[0], code, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// wantState fails t unless the driver reads inst's state as want.
func wantState(t *testing.T, d machine.Driver, inst machine.Instance, want machine.State, when string) {
	t.Helper()
	state, err := d.State(context.Background(), inst)
	if err != nil || state != want {
		t.Fatalf("the state of an instance %s: %q, %v; want %q", when, state, err, want)
	}
}

// remove removes a VM the suite made, and fails t where the driver could
// not: a removal whose error is dropped leaves the VM in the pool unseen
// (vm#166). A VM already gone is removed.
func remove(t *testing.T, d machine.Driver, inst machine.Instance) {
	t.Helper()
	if err := d.Destroy(context.Background(), inst); err != nil && !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("remove %s of pool %s: %v", inst.Name, inst.Pool, err)
	}
}

// revoke revokes a key the suite issued, and fails t where the driver
// could not.
func revoke(t *testing.T, d machine.Driver, key machine.Key) {
	t.Helper()
	if err := d.RevokeKey(context.Background(), key); err != nil && !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("revoke key %s: %v", key.Name, err)
	}
}

// sweptPool is a pool the suite used, and which of its VMs are the run's.
type sweptPool struct {
	driver machine.Driver
	ours   func(name string) bool
}

// sweep fails t for every VM of the pools that is the run's, and removes
// it. A VM another was made from, in any of the pools, may be refused until
// that one is gone, so it removes in rounds across all of them until a
// round removes nothing.
func sweep(t *testing.T, pools []sweptPool) {
	t.Helper()
	type found struct {
		driver machine.Driver
		inst   machine.Instance
	}
	var left []found
	for _, p := range pools {
		list, err := p.driver.Instances(context.Background())
		if err != nil {
			t.Errorf("list a pool for VMs the suite left behind: %v", err)
			continue
		}
		for _, inst := range list {
			if p.ours(inst.Name) {
				left = append(left, found{p.driver, inst})
				t.Errorf("the suite left %s behind in pool %s", inst.Name, inst.Pool)
			}
		}
	}
	for len(left) > 0 {
		var kept []found
		var errs []error
		for _, f := range left {
			if err := f.driver.Destroy(context.Background(), f.inst); err != nil && !errors.Is(err, machine.ErrNotFound) {
				kept = append(kept, f)
				errs = append(errs, fmt.Errorf("%s of pool %s: %w", f.inst.Name, f.inst.Pool, err))
			}
		}
		if len(kept) == len(left) {
			t.Errorf("remove what the suite left behind: %v", errors.Join(errs...))
			return
		}
		left = kept
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func tarOf(t *testing.T, name, content string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte(content))
	_ = tw.Close()
	return &buf
}

func readMarker(t *testing.T, g machine.Guest, path string) string {
	t.Helper()
	stream, err := g.CopyFrom(context.Background(), path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	defer stream.Close()
	tr := tar.NewReader(stream)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// checkExecCopy runs the copy over exec, the one a driver with no file-copy
// API of its own makes its CopyTo and CopyFrom with (ADR 26-12-16-612 §7),
// against every Linux guest that is not the fake's, agent drivers' included:
// a tree's modes, links, and owner come back as copied in, a missing path is
// an error, and a copy out canceled midway fails with the context's error.
// The suite's other copies are the driver's own methods.
func checkExecCopy(t *testing.T, m machine.Guest, info machine.GuestInfo, dir string) {
	t.Helper()
	ctx := t.Context()
	if info.OS != string(machine.Linux) || info.Fake {
		t.Logf("the exec copy is not run on a %s guest (fake %t)", info.OS, info.Fake)
		return
	}
	dir += "/execcopy"
	big := bytes.Repeat([]byte("disco-vm "), 4*execcopy.CopyChunk/9+1)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "tree/", Mode: 0o750, Typeflag: tar.TypeDir},
		{Name: "tree/secret", Mode: 0o640, Size: int64(len("secret")), Typeflag: tar.TypeReg},
		{Name: "tree/link", Mode: 0o777, Linkname: "secret", Typeflag: tar.TypeSymlink},
		{Name: "tree/big", Mode: 0o644, Size: int64(len(big)), Typeflag: tar.TypeReg},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "tree/secret":
			_, _ = tw.Write([]byte("secret"))
		case "tree/big":
			_, _ = tw.Write(big)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := execcopy.CopyTo(ctx, m, dir, &buf); err != nil {
		t.Fatalf("copy in over exec: %v", err)
	}
	stream, err := execcopy.CopyFrom(ctx, m, dir+"/tree")
	if err != nil {
		t.Fatalf("copy out over exec: %v", err)
	}
	got := map[string]*tar.Header{}
	bodies := map[string][]byte{}
	tr := tar.NewReader(stream)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = stream.Close()
			t.Fatalf("copy out over exec: %v", err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		got[name] = h
		if bodies[name], err = io.ReadAll(tr); err != nil {
			_ = stream.Close()
			t.Fatalf("copy out over exec, %s: %v", name, err)
		}
	}
	_ = stream.Close()
	for name, want := range map[string]int64{"tree": 0o750, "tree/secret": 0o640, "tree/big": 0o644} {
		h := got[name]
		if h == nil {
			t.Fatalf("copied out over exec: no %s in %v", name, slices.Collect(maps.Keys(got)))
		}
		if h.Mode&0o7777 != want || h.Uid != 0 || h.Gid != 0 {
			t.Errorf("%s came back mode %o, owner %d:%d, want %o, root's", name, h.Mode&0o7777, h.Uid, h.Gid, want)
		}
	}
	if h := got["tree/link"]; h == nil || h.Typeflag != tar.TypeSymlink || h.Linkname != "secret" {
		t.Errorf("tree/link came back %+v, want a link to secret", h)
	}
	if string(bodies["tree/secret"]) != "secret" || !bytes.Equal(bodies["tree/big"], big) {
		t.Errorf("the files came back %q and %d bytes", bodies["tree/secret"], len(bodies["tree/big"]))
	}
	if rc, err := execcopy.CopyFrom(ctx, m, dir+"/missing"); err == nil {
		_ = rc.Close()
		t.Error("a copy out over exec of a missing path was not refused")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err = execcopy.CopyFrom(cancelCtx, m, dir+"/tree/big")
	if err != nil {
		t.Fatalf("copy out over exec: %v", err)
	}
	defer stream.Close()
	if _, err := io.ReadFull(stream, make([]byte, execcopy.CopyChunk)); err != nil {
		t.Fatalf("copy out over exec, its first chunk: %v", err)
	}
	cancel()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, stream); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a copy out over exec canceled midway ended with %v, want the context's error", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("a copy out over exec canceled midway hung")
	}
}

// checkExec runs a process in dir with an added variable and stdin, and
// checks that its stdout, stderr, and exit code come back apart.
func checkExec(t *testing.T, g machine.Guest, guestOS machine.OS, dir string) {
	t.Helper()
	argv := []string{"/bin/sh", "-c", `echo "$GREETING"; echo oops >&2; cat proof.txt; echo; cat; exit 3`}
	if guestOS == machine.Windows {
		argv = []string{"cmd", "/c", `echo %GREETING%& echo oops 1>&2& type proof.txt& echo.& findstr x*& exit 3`}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := machine.Run(ctx, g, machine.ExecRequest{Argv: argv, Env: []string{"GREETING=hello"}, Dir: dir}, strings.NewReader("piped\n"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	lines := strings.Fields(strings.ReplaceAll(stdout.String(), "\r", ""))
	if code != 3 || !slices.Equal(lines, []string{"hello", "committed", "piped"}) || strings.TrimSpace(stderr.String()) != "oops" {
		t.Fatalf("exec: exit %d, stdout %q, stderr %q; want exit 3, hello, committed, and piped, and oops", code, stdout.String(), stderr.String())
	}
}

// checkClose checks Close's answer (machine.Process.Close): nil for a
// running process, which is then gone from the guest, and nil for one that
// exited, every time. A kill that does not reach the guest cannot be made
// here; each driver's own tests make one and want an error.
func checkClose(t *testing.T, g machine.Guest, guestOS machine.OS) {
	t.Helper()
	argv := []string{"/bin/sh", "-c", `echo $$; exec sleep 3600`}
	if guestOS == machine.Windows {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "[Console]::Out.WriteLine($PID); [Console]::Out.Flush(); Start-Sleep -Seconds 3600"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, err := g.Exec(ctx, machine.ExecRequest{Argv: argv})
	if err != nil {
		t.Fatalf("exec a sleeper: %v", err)
	}
	_ = p.CloseStdin()
	out, w := io.Pipe()
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_, err := p.Wait(w, io.Discard)
		w.CloseWithError(err)
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	go func() { _, _ = io.Copy(io.Discard, out) }()
	pid := strings.TrimSpace(line)
	if _, perr := strconv.Atoi(pid); perr != nil {
		_ = p.Close()
		t.Fatalf("a sleeper printed %q, %v, not its PID", line, err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of a running process: %v", err)
	}
	select {
	case <-waited:
	case <-ctx.Done():
		t.Fatal("Wait did not return once its process was closed")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("a second Close of a killed process: %v", err)
	}
	// A kill that returned is the process gone or going: a guest may take
	// a moment to reap it.
	for i := 0; sleeperRuns(t, g, guestOS, pid); i++ {
		if i == 50 {
			t.Fatalf("process %s still runs after Close returned nil", pid)
		}
		time.Sleep(200 * time.Millisecond)
	}

	exit := []string{"/bin/sh", "-c", "exit 0"}
	if guestOS == machine.Windows {
		exit = []string{"cmd", "/c", "exit 0"}
	}
	p, err = g.Exec(ctx, machine.ExecRequest{Argv: exit})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	_ = p.CloseStdin()
	if code, err := p.Wait(io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("exec exit 0: %d, %v", code, err)
	}
	for range 2 {
		if err := p.Close(); err != nil {
			t.Fatalf("Close of an exited process: %v", err)
		}
	}
}

// checkServiceURLs checks a running instance's service URLs against the
// driver's reach (ADR 26-11-14-610): an ingress URL wherever the driver
// gives one by default, which this process connects to; a pool URL wherever
// it always gives one, an HTTP URL or the ingress URL; and none in a scope
// it never gives. Where connect says so, this process connects to it.
func checkServiceURLs(ctx context.Context, t *testing.T, reach machine.URLCapabilities, service machine.Service, connect bool) {
	t.Helper()
	switch {
	case reach.Ingress == machine.URLNever && service.IngressURL != "":
		t.Fatalf("the driver gives no ingress URL, and a running instance has %q", redactURL(service.IngressURL, service.Credential))
	case reach.Ingress != machine.URLNever && service.IngressURL == "":
		t.Fatalf("a running instance asked for the driver's default has no ingress URL: %s", redactService(service))
	case reach.Pool == machine.URLNever && service.PoolURL != "":
		t.Fatalf("the driver gives no pool URL, and a running instance has %q", redactURL(service.PoolURL, service.Credential))
	case reach.Pool == machine.URLAlways && service.PoolURL == "":
		t.Fatalf("the driver always gives a pool URL, and a running instance has none: %s", redactService(service))
	case !reach.Credential && service.Credential != nil:
		t.Fatalf("a driver whose URLs need no credential gave one: %+v", service.Credential)
	case reach.Credential && service.Credential == nil:
		t.Fatalf("a driver whose URLs need a credential gave none: %s", redactService(service))
	}
	if p := service.PoolURL; p != "" && p != service.IngressURL && !strings.HasPrefix(p, "http://") && !strings.HasPrefix(p, "https://") {
		t.Fatalf("the pool URL of a running instance is %q, neither an HTTP URL nor its ingress URL", redactURL(p, service.Credential))
	}
	if service.IngressURL == "" || !connect {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := machine.DialURL(dialCtx, service.IngressURL)
	if err != nil {
		msg := err.Error()
		if c := service.Credential; c != nil && c.InURL() && c.Token != "" {
			msg = strings.ReplaceAll(msg, c.Token, "<token>")
		}
		t.Fatalf("connect to the ingress URL %s of a running instance: %s", redactURL(service.IngressURL, service.Credential), msg)
	}
	_ = conn.Close()
}

// removed is c as it judges a URL with its token removed.
func (c Config) removed() Config {
	if c.URLRemovedStatus != 0 {
		c.URLRefusalStatus = c.URLRemovedStatus
	}
	return c
}

// urlStatus is the status of a GET of a service's URL, with cred's header
// where it is not nil, over HTTP/1.1, which a credentialed URL may need. It
// keeps the cookies of its redirects, as a browser does, since an edge may
// answer a token in the URL with a cookie and a redirect that drops it
// (Boat's), and keeps them for this GET alone: a cookie an earlier GET was
// given never answers for a later one's wrong token.
func urlStatus(ctx context.Context, client *http.Client, url string, cred *machine.Credential) (int, error) {
	if client == nil {
		client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: false}}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return 0, err
	}
	withJar := *client
	withJar.Jar = jar
	client = &withJar
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if cred != nil && !cred.InURL() {
		req.Header.Set(cred.Header, cred.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// cookieRedirect reports whether the first answer to a GET of url, its
// redirects not followed and no cookie sent, is the edge's trade of the
// token in it for a cookie (URLCapabilities.Cookie): a redirect that sets a
// cookie, to url's own host and path, with no query parameter url did not
// have and none that holds token. The edge may drop parameters of its own
// beside the token (Boat drops `_generation`).
func cookieRedirect(ctx context.Context, client *http.Client, url, token string) (bool, error) {
	if client == nil {
		client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: false}}
	}
	first := *client
	first.Jar = nil
	first.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := first.Do(req)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 || len(resp.Cookies()) == 0 {
		return false, nil
	}
	loc, err := resp.Location()
	if err != nil {
		return false, nil
	}
	if loc.Scheme != req.URL.Scheme || loc.Host != req.URL.Host || loc.Path != req.URL.Path {
		return false, nil
	}
	had := req.URL.Query()
	for k, vs := range loc.Query() {
		for _, v := range vs {
			if v == token || !slices.Contains(had[k], v) {
				return false, nil
			}
		}
	}
	return true, nil
}

// refused fails t unless GET url is refused before the guest: 401 where the
// driver's credential goes in a header, as archil's edge answers, whatever
// url carries; and, where its token is in the URL (inURL), 401 or 403, or
// no connection at all, since a URL with another token in its hostname may
// name no host, or cfg's URLRefusalStatus.
func refused(ctx context.Context, t *testing.T, cfg Config, inURL bool, what, url string, cred *machine.Credential) {
	t.Helper()
	code, err := urlStatus(ctx, cfg.URLClient, url, cred)
	if refusal(inURL, cfg.URLRefusalStatus, code, err) {
		return
	}
	// err names url, which may hold a token: only whether there was one.
	t.Fatalf("GET a URL %s: %d (failed to connect: %v), want it refused before the guest", what, code, err != nil)
}

// refusal reports whether a GET's answer, code or err, is a refusal before
// the guest, as refused says.
func refusal(inURL bool, also, code int, err error) bool {
	switch {
	case err == nil && code == http.StatusUnauthorized:
		return true
	case inURL && err == nil && (code == http.StatusForbidden || also != 0 && code == also):
		return true
	case inURL && err != nil && !errors.Is(err, context.Canceled):
		return true
	}
	return false
}

// withToken is u with token written as to in its place.
func withToken(u, token, to string) string { return strings.Replace(u, token, to, 1) }

// wrongToken is a token of token's length that is not token, of characters
// any part of a URL takes.
func wrongToken(token string) string {
	return strings.Map(func(r rune) rune {
		if r == '0' {
			return '1'
		}
		return '0'
	}, token)
}

// redactService is s for a failure message: a token in its URLs left out.
func redactService(s machine.Service) string {
	s.IngressURL, s.PoolURL = redactURL(s.IngressURL, s.Credential), redactURL(s.PoolURL, s.Credential)
	return fmt.Sprintf("%+v", s)
}

// redactURL is u with cred's token left out, where it is in the URL.
func redactURL(u string, cred *machine.Credential) string {
	if cred != nil && cred.InURL() {
		return withToken(u, cred.Token, "<token>")
	}
	return u
}

// checkReport fails t unless every component of report the driver named
// driver gave has a kind, the seam's or one of the driver's own
// (driver.<kind>), a health the seam names, and a reason the seam names or
// none.
func checkReport(t *testing.T, driver string, report machine.Report, of string) {
	t.Helper()
	for _, c := range report.Components {
		if c.Kind != machine.ComponentGuestInit && (!strings.HasPrefix(c.Kind, driver+".") || c.Kind == driver+".") {
			t.Fatalf("report of %s: component %q of kind %q, neither the seam's nor %s.<kind>", of, c.Name, c.Kind, driver)
		}
		if !c.Health.Known() {
			t.Fatalf("report of %s: component %s %q of health %q", of, c.Kind, c.Name, c.Health)
		}
		if !c.Reason.Known() {
			t.Fatalf("report of %s: component %s %q of reason %q", of, c.Kind, c.Name, c.Reason)
		}
	}
}
