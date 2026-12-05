// Package daytona is a driver for Daytona (https://daytona.io): sandboxes in
// the cloud, behind Daytona's REST API. It runs on every host OS, because
// the hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox labeled with its pool and its name, and named
// dvm-<pool>--<name> (names.go). A fresh VM is a container sandbox of the
// driver's base, a Daytona snapshot (machine.Config.Base), or of Daytona's
// default snapshot, which is one (ADR 26-12-03-271 §1). The guest's
// operations are command lines over the toolbox's
// sessions, Daytona's in-guest API (guest.go). See DESIGN.md for what this
// first version does not do yet.
package daytona

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("daytona", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// waitLimit bounds each wait for a sandbox to change state.
	waitLimit = 10 * time.Minute
	// commitLimit bounds a commit's wait for its snapshot, which copies
	// the sandbox's filesystem.
	commitLimit = 30 * time.Minute
	// pollEvery is how often a wait reads the sandbox again.
	pollEvery = time.Second
)

// Driver is the daytona driver.
type Driver struct {
	api    *api
	pool   string
	region string
	// base is the Daytona snapshot a fresh VM is made from; empty is
	// Daytona's default, a container.
	base string
	// poll is pollEvery, shorter in a test.
	poll time.Duration
	// followGrace is followGrace, shorter in a test.
	followGrace time.Duration
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs are made from cfg.Base, in the region its configuration
// (cfg.DriverConfig) names, and that calls Daytona with the key cfg.Keys
// answers on each call. It calls nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("daytona", cfg.DriverConfig)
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
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, region: conf.Region, base: cfg.Base, poll: pollEvery, followGrace: followGrace}, nil
}

func (*Driver) Name() string { return "daytona" }

// Capabilities are this first version's: a container sandbox made (fresh,
// or from a committed VM), listed, started,
// stopped, committed, and destroyed, and reached through its toolbox.
// Pause, the egress fence, and the service's URLs are not done yet
// (DESIGN.md).
func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Commit:  true,
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
	}
}

// Check lists the pool's sandboxes, which needs a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.poolLabels())
	return err
}

// Install is not offered: a fresh VM is made from a Daytona snapshot.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: a fresh VM is made from a Daytona snapshot instead: %w", machine.ErrUnsupported)
}

// Create makes the VM's sandbox, which Daytona starts, and stops it unless
// spec.Start asks for it running. A create that fails after the sandbox is
// made deletes it.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.Instance(ctx, spec.Name); err == nil {
		return machine.Instance{}, fmt.Errorf("daytona: VM %s: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	base, labels := d.base, d.labels(spec.Name)
	if spec.From != nil {
		// A VM from a committed one is a sandbox of its snapshot.
		snap, err := d.findCommitted(ctx, spec.From.Name)
		if err != nil {
			return machine.Instance{}, err
		}
		base, labels[labelFrom] = snap.Name, spec.From.Name
	}
	sb, err := d.api.createSandbox(ctx, createSandbox{
		Name:               d.sandboxName(spec.Name),
		Snapshot:           base,
		Labels:             labels,
		Target:             d.region,
		AutoStopInterval:   0,
		AutoPauseInterval:  0,
		AutoDeleteInterval: -1,
	})
	if isConflict(err) {
		return machine.Instance{}, fmt.Errorf("daytona: VM %s: %w", spec.Name, machine.ErrExists)
	}
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: create %s: %w", spec.Name, err)
	}
	// undo deletes the sandbox and waits for it to go: Daytona deletes in
	// the background, and a create that fails leaves nothing listed.
	undo := func(cause error) (machine.Instance, error) {
		ctx := context.WithoutCancel(ctx)
		if err := d.api.deleteSandbox(ctx, sb.ID); err != nil && !isNotFound(err) {
			return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s is left: %w)", cause, sb.ID, err)
		}
		if err := d.waitGone(ctx, sb.ID); err != nil {
			return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", cause, sb.ID, err)
		}
		return machine.Instance{}, cause
	}
	if sb, err = d.waitFor(ctx, sb.ID, stateStarted); err != nil {
		return undo(fmt.Errorf("daytona: create %s: %w", spec.Name, err))
	}
	if sb.Class != classContainer {
		// The base is a snapshot of a Linux VM or of Windows, or Daytona
		// didn't say: a VM is a container sandbox, whose capabilities are
		// the driver's (ADR 26-12-03-271 §1).
		return undo(fmt.Errorf("daytona: create %s: base %q makes a sandbox of class %q, not %s: %w", spec.Name, base, sb.Class, classContainer, machine.ErrUnsupported))
	}
	if spec.Start == nil {
		if err := d.api.stop(ctx, sb.ID, false); err != nil {
			return undo(fmt.Errorf("daytona: create %s: stop: %w", spec.Name, err))
		}
		if sb, err = d.waitFor(ctx, sb.ID, stateStopped); err != nil {
			return undo(fmt.Errorf("daytona: create %s: %w", spec.Name, err))
		}
	}
	return d.instance(sb), nil
}

