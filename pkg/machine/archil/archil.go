// Package archil is a driver for Archil (https://archil.com): Firecracker
// microVM sandboxes in the cloud, behind Archil's REST API. It runs on every
// host OS, because the hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox named for it, dvm-<pool>--<name> (names.go), which
// Archil keeps unique (ADR 26-11-03-606). A fresh VM is a sandbox of the
// driver's base, an OCI image (machine.Config.Base), or of Archil's default
// image; a VM created from another is a fork of that one's sandbox. A fork
// pins the sandbox it came from, so copies chain below the seam: Destroy
// refuses a VM with forks, with machine.ErrInUse. A committed VM is a stopped
// sandbox with no mounts, which Archil does not tell from any other: that it
// is committed is the caller's to record.
//
// Archil's init is the sandbox's PID 1 and runs nothing of the image's, so
// the driver has Archil's supervisor in the guest run systemd, as PID 1 of
// namespaces of its own, at every boot: installed with apt at Create where
// the base has none (systemd.go, ADR 26-11-20-447). The guest's operations
// are Archil's process API, entering systemd's namespaces (guest.go).
package archil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("archil", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

// waitLimit bounds each wait for a sandbox to change state.
const waitLimit = 10 * time.Minute

// stopLimit bounds each ask of the driver's own stops (stopAndWait): Archil
// is given this long from taking a stop to report the sandbox stopped, and
// is then asked once more, the nearest Archil has to forcing a guest off, and
// given as long again. Archil's stop is mostly done in seconds, but was seen
// to take a minute (2026-12-09) and, once, to be taken and not carried out
// for minutes, where a stop asked later was (vm#295); a sandbox still not
// stopped after both is an error, not a wait of waitLimit.
const stopLimit = time.Minute

// errNotStopped is a stop that stopAndWait gave up on.
var errNotStopped = errors.New("did not stop")

// Driver is the archil driver.
type Driver struct {
	api  *api
	pool string
	// base is the OCI image a fresh VM runs; empty is Archil's default.
	base string
	// host is the pool's host (machine.Config.Host): every VM the driver
	// makes is then a member (pool.go). Nil is none.
	host *machine.PoolHost
	// stopLimit is stopLimit, but in tests.
	stopLimit time.Duration
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs run cfg.Base, in the region its configuration
// (cfg.DriverConfig) names, and that calls Archil with the key cfg.Keys
// answers on each call. It calls nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("archil", cfg.DriverConfig)
	if err != nil {
		return nil, err
	}
	conf, err := decode(config)
	if err != nil {
		return nil, err
	}
	pool := cfg.Pool
	if pool == "" {
		pool = machine.DefaultPool
	}
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, base: cfg.Base, host: cfg.Host, stopLimit: stopLimit}, nil
}

func (*Driver) Name() string { return "archil" }

func (d *Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		Egress:  []machine.EgressFence{machine.EgressNone, machine.EgressAllow, machine.EgressCloseDNS},
		// A committed VM is its stopped sandbox, and a copy a fork of it.
		Commit: true,
		// A pause is Archil's caller pause (POST .../pause), which keeps
		// the sandbox's memory and processes, and Start's resume restores
		// them (ADR 26-11-21-438 §7).
		Pause: true,
		// A sandbox holds nothing of the account: the driver puts nothing
		// in it, and Archil gives it no credential. No data disk's mount
		// token is visible in the namespaces the guest runs in: Archil's
		// client holds it outside them (seen on client version 1006,
		// 2026-11; see DESIGN.md).
		Bare: machine.BareAlways,
		// Archil reaches a sandbox only at its port's hostname, with a
		// port token Service mints: its ingress URL, unless asked off, and
		// its pool URL either way (ADR 26-11-17-311 §3).
		URLs: machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLAlways, Credential: true},
		// A member is fenced to its host's port hostname, with DNS closed
		// and its ingress URL off, and nothing of the account is in its
		// host either (ADR 26-12-01-532 §4).
		Members: []machine.OS{machine.Linux},
	}
}

// Check lists the pool's sandboxes, which needs a region and a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.filter(""))
	return err
}

// Install is not offered: a fresh VM runs the driver's base instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("archil: a fresh VM runs an OCI image instead: %w", machine.ErrUnsupported)
}

// waitFor polls a sandbox until it is in one of states. A failed sandbox, or
// one gone, is an error.
func (a *api) waitFor(ctx context.Context, id string, states ...string) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		s, err := a.sandbox(ctx, id)
		if err != nil {
			return s, err
		}
		if slices.Contains(states, s.Status) {
			return s, nil
		}
		if s.Status == "failed" || s.Status == "deleted" {
			return s, fmt.Errorf("archil: sandbox %s is %s: %s", s.Name, s.Status, s.ExitReason)
		}
		select {
		case <-ctx.Done():
			return s, fmt.Errorf("archil: sandbox %s is still %s, not %s: %w", s.Name, s.Status, strings.Join(states, " or "), ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// stopAndWait stops a sandbox that runs and waits until it has: for
// d.stopLimit once Archil has taken the stop, then, asking the stop again,
// as long once more. One still not stopped then is errNotStopped, naming
// the status Archil reports. A running one has systemd killed and its writes flushed first (haltScript),
// the data disk's where the guest has it mounted, so Archil's
// stop waits for nothing in the guest; a guest that does not answer, or whose flush fails, is
// stopped all the same.
func (d *Driver) stopAndWait(ctx context.Context, id string) error {
	s, err := d.api.sandbox(ctx, id)
	if err != nil {
		return err
	}
	switch s.Status {
	case "stopped", "exited", "failed":
		return nil
	case "pausing":
		// Archil stops a paused sandbox, not one still pausing.
		if _, err := d.api.waitFor(ctx, id, "paused"); err != nil {
			return err
		}
		fallthrough
	case "paused", "running", "pending":
		if s.Status == "running" {
			d.api.haltQuietly(ctx, id, s.Name, dataDiskPath)
		}
		if err := d.api.stopAccepted(ctx, id); err != nil {
			return fmt.Errorf("archil: stop %s: %w", s.Name, err)
		}
	}
	for ask := 1; ; ask++ {
		wait, cancel := context.WithTimeout(ctx, d.stopLimit)
		_, err = d.api.waitFor(wait, id, "stopped", "exited")
		timedOut := err != nil && ctx.Err() == nil && wait.Err() != nil
		cancel()
		if !timedOut {
			return err
		}
		// The bound may have run out during a read: read once more.
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		now, rerr := d.api.sandbox(readCtx, id)
		cancel()
		switch {
		case rerr == nil && stopped(now):
			return nil
		case rerr != nil:
			now.Status = "unknown"
		}
		if ask == 2 {
			return fmt.Errorf("archil: %s %w within %s of its stop, asked twice: Archil reports it %s", s.Name, errNotStopped, 2*d.stopLimit, now.Status)
		}
		if err := d.api.stopAccepted(ctx, id); err != nil {
			return fmt.Errorf("archil: stop %s again, still %s after %s: %w", s.Name, now.Status, d.stopLimit, err)
		}
	}
}

func stopped(s sandbox) bool { return s.Status == "stopped" || s.Status == "exited" }

// Create makes or forks a root-backed sandbox, sets its fence, and waits
// for systemd. It returns stopped unless spec.Start asks it to stay running.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := machine.ValidateName(spec.Name); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start != nil && spec.Start.GUI {
		return machine.Instance{}, fmt.Errorf("archil: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	if err := d.checkName(spec.Name); err != nil {
		return machine.Instance{}, err
	}
	if d.host != nil {
		var err error
		if spec, err = d.memberSpec(spec); err != nil {
			return machine.Instance{}, err
		}
	}
	switch {
	case len(spec.Forwards) > 0:
		return machine.Instance{}, fmt.Errorf("archil: forwards: %w", machine.ErrUnsupported)
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return machine.Instance{}, fmt.Errorf("archil: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return machine.Instance{}, fmt.Errorf("archil: networks: %w", machine.ErrUnsupported)
	case !d.Capabilities().Fences(spec.Egress):
		return machine.Instance{}, fmt.Errorf("archil: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := spec.URLs.Check(d.Capabilities().URLs); err != nil {
		return machine.Instance{}, fmt.Errorf("archil: %w", err)
	}
	if err := checkAllow(spec.Egress); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.sandboxOf(ctx, machine.Instance{Name: spec.Name}); err == nil {
		return machine.Instance{}, fmt.Errorf("archil: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !isNotFound(err) {
		return machine.Instance{}, err
	}
	if d.host != nil {
		hostname, err := d.hostHostname(ctx)
		if err != nil {
			return machine.Instance{}, err
		}
		spec.Egress = memberFence(hostname)
	}
	made := &made{d: d}
	inst, err := d.create(ctx, spec, made)
	if err != nil {
		if left := made.undo(err); left != nil {
			return machine.Instance{}, fmt.Errorf("%w; and a sandbox made for %q is left: %w", err, spec.Name, left)
		}
		return machine.Instance{}, err
	}
	return inst, nil
}

// made records the sandbox Create must remove if it fails.
type made struct {
	d       *Driver
	sandbox string
}

// undo removes what was made after a failure, cause, stopping the
// sandbox first, and returns why a sandbox it could not delete is left.
// Archil deletes no sandbox that runs, so one whose stop it took and never
// carried out (vm#295) is left, labeled as the VM: Destroy removes it. A
// cause that is such a stop is not asked again, which would only wait as
// long once more.
func (m *made) undo(cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if m.sandbox != "" {
		var stopErr error
		if !errors.Is(cause, errNotStopped) {
			stopErr = m.d.stopAndWait(ctx, m.sandbox)
		}
		// A fork may carry its source's tokens.
		_ = m.d.revokeTokens(ctx, m.sandbox)
		if err := m.d.api.deleteSandbox(ctx, m.sandbox); err != nil && !isNotFound(err) {
			return errors.Join(stopErr, err)
		}
	}
	return nil
}

// abandon undoes what a failed Upgrade made, cause being why, and says
// that the VM is as it was, and what of the new root is left: the next
// upgrade or destroy removes it.
func (m *made) abandon(name string, cause error) error {
	err := fmt.Errorf("archil: upgrade %s, which is left as it was: %w", name, cause)
	if left := m.undo(cause); left != nil {
		return fmt.Errorf("%w; and the sandbox made for its new root is left: %w", err, left)
	}
	return err
}

// taken reads Archil's refusal of a sandbox name it has as machine.ErrExists.
func taken(name string, err error) error {
	if _, code := statusOf(err); code == "sandbox_name_conflict" || isConflict(err) {
		return fmt.Errorf("archil: a VM named %q: %w", name, machine.ErrExists)
	}
	return err
}

func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec, made *made) (machine.Instance, error) {
	var src *sandbox
	if spec.From != nil {
		from, err := d.source(ctx, *spec.From, spec.CPUs, spec.Memory)
		if err != nil {
			return machine.Instance{}, err
		}
		src = &from
	}
	sb, fence, err := d.makeSandbox(ctx, spec, d.sandboxName(spec.Name), d.labels(spec), src, spec.Start != nil, made)
	if err != nil {
		return machine.Instance{}, err
	}
	inst := d.instance(spec.Name, sb)
	inst.Egress = fence
	if spec.From != nil {
		inst.From = spec.From.Name
	}
	return inst, nil
}

// source is the sandbox of the committed VM a VM is made from, refused
// unless a fork of it is one: stopped, with no mounts, and of the size asked
// for (zero is any), since a fork keeps its source's.
func (d *Driver) source(ctx context.Context, from machine.Instance, cpus int, memory uint64) (sandbox, error) {
	if from.GuestOS != "" && from.GuestOS != machine.Linux {
		return sandbox{}, fmt.Errorf("archil: VM %s is %s, and archil's are linux: %w", from.Name, from.GuestOS, machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, from)
	switch {
	case isNotFound(err):
		return sb, fmt.Errorf("archil: VM %s: %w", from.Name, machine.ErrNotFound)
	case err != nil:
		return sb, err
	case !stopped(sb):
		return sb, fmt.Errorf("archil: a VM is made from a stopped one; %s is %s", from.Name, sb.Status)

	case (cpus != 0 && cpus != sb.VCPUs) || (memory != 0 && memory>>20 != sb.MemoryMiB):
		return sb, fmt.Errorf("archil: a VM made from %s has its size, %d vCPUs and %d MiB: %w", from.Name, sb.VCPUs, sb.MemoryMiB, machine.ErrUnsupported)
	}
	return sb, d.requireRoot(ctx, from.Name, sb)
}

// makeSandbox makes the sandbox name, labeled labels, fresh from the base
// with mounts or a fork of src; and, once it is the VM its labels name and
// no older one is (ADR 26-11-24-905 §3; an upgrade's new sandbox is
// never the VM while the sandbox it replaces lives, so it is not asked),
// sets the spec's size, fence, and ingress (setNetwork), which it reads
// back, and service ingress off; exposes no port, and revokes any token a
// fork carried; has systemd run at its every boot (ensureSystemd), under its
// fence, and waits until it is launched, not until it settles; and leaves
// it stopped, or running where running asks. It returns
// the sandbox and the fence Archil holds.
func (d *Driver) makeSandbox(ctx context.Context, spec machine.InstanceSpec, name string, labels map[string]string, src *sandbox, running bool, made *made) (sandbox, *machine.Egress, error) {
	var sb sandbox
	var err error
	if src == nil {
		sb, err = d.api.createSandbox(ctx, createSandbox{
			Name: name, BaseImage: d.base, VCPUs: spec.CPUs, MemoryMiB: spec.Memory >> 20,
			Network: policy(spec.Egress), Labels: labels,
		})
		if err != nil {
			return sb, nil, taken(spec.Name, fmt.Errorf("archil: create a sandbox of %s: %w", d.baseName(), err))
		}
	} else {
		sb, err = d.api.fork(ctx, src.ID, name, labels)
		if err != nil {
			return sb, nil, taken(spec.Name, fmt.Errorf("archil: fork %s: %w", spec.From.Name, err))
		}
	}
	made.sandbox = sb.ID
	if labels[labelReplaces] == "" {
		// Two creates of a name both passed their checks: the older
		// sandbox is the VM, and the other's create gives way.
		all, err := d.api.sandboxes(ctx, d.filter(spec.Name))
		if err != nil {
			return sb, nil, err
		}
		if vm, ok := d.vms(all)[spec.Name]; ok && vm.ID != sb.ID {
			return sb, nil, fmt.Errorf("archil: a VM named %q: %w", spec.Name, machine.ErrExists)
		}
	}
	if sb, err = d.api.waitFor(ctx, sb.ID, "running"); err != nil {
		return sb, nil, err
	}
	got, err := d.setNetwork(ctx, sb.ID, spec.Egress, spec.URLs.Ingress.Mode == machine.URLOff)
	if err != nil {
		return sb, nil, fmt.Errorf("archil: fence %s: %w", spec.Name, err)
	}
	if src != nil {
		// Archil was seen to give a fork none of its source's tokens
		// (2026-11-18), and documents nothing of it: it answers neither.
		if err := d.revokeTokens(ctx, sb.ID); err != nil {
			return sb, nil, fmt.Errorf("archil: %s: %w", spec.Name, err)
		}
	}
	// Under the fence: a base without systemd that can't reach its
	// mirror fails here. A fork carries its source's root and service.
	m := newMachine(d.api, sb.ID, spec.Name)
	if err := m.waitReady(ctx); err != nil {
		return sb, nil, err
	}
	if err := d.api.ensureSystemd(ctx, sb.ID, spec.Name, spec.Egress != nil); err != nil {
		return sb, nil, err
	}
	if err := m.waitLaunched(ctx); err != nil {
		return sb, nil, err
	}
	if !running {
		if err := d.stopAndWait(ctx, sb.ID); err != nil {
			return sb, nil, err
		}
	}
	if sb, err = d.api.sandbox(ctx, sb.ID); err != nil {
		return sb, nil, err
	}
	return sb, fenceOf(got), nil
}

// Upgrade gives a stopped VM that has a data disk a new root and keeps the
// disk (ADR 26-12-09-454): a new sandbox, fresh from the base or a fork of
// from, labeled for the VM and as replacing its sandbox, at its size, fence,
// and ingress; then the old sandbox's port tokens are revoked and it is
// deleted. Until then the old sandbox is the VM, so a failure removes the new
// one and leaves the VM as it was, and an upgrade stopped in between leaves a
// new sandbox nothing lists, which the next Upgrade or Destroy removes. Once
// another upgrade or a destroy has deleted the old root, the new one is the
// VM's last sandbox and a failure keeps it (abandonRoot), and one that gave
// way to another upgrade's root is left for the next upgrade or destroy,
// unless the VM's disk is gone too, when it is removed. Last,
// the new sandbox is started once with the disk mounted, which records the
// mount; a failure there is returned with the new root kept. A VM with no
// data disk keeps its workspace on the root and is refused.
func (d *Driver) Upgrade(ctx context.Context, inst machine.Instance, from *machine.Instance) (machine.Instance, error) {
	all, err := d.api.sandboxes(ctx, d.filter(inst.Name))
	if err != nil {
		return machine.Instance{}, err
	}
	old, ok := d.vms(all)[inst.Name]
	if !ok {
		return machine.Instance{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	disk, err := d.ownedDisk(ctx, inst.Name, old)
	if err != nil {
		return machine.Instance{}, err
	}
	switch {
	case disk == "":
		return machine.Instance{}, fmt.Errorf("archil: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
	case !stopped(old) && old.Status != "failed":
		// failed is a guest that powered itself off, stopped: the engine
		// reports it stopped, and Archil deletes it.
		return machine.Instance{}, fmt.Errorf("archil: an upgrade needs a stopped VM; %s is %s", inst.Name, old.Status)
	}
	got, err := d.api.network(ctx, old.ID)
	if err != nil {
		return machine.Instance{}, err
	}
	spec := machine.InstanceSpec{
		Name: inst.Name, From: from, CPUs: old.VCPUs, Memory: old.MemoryMiB << 20, Egress: fenceOf(got),
	}
	if !ingressOf(got) {
		spec.URLs.Ingress = machine.URLRequest{Mode: machine.URLOff}
	}
	var src *sandbox
	if from != nil {
		if machine.OtherPool(from.Pool, d.pool) {
			return machine.Instance{}, fmt.Errorf("archil: a root from another pool's VM (%s): %w", from.Pool, machine.ErrUnsupported)
		}
		if from.Name == inst.Name {
			return machine.Instance{}, fmt.Errorf("archil: %s can't be upgraded from itself", inst.Name)
		}
		sb, err := d.source(ctx, *from, spec.CPUs, spec.Memory)
		if err != nil {
			return machine.Instance{}, err
		}
		src = &sb
	}
	// What an upgrade or a create of the name left behind goes first.
	for _, sb := range all {
		if live(sb) && sb.ID != old.ID && sb.Labels[labelPool] == d.pool {
			// Another upgrade may have replaced the old root since it
			// was listed, which makes its new one the VM, not a
			// leftover: look again before removing anything.
			now, err := d.api.sandboxes(ctx, d.filter(inst.Name))
			if err != nil {
				return machine.Instance{}, fmt.Errorf("archil: upgrade %s: %w", inst.Name, err)
			}
			if vm, ok := d.vms(now)[inst.Name]; !ok || vm.ID != old.ID {
				return machine.Instance{}, fmt.Errorf("archil: upgrade %s: another upgrade or destroy of it ran at the same time", inst.Name)
			}
			if err := d.removeSandbox(ctx, sb); err != nil {
				return machine.Instance{}, fmt.Errorf("archil: %s: %w", inst.Name, err)
			}
		}
	}
	// Without the root-only label the new sandbox still has the disk.
	labels := d.labels(spec)
	delete(labels, labelRootOnly)
	labels[labelReplaces] = old.ID
	root := &made{d: d}
	sb, fence, err := d.makeSandbox(ctx, spec, d.upgradeName(inst.Name), labels, src, false, root)
	if errors.Is(err, machine.ErrExists) {
		// The random end was another's: once more, with another.
		// Nothing was made of a name that was taken.
		_ = root.undo(err)
		root = &made{d: d}
		sb, fence, err = d.makeSandbox(ctx, spec, d.upgradeName(inst.Name), labels, src, false, root)
	}
	if err != nil {
		return machine.Instance{}, d.abandonRoot(ctx, spec, old.ID, root, err)
	}
	if err := d.removeSandbox(ctx, old); err != nil {
		// A delete Archil took before the call failed (a dropped
		// connection, a cancel) leaves the new root the VM, so the new
		// one is removed only while the old one is still seen to live. One
		// that can't be read is left: while the old lives the new is no
		// VM, and the next upgrade or destroy removes it.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		now, readErr := d.api.sandbox(readCtx, old.ID)
		cancel()
		switch {
		case readErr == nil && live(now):
			return machine.Instance{}, root.abandon(inst.Name, err)
		case readErr != nil && !isNotFound(readErr):
			return machine.Instance{}, fmt.Errorf("archil: upgrade %s: its old root may or may not be deleted, and the new one is kept; upgrade it again: %w", inst.Name, errors.Join(err, readErr))
		}
	}
	// Mounted only now the new sandbox is the VM: one an interrupted upgrade
	// left behind never holds the disk beside the VM. Another upgrade of the
	// VM may have raced this one, though: of their new roots the older is
	// the VM, and the other's gives way without mounting. Its new root is
	// left, since the older one's upgrade may yet fail and remove its own.
	all, err = d.api.sandboxes(ctx, d.filter(inst.Name))
	if err != nil {
		return machine.Instance{}, fmt.Errorf("archil: upgrade %s: its old root is deleted, and its data disk %s is kept but was not mounted; start it, or upgrade it again: %w", inst.Name, disk, err)
	}
	// A listing may still show the old root, which is deleted.
	all = slices.DeleteFunc(all, func(o sandbox) bool { return o.ID == old.ID })
	if vm, ok := d.vms(all)[inst.Name]; !ok || vm.ID != sb.ID {
		lost := fmt.Errorf("archil: upgrade %s: another upgrade or destroy of it ran at the same time, and this one's new root is not the VM; any of it left is removed by the next upgrade or destroy", inst.Name)
		if gone, err := d.dropIfDiskGone(ctx, inst.Name, root); gone || err != nil {
			return machine.Instance{}, errors.Join(lost, err)
		}
		return machine.Instance{}, lost
	}
	if err := d.mountOnce(ctx, sb.ID, inst.Name, disk); err != nil {
		// A stop already asked twice is not asked again. Any other is
		// given the time to be.
		if errors.Is(err, errNotStopped) {
			return machine.Instance{}, fmt.Errorf("archil: upgrade %s: it has its new root, with its data disk %s mounted, but may still be running; stop it: %w", inst.Name, disk, err)
		}
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if stopErr := d.stopAndWait(stopCtx, sb.ID); stopErr != nil {
			return machine.Instance{}, fmt.Errorf("archil: upgrade %s: it has its new root, and its data disk %s is kept, but the one start that mounts it did not finish, and it may still be running; stop it: %w", inst.Name, disk, errors.Join(err, stopErr))
		}
		return machine.Instance{}, fmt.Errorf("archil: upgrade %s: it has its new root, and its data disk %s is kept, but the one start that mounts it did not finish; start it, or upgrade it again: %w", inst.Name, disk, err)
	}
	upgraded := d.instance(inst.Name, sb)
	upgraded.Egress = fence
	if from != nil {
		upgraded.From = from.Name
	}
	return upgraded, nil
}

// abandonRoot removes the new root a failed Upgrade made, cause being why,
// unless it is the only sandbox the VM has left: another upgrade of the VM
// may have deleted the old root meanwhile, and with no sandbox nothing says
// whose the data disk is. A root so kept is the VM, so it is fenced as the
// upgrade meant, its tokens are revoked, and it is stopped. When the VM can't
// be read it is kept the same way: while another sandbox lives it is no VM,
// and the next upgrade or destroy removes it. One kept whose disk is found
// gone by a destroy is removed.
func (d *Driver) abandonRoot(ctx context.Context, spec machine.InstanceSpec, old string, root *made, cause error) error {
	if root.sandbox == "" {
		return root.abandon(spec.Name, cause)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	replaced, disk, readErr := d.lastRootOf(ctx, spec.Name, old, root.sandbox)
	switch {
	case readErr == nil && !replaced:
		return root.abandon(spec.Name, cause)
	case readErr == nil && disk == "":
		gone := fmt.Errorf("archil: upgrade %s: its old root was deleted meanwhile, by another upgrade or a destroy of it: %w", spec.Name, cause)
		if left := root.undo(cause); left != nil {
			return fmt.Errorf("%w; and the sandbox made for its new root is left: %w", gone, left)
		}
		return gone
	}
	// Kept, so it is the VM, and it may have failed before it was fenced.
	var fenceErr error
	if _, err := d.setNetwork(ctx, root.sandbox, spec.Egress, spec.URLs.Ingress.Mode == machine.URLOff); err != nil {
		fenceErr = fmt.Errorf("its network policy may not be set, so set it before using it: %w", err)
	}
	tokenErr := d.revokeTokens(ctx, root.sandbox)
	var stopErr error
	if !errors.Is(cause, errNotStopped) {
		stopErr = d.stopAndWait(ctx, root.sandbox)
	}
	still := ""
	if errors.Is(cause, errNotStopped) || stopErr != nil {
		still = ", and it may still be running: stop it"
	}
	// A destroy may have taken the disk meanwhile, which leaves this root
	// no VM's.
	if gone, err := d.dropIfDiskGone(ctx, spec.Name, root); gone {
		return fmt.Errorf("archil: upgrade %s: its old root and its data disk were deleted meanwhile, by a destroy of it: %w", spec.Name, cause)
	} else if err != nil {
		readErr = errors.Join(readErr, err)
	}
	what := "its old root was deleted meanwhile, so the new one, which may be incomplete, is kept as the VM, with its data disk " + disk + " kept and not mounted; upgrade it again"
	if readErr != nil {
		what = "the sandbox made for its new root is kept, as whether the VM has another, or its disk, could not be read; upgrade it again"
	}
	return fmt.Errorf("archil: upgrade %s: %s%s: %w", spec.Name, what, still, errors.Join(cause, readErr, fenceErr, tokenErr, stopErr))
}

// dropIfDiskGone removes root, a sandbox labeled for the VM, if the VM's data
// disk no longer exists, as a destroy leaves it: with no disk it would be a
// VM with an empty workspace. A disk that can't be read leaves it.
func (d *Driver) dropIfDiskGone(ctx context.Context, name string, root *made) (bool, error) {
	disk, err := d.dataDisk(ctx, name)
	if err != nil || disk != "" {
		return false, err
	}
	if err := root.undo(nil); err != nil {
		return true, fmt.Errorf("the sandbox made for its new root is left: %w", err)
	}
	return true, nil
}

// lastRootOf reports whether the old root is deleted, and, where it is and
// root is the only sandbox the VM has left, the ID of the VM's data disk:
// "" if it has another, or if its disk is gone, as a destroy leaves it.
func (d *Driver) lastRootOf(ctx context.Context, name, old, root string) (replaced bool, disk string, err error) {
	// By ID, as a listing may still show an old root that is deleted.
	sb, err := d.api.sandbox(ctx, old)
	switch {
	case err == nil && live(sb):
		return false, "", nil
	case err != nil && !isNotFound(err):
		return false, "", err
	}
	all, err := d.api.sandboxes(ctx, d.filter(name))
	if err != nil {
		return true, "", err
	}
	if slices.ContainsFunc(all, func(o sandbox) bool {
		return live(o) && o.ID != old && o.ID != root && o.Labels[labelPool] == d.pool
	}) {
		return true, "", nil
	}
	disk, err = d.dataDisk(ctx, name)
	return true, disk, err
}

// mountOnce starts a stopped sandbox with the data disk mounted and stops it.
// Archil's fork takes no mounts, and a sandbox keeps those of its last start,
// so a request that wakes it later finds the disk there.
func (d *Driver) mountOnce(ctx context.Context, id, name, disk string) error {
	if err := d.api.start(ctx, id, dataMount(disk)); err != nil {
		return fmt.Errorf("start with the data disk %s: %w", disk, err)
	}
	if _, err := d.api.waitFor(ctx, id, "running"); err != nil {
		return err
	}
	if err := newMachine(d.api, id, name).waitReady(ctx); err != nil {
		return err
	}
	return d.stopAndWait(ctx, id)
}

func (d *Driver) baseName() string {
	if d.base == "" {
		return "Archil's default image"
	}
	return d.base
}

// instance is a VM as its sandbox reports it. Archil does not say which
// sandbox a fork came from: From is its label's, empty on a sandbox made
// before the driver labeled them.
func (d *Driver) instance(name string, sb sandbox) machine.Instance {
	inst := machine.Instance{
		ID: sb.ID, Name: name, Pool: d.pool, From: sb.Labels[labelFrom], GuestOS: machine.Linux,
		CPUs: sb.VCPUs, Memory: sb.MemoryMiB << 20, Created: sb.Created, Bare: true,
	}
	return inst
}

// instances reads the pool’s VMs and their fences from their sandboxes.
func (d *Driver) instances(ctx context.Context, name string) ([]machine.Instance, error) {
	all, err := d.api.sandboxes(ctx, d.filter(name))
	if err != nil {
		return nil, fmt.Errorf("archil: list sandboxes: %w", err)
	}
	vms := d.vms(all)
	if len(vms) == 0 {
		return nil, nil
	}
	var out []machine.Instance
	for n, sb := range vms {
		inst := d.instance(n, sb)
		if p, err := d.api.network(ctx, sb.ID); err == nil {
			inst.Egress = fenceOf(p)
		} else if !isNotFound(err) {
			return nil, err
		}
		out = append(out, inst)
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// live is a sandbox not being deleted.
func live(sb sandbox) bool { return sb.Status != "deleted" && sb.Status != "deleting" }

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if machine.ValidateName(name) != nil {
		return machine.Instance{}, fmt.Errorf("VM %q: %w", name, machine.ErrNotFound)
	}
	all, err := d.instances(ctx, name)
	if err != nil {
		return machine.Instance{}, err
	}
	if len(all) == 0 {
		return machine.Instance{}, fmt.Errorf("VM %q: %w", name, machine.ErrNotFound)
	}
	return all[0], nil
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	return d.instances(ctx, "")
}

// sandboxOf is the sandbox that is the VM now (vms), so an Instance from
// before an upgrade still names it, or not found.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	all, err := d.api.sandboxes(ctx, d.filter(inst.Name))
	if err != nil {
		return sandbox{}, err
	}
	if sb, ok := d.vms(all)[inst.Name]; ok {
		return sb, nil
	}
	return sandbox{}, &apiError{Status: http.StatusNotFound, Message: fmt.Sprintf("VM %s is gone", inst.Name)}
}

// Destroy stops and removes the VM's sandboxes after revoking their tokens,
// the VM's own last, then its data disk if it has one (ADR 26-12-09-454).
// Archil refuses a sandbox with forks, which is machine.ErrInUse, and the
// disk stays. With no sandbox left, a disk of the name is kept: nothing says
// it was this VM's.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	all, err := d.api.sandboxes(ctx, d.filter(inst.Name))
	if err != nil {
		return err
	}
	vm, isVM := d.vms(all)[inst.Name]
	var order []sandbox
	for _, sb := range all {
		if live(sb) && sb.Labels[labelPool] == d.pool && (!isVM || sb.ID != vm.ID) {
			order = append(order, sb)
		}
	}
	if isVM {
		order = append(order, vm)
	}
	disk := ""
	if isVM {
		if disk, err = d.ownedDisk(ctx, inst.Name, vm); err != nil {
			return err
		}
	}
	for _, sb := range order {
		err := d.removeSandbox(ctx, sb)
		if err == nil {
			continue
		}
		if disk == "" || sb.ID != vm.ID {
			return fmt.Errorf("archil: %s: %w", inst.Name, err)
		}
		// A delete Archil took before the call failed (a dropped
		// connection, a cancel) leaves no VM for a retry to find the disk
		// by, so the disk goes now.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		now, readErr := d.api.sandbox(readCtx, sb.ID)
		cancel()
		switch {
		case readErr == nil && live(now):
			return fmt.Errorf("archil: %s: %w", inst.Name, err)
		case readErr != nil && !isNotFound(readErr):
			return fmt.Errorf("archil: %s: its sandbox may be deleted, leaving its data disk %s: %w", inst.Name, disk, errors.Join(err, readErr))
		}
	}
	if disk != "" {
		// With the VM gone no retry finds its disk, so the caller giving
		// up does not stop this.
		diskCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := d.api.deleteDisk(diskCtx, disk); err != nil {
			return fmt.Errorf("archil: %s is destroyed, but its data disk %s is left: delete it: %w", inst.Name, disk, err)
		}
	}
	return nil
}

// removeSandbox stops a sandbox, revokes its port tokens, and deletes it.
// Archil was seen to refuse a deleted sandbox's tokens (2026-11-18), and
// documents nothing of it, so they are revoked first.
func (d *Driver) removeSandbox(ctx context.Context, sb sandbox) error {
	if err := d.stopAndWait(ctx, sb.ID); err != nil {
		return err
	}
	if err := d.revokeTokens(ctx, sb.ID); err != nil {
		return err
	}
	if err := d.api.deleteSandbox(ctx, sb.ID); err != nil {
		if _, code := statusOf(err); code == "sandbox_has_forks" {
			return fmt.Errorf("%s has forks: %w", sb.Name, machine.ErrInUse)
		}
		return fmt.Errorf("delete %s: %w", sb.Name, err)
	}
	return nil
}

// dataDisk is the ID of a VM's data volume, or "" for none.
func (d *Driver) dataDisk(ctx context.Context, name string) (string, error) {
	disks, err := d.api.disks(ctx, d.dataDiskName(name))
	if err != nil {
		return "", fmt.Errorf("archil: list disks: %w", err)
	}
	for _, dk := range disks {
		if dk.Name == d.dataDiskName(name) {
			return dk.ID, nil
		}
	}
	return "", nil
}

// Start boots a sandbox, with its data disk mounted if the VM has one, or
// resumes it from pause. It waits for systemd to launch.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("archil: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.Status == "stopping" || sb.Status == "pausing" {
		if sb, err = d.api.waitFor(ctx, sb.ID, "stopped", "exited", "paused"); err != nil {
			return nil, err
		}
	}
	switch sb.Status {
	case "paused":
		if err := d.api.resume(ctx, sb.ID); err != nil {
			return nil, fmt.Errorf("archil: resume %s: %w", inst.Name, err)
		}
	case "running", "pending":
	default:
		mounts, err := d.startMounts(ctx, inst.Name, sb)
		if err != nil {
			return nil, err
		}
		if err := d.api.start(ctx, sb.ID, mounts); err != nil {
			return nil, fmt.Errorf("archil: start %s: %w", inst.Name, err)
		}
	}
	if _, err := d.api.waitFor(ctx, sb.ID, "running"); err != nil {
		return nil, err
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "archil: %s (%s) is running\n", inst.Name, sb.Name)
	}
	m := newMachine(d.api, sb.ID, inst.Name)
	if err := m.waitReady(ctx); err != nil {
		return nil, err
	}
	// Archil's supervisor starts systemd as the guest boots; a start
	// installs and registers nothing. One whose systemd is not launched is
	// not left running.
	if err := m.waitLaunched(ctx); err != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		_ = d.stopAndWait(stopCtx, sb.ID)
		return nil, err
	}
	return m, nil
}

// Boot is Start, since Archil runs the sandbox, but for one Archil paused (or
// is pausing), which is machine.ErrPaused: it is held, and Start resumes it.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.Status == "paused" || sb.Status == "pausing" {
		return nil, fmt.Errorf("archil: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	}
	return d.Start(ctx, inst, opts)
}

// State is the sandbox's as Archil has it, read without waking it: running,
// paused (or pausing) at its session's limit, which Start resumes, or else
// stopped, as Attach has it.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	}
	switch sb.Status {
	case "running":
		return machine.StateRunning, nil
	case "paused", "pausing":
		return machine.StatePaused, nil
	default:
		return machine.StateStopped, nil
	}
}

// Attach is the running sandbox's machine. One Archil paused (or is pausing),
// at its session's limit, is machine.ErrPaused, and is left paused: Start
// alone resumes it.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return nil, fmt.Errorf("archil: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	}
	switch sb.Status {
	case "running":
	case "paused", "pausing":
		return nil, fmt.Errorf("archil: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	default:
		return nil, fmt.Errorf("archil: %s is %s: %w", inst.Name, sb.Status, machine.ErrNotRunning)
	}
	return newMachine(d.api, sb.ID, inst.Name), nil
}

// Commit revokes the stopped sandbox's tokens and keeps its root for forks.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Instance{}, err
	}
	if !stopped(sb) {
		return machine.Instance{}, fmt.Errorf("archil: commit needs a stopped VM; %s is %s", inst.Name, sb.Status)
	}
	if err := d.requireRoot(ctx, inst.Name, sb); err != nil {
		return machine.Instance{}, err
	}
	// A committed VM never runs, and a request to it with a token would
	// start it.
	if err := d.revokeTokens(ctx, sb.ID); err != nil {
		return machine.Instance{}, fmt.Errorf("archil: %s: %w", inst.Name, err)
	}
	return d.Instance(ctx, inst.Name)
}