// refuse refuses what this version's Capabilities do not list, before
// anything is made.
func (d *Driver) refuse(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	caps := d.Capabilities()
	switch {
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return fmt.Errorf("daytona: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("daytona: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("daytona: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("daytona: networks: %w", machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("daytona: an egress fence: %w", machine.ErrUnsupported)
	case spec.Data != nil:
		return fmt.Errorf("daytona: a data volume: %w", machine.ErrUnsupported)
	case spec.Cache != nil:
		return fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
	case spec.Start != nil && spec.Start.GUI:
		return fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
	}
	if len(d.sandboxName(spec.Name)) > maxSandboxName {
		return fmt.Errorf("daytona: VM name %q is too long beside pool %q: a sandbox's name is at most %d characters", spec.Name, d.pool, maxSandboxName)
	}
	return spec.URLs.Check(caps.URLs)
}

// Instance is the pool's VM of a name: the sandbox of its name, labeled as
// the pool's.
func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	sb, err := d.find(ctx, name)
	if errors.Is(err, machine.ErrNotFound) {
		snap, cerr := d.findCommitted(ctx, name)
		if cerr != nil {
			return machine.Instance{}, cerr
		}
		return d.committed(snap), nil
	}
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
}

// findCommitted is the active snapshot of a committed VM, or
// machine.ErrNotFound.
func (d *Driver) findCommitted(ctx context.Context, name string) (snapshot, error) {
	if machine.ValidateName(name) != nil {
		return snapshot{}, fmt.Errorf("daytona: VM %s: %w", name, machine.ErrNotFound)
	}
	snap, ok, err := d.api.snapshotNamed(ctx, d.sandboxName(name))
	switch {
	case err != nil:
		return snapshot{}, err
	case !ok || snap.State != snapshotActive:
		return snapshot{}, fmt.Errorf("daytona: VM %s: %w", name, machine.ErrNotFound)
	}
	return snap, nil
}

// refuseCommitted is machine.ErrCommitted where inst is a committed VM,
// which has no sandbox to run, and err otherwise.
func (d *Driver) refuseCommitted(ctx context.Context, inst machine.Instance, err error) error {
	if !errors.Is(err, machine.ErrNotFound) {
		return err
	}
	if snap, cerr := d.findCommitted(ctx, inst.Name); cerr == nil && (inst.ID == "" || snap.ID == inst.ID) {
		return fmt.Errorf("daytona: VM %s is a snapshot: %w", inst.Name, machine.ErrCommitted)
	}
	return err
}

// find is the sandbox of a VM, or machine.ErrNotFound.
func (d *Driver) find(ctx context.Context, name string) (sandbox, error) {
	if machine.ValidateName(name) != nil {
		return sandbox{}, fmt.Errorf("daytona: VM %s: %w", name, machine.ErrNotFound)
	}
	sb, err := d.api.sandbox(ctx, d.sandboxName(name))
	if isNotFound(err) || err == nil && (!d.ours(sb, name) || sb.State == stateDestroyed) {
		return sandbox{}, fmt.Errorf("daytona: VM %s: %w", name, machine.ErrNotFound)
	}
	return sb, err
}

// findInstance is the sandbox of inst: by its ID where it has one, since
// Daytona's lookup by name lagged a create (a VM made and attached at once
// read not found by its name, seen Dec 4, 2026), and by its name where the
// ID finds none (a committed VM's ID is its snapshot's).
func (d *Driver) findInstance(ctx context.Context, inst machine.Instance) (sandbox, error) {
	if inst.ID != "" && machine.ValidateName(inst.Name) == nil {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && d.ours(sb, inst.Name) && sb.State != stateDestroyed:
			return sb, nil
		case err != nil && !isNotFound(err):
			return sandbox{}, err
		}
	}
	return d.find(ctx, inst.Name)
}