// IssueKey can't: an Archil API token never expires, and reaches the whole
// account.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("archil: an Archil token never expires: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("archil: it issues no keys: %w", machine.ErrCannotIssue)
}

// ownedDisk is the ID of the data disk the VM sb is has, or "" for none
// (ADR 26-12-09-454): only a sandbox made before data disks were removed, so
// without the root-only label, has the disk of its name. A root-only VM's
// workspace is its root, whatever disks are named like it.
func (d *Driver) ownedDisk(ctx context.Context, name string, sb sandbox) (string, error) {
	if sb.Labels[labelRootOnly] == "true" {
		return "", nil
	}
	return d.dataDisk(ctx, name)
}

// dataMount is a data disk's mount, at the path VMs with one have it.
func dataMount(disk string) []mount {
	return []mount{{DiskID: disk, Path: dataDiskPath}}
}

// startMounts are the mounts a cold start of sb names: its data disk's, or
// nil to keep the sandbox's own. One that records a mount and has lost its
// disk is not started, since its guest would come up without its workspace.
func (d *Driver) startMounts(ctx context.Context, name string, sb sandbox) ([]mount, error) {
	disk, err := d.ownedDisk(ctx, name, sb)
	switch {
	case err != nil:
		return nil, err
	case disk != "":
		return dataMount(disk), nil
	case len(sb.Mounts) > 0 && sb.Labels[labelRootOnly] != "true":
		return nil, fmt.Errorf("archil: VM %s: its data disk %s is gone: %w", name, d.dataDiskName(name), machine.ErrUnsupported)
	}
	return nil, nil
}

// requireRoot refuses a VM whose workspace is not all on its root as one to
// commit, copy, or make a pool's member: a copy would not carry its data
// disk, and Archil allows a sandbox with a mount hosts of its own.
func (d *Driver) requireRoot(ctx context.Context, name string, sb sandbox) error {
	if len(sb.Mounts) == 0 {
		disk, err := d.ownedDisk(ctx, name, sb)
		if err != nil || disk == "" {
			return err
		}
	}
	return fmt.Errorf("archil: VM %s has a data disk: it can't be committed, copied, or made a pool's member: %w", name, machine.ErrUnsupported)
}