// Instances lists the pool's VMs: its sandboxes, by their labels.
func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	sbs, err := d.api.sandboxes(ctx, d.poolLabels())
	if err != nil {
		return nil, err
	}
	var out []machine.Instance
	for _, sb := range sbs {
		name := sb.Labels[labelInstance]
		if sb.State == stateDestroyed || !d.ours(sb, name) {
			continue
		}
		out = append(out, d.instance(sb))
	}
	// The pool's committed VMs: its active snapshots. One that shares its
	// name with a sandbox is a commit in flight, which only its sandbox
	// stands for.
	snaps, err := d.api.snapshots(ctx, d.sandboxName(""))
	if err != nil {
		return nil, err
	}
	for _, snap := range snaps {
		name := strings.TrimPrefix(snap.Name, d.sandboxName(""))
		if snap.State != snapshotActive || machine.ValidateName(name) != nil ||
			slices.ContainsFunc(out, func(i machine.Instance) bool { return i.Name == name }) {
			continue
		}
		out = append(out, d.committed(snap))
	}
	slices.SortFunc(out, func(a, b machine.Instance) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Destroy deletes the VM's sandbox, and returns once Daytona no longer has
// it. One already gone is not an error.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	sb, err := d.findInstance(ctx, inst)
	if errors.Is(err, machine.ErrNotFound) {
		return d.destroyCommitted(ctx, inst)
	}
	if err != nil {
		return err
	}
	// A snapshot of the name active before the sandbox goes is a Commit
	// that finished, the committed VM, which stays. Anything else is the
	// sandbox's own Commit in flight, which nothing lists, and goes with
	// it, even if it turns active meanwhile, as boxd's does.
	before, ok, err := d.api.snapshotNamed(ctx, d.sandboxName(inst.Name))
	if err != nil {
		return err
	}
	committed := ok && before.State == snapshotActive
	if err := d.api.deleteSandbox(ctx, sb.ID); err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: destroy %s: %w", inst.Name, err)
	}
	if err := d.waitGone(ctx, sb.ID); err != nil {
		return err
	}
	if committed {
		return nil
	}
	snap, ok, err := d.api.snapshotNamed(ctx, d.sandboxName(inst.Name))
	if err != nil || !ok {
		return err
	}
	return d.deleteSnapshot(ctx, inst.Name, snap.ID)
}

// destroyCommitted deletes a committed VM's snapshot, and returns once
// Daytona no longer lists it; one already gone is not an error. A VM made
// from it keeps a filesystem of its own (a sandbox is made from a snapshot,
// not over it; not seen on Daytona).
func (d *Driver) destroyCommitted(ctx context.Context, inst machine.Instance) error {
	// A name no VM can have has no snapshot to delete.
	if valid := machine.ValidateName(inst.Name) == nil; !valid {
		return nil
	}
	snap, ok, err := d.api.snapshotNamed(ctx, d.sandboxName(inst.Name))
	if err != nil || !ok || inst.ID != "" && snap.ID != inst.ID {
		return err
	}
	return d.deleteSnapshot(ctx, inst.Name, snap.ID)
}

// deleteSnapshot deletes a snapshot and waits, up to waitLimit, until the
// listing no longer has it.
func (d *Driver) deleteSnapshot(ctx context.Context, name, id string) error {
	if err := d.api.deleteSnapshot(ctx, id); err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: destroy %s: delete its snapshot: %w", name, err)
	}
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		_, ok, err := d.api.snapshotNamed(ctx, d.sandboxName(name))
		if err != nil || !ok {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: destroy %s: its snapshot is still listed: %w", name, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// Boot starts a stopped VM and returns once Daytona says it runs. A paused
// one is machine.ErrPaused: Start alone resumes it.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	sb, err := d.findInstance(ctx, inst)
	if err != nil {
		return nil, d.refuseCommitted(ctx, inst, err)
	}
	if paused(sb.State) {
		return nil, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrPaused)
	}
	return d.Start(ctx, inst, opts)
}

// Start starts a stopped VM, or resumes a paused one, and returns once
// Daytona says it runs. The machine outlives this process: Daytona holds
// it.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
	}
	sb, err := d.findInstance(ctx, inst)
	if err != nil {
		return nil, d.refuseCommitted(ctx, inst, err)
	}
	if sb.State != stateStarted {
		// A start or resume already under way is waited for, not asked
		// again.
		if !starting[sb.State] {
			if err := d.api.start(ctx, sb.ID); err != nil {
				return nil, fmt.Errorf("daytona: start %s: %w", inst.Name, err)
			}
		}
		if sb, err = d.waitFor(ctx, sb.ID, stateStarted); err != nil {
			return nil, fmt.Errorf("daytona: start %s: %w", inst.Name, err)
		}
	}
	return d.machine(sb), nil
}

// State is the sandbox's power state as Daytona has it: started is running,
// paused or pausing is paused, and anything else is stopped, as a committed
// VM is.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.findInstance(ctx, inst)
	if err != nil {
		// A committed VM reads stopped: it never runs.
		if errors.Is(d.refuseCommitted(ctx, inst, err), machine.ErrCommitted) {
			return machine.StateStopped, nil
		}
		return "", err
	}
	switch {
	case sb.State == stateStarted:
		return machine.StateRunning, nil
	case paused(sb.State):
		return machine.StatePaused, nil
	}
	return machine.StateStopped, nil
}

// Attach is the VM's running machine, machine.ErrNotRunning (a committed
// VM's too), or machine.ErrPaused.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.findInstance(ctx, inst)
	if err != nil {
		// A committed VM is not running, and never will be.
		if err := d.refuseCommitted(ctx, inst, err); errors.Is(err, machine.ErrCommitted) {
			return nil, fmt.Errorf("%w: %w", machine.ErrNotRunning, err)
		}
		return nil, err
	}
	switch {
	case sb.State == stateStarted:
		return d.machine(sb), nil
	case paused(sb.State):
		return nil, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrPaused)
	}
	return nil, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrNotRunning)
}

// starting are the states of a sandbox on its way to started of its own.
var starting = map[string]bool{
	"creating": true, "restoring": true, "starting": true, "resuming": true,
	"pulling_snapshot": true, "pending_build": true, "building_snapshot": true,
}

func paused(state string) bool { return state == statePaused || state == statePausing }

// Commit snapshots the stopped VM's sandbox under its own name
// (dvm-<pool>--<name>), waits for the snapshot to be active, and deletes the
// sandbox: the snapshot is the committed VM, listed, found by its name, and
// what VMs created from it are made of (ADR 26-12-03-271 §3). A running VM
// is refused, and so is a committed one, which has no sandbox.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.findInstance(ctx, inst)
	if err != nil {
		return machine.Instance{}, d.refuseCommitted(ctx, inst, err)
	}
	if sb.State != stateStopped {
		return machine.Instance{}, fmt.Errorf("daytona: commit needs a stopped VM; %s is %s", inst.Name, sb.State)
	}
	name := d.sandboxName(inst.Name)
	// A snapshot of the name already there is a commit of this VM that
	// failed or was given up (one that finished deleted the sandbox): it
	// goes, so this one can take the name.
	if old, ok, err := d.api.snapshotNamed(ctx, name); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", inst.Name, err)
	} else if ok {
		if err := d.deleteSnapshot(ctx, inst.Name, old.ID); err != nil {
			return machine.Instance{}, fmt.Errorf("daytona: commit %s: a failed commit's snapshot: %w", inst.Name, err)
		}
	}
	if err := d.api.snapshotSandbox(ctx, sb.ID, name); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", inst.Name, err)
	}
	snap, err := d.waitSnapshot(ctx, name)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", inst.Name, err)
	}
	// The snapshot is the VM now. A sandbox a delete that fails leaves is
	// removed with it (Destroy).
	if err := d.api.deleteSandbox(ctx, sb.ID); err == nil || isNotFound(err) {
		_ = d.waitGone(ctx, sb.ID)
	}
	return d.committed(snap), nil
}

// waitSnapshot reads the snapshot of name until it is active, and fails on
// an error state or after commitLimit.
func (d *Driver) waitSnapshot(ctx context.Context, name string) (snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, commitLimit)
	defer cancel()
	for {
		snap, ok, err := d.api.snapshotNamed(ctx, name)
		switch {
		case err != nil:
			return snap, err
		case ok && snap.State == snapshotActive:
			return snap, nil
		case ok && (snap.State == "error" || snap.State == "build_failed"):
			return snap, fmt.Errorf("snapshot %s is %s: %s", name, snap.State, snap.ErrorReason)
		}
		select {
		case <-ctx.Done():
			return snap, fmt.Errorf("snapshot %s is still %q, not active: %w", name, snap.State, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// Upgrade is refused: the driver lists no data volume to keep across one.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: an upgrade needs a data volume: %w", machine.ErrUnsupported)
}

// View is unsupported: Daytona shows no guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error {
	return fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
}

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error {
	return fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
}

// Listen is guest.ServicePort on every address of the guest's.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return "tcp:0.0.0.0:" + strconv.FormatUint(uint64(guest.ServicePort), 10), nil
}

// Service gives no URL yet: Capabilities.URLs is never for both scopes
// (DESIGN.md).
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	if _, err := d.findInstance(ctx, inst); err != nil {
		return machine.Service{}, d.refuseCommitted(ctx, inst, err)
	}
	return machine.Service{}, nil
}

// Caches lists none: no cache volume.
func (*Driver) Caches(context.Context) ([]machine.Cache, error) { return nil, nil }

func (*Driver) SaveCache(context.Context, machine.Instance, machine.CacheSave) (machine.Cache, error) {
	return machine.Cache{}, fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
}

func (*Driver) DeleteCache(context.Context, string) error {
	return fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
}

// IssueKey is not done yet. Daytona can make a key that expires and can't
// make keys (POST /api/api-keys, expiresAt and permissions without
// manage:api_keys), reaching the whole organization: ADR 26-12-03-271 §6
// proposes issuing one.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("daytona: issuing keys: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("daytona: it issues no keys: %w", machine.ErrCannotIssue)
}

// instance is a VM as its sandbox reports it.
func (d *Driver) instance(sb sandbox) machine.Instance {
	return machine.Instance{
		ID:      sb.ID,
		Name:    sb.Labels[labelInstance],
		Pool:    d.pool,
		From:    sb.Labels[labelFrom],
		GuestOS: machine.Linux,
		CPUs:    sb.CPU,
		Memory:  sb.MemoryGiB << 30,
		Created: sb.CreatedAt,
	}
}

// committed is a committed VM as its snapshot reports it.
func (d *Driver) committed(snap snapshot) machine.Instance {
	return machine.Instance{
		ID:      snap.ID,
		Name:    strings.TrimPrefix(snap.Name, d.sandboxName("")),
		Pool:    d.pool,
		GuestOS: machine.Linux,
		CPUs:    snap.CPU,
		Memory:  snap.MemoryGiB << 30,
		Created: snap.CreatedAt,
	}
}

// waitFor reads the sandbox until it is in state, and fails on an error
// state, on its going, or after waitLimit.
func (d *Driver) waitFor(ctx context.Context, id, state string) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case err != nil:
			return sb, err
		case sb.State == state:
			return sb, nil
		case sb.State == stateError || sb.State == "build_failed" || sb.State == stateDestroyed:
			return sb, fmt.Errorf("sandbox %s is %s, not %s: %s", id, sb.State, state, sb.ErrorReason)
		}
		select {
		case <-ctx.Done():
			return sb, fmt.Errorf("sandbox %s is still %s, not %s: %w", id, sb.State, state, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// waitGone reads the sandbox until Daytona no longer has it, or reports it
// destroyed, and its listing no longer shows it (api.listed), for up to
// waitLimit: a sandbox read gone may still be listed, and a VM destroyed
// is not listed after.
func (d *Driver) waitGone(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		gone := isNotFound(err) || err == nil && sb.State == stateDestroyed
		switch {
		case err != nil && !isNotFound(err):
			return err
		case gone:
			listed, err := d.api.listed(ctx, id)
			if err != nil {
				return err
			}
			if !listed {
				return nil
			}
			sb.State = "still listed"
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: sandbox %s is still %s: %w", id, sb.State, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}
