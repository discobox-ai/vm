// Package daytona is a driver for Daytona (https://daytona.io): sandboxes in
// the cloud, behind Daytona's REST API. It runs on every host OS, because
// the hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox labeled with its pool and its name, and named
// dvm-<pool>--<name> (names.go). A fresh VM is a sandbox of the driver's
// base, a Daytona snapshot of a Linux VM (machine.Config.Base); with no base
// it is refused, since Daytona's default snapshot is a container. The guest's operations are command lines over the toolbox's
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
	// pollEvery is how often a wait reads the sandbox again.
	pollEvery = time.Second
)

// Driver is the daytona driver.
type Driver struct {
	api    *api
	pool   string
	region string
	// base is the Daytona snapshot a fresh VM is made from; with none, a
	// fresh VM is refused.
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

// Capabilities are this first version's: a Linux VM made, listed, started,
// stopped, and destroyed, and reached through its toolbox. Commit, pause,
// the egress fence, and the service's URLs are not done yet (DESIGN.md).
func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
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
	sb, err := d.api.createSandbox(ctx, createSandbox{
		Name:               d.sandboxName(spec.Name),
		Snapshot:           d.base,
		Labels:             d.labels(spec.Name),
		Target:             d.region,
		CPU:                spec.CPUs,
		MemoryGiB:          gib(spec.Memory),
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
	if sb.Class != classLinuxVM {
		// The base is a snapshot of a container (or of Windows), or Daytona
		// didn't say: a VM is a Linux VM sandbox, with systemd.
		return undo(fmt.Errorf("daytona: create %s: base %q makes a sandbox of class %q, not %s: %w", spec.Name, d.base, sb.Class, classLinuxVM, machine.ErrUnsupported))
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
	case spec.From != nil:
		return fmt.Errorf("daytona: a VM from a committed one: %w", machine.ErrUnsupported)
	case d.base == "":
		// Daytona's default snapshot is a container, with no systemd: a
		// VM is a sandbox of a Linux VM snapshot (ADR 26-12-03-271 §1).
		return fmt.Errorf("daytona: a fresh VM needs a base: set the driver's base (%s) to a Daytona snapshot of a Linux VM with systemd: %w", machine.BaseEnv, machine.ErrUnsupported)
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
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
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
	slices.SortFunc(out, func(a, b machine.Instance) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Destroy deletes the VM's sandbox, and returns once Daytona no longer has
// it. One already gone is not an error.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	sb, err := d.find(ctx, inst.Name)
	if errors.Is(err, machine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := d.api.deleteSandbox(ctx, sb.ID); err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: destroy %s: %w", inst.Name, err)
	}
	return d.waitGone(ctx, sb.ID)
}

// Boot starts a stopped VM and returns once Daytona says it runs. A paused
// one is machine.ErrPaused: Start alone resumes it.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	sb, err := d.find(ctx, inst.Name)
	if err != nil {
		return nil, err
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
	sb, err := d.find(ctx, inst.Name)
	if err != nil {
		return nil, err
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
// paused or pausing is paused, and anything else is stopped.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.find(ctx, inst.Name)
	if err != nil {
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

// Attach is the VM's running machine, machine.ErrNotRunning, or
// machine.ErrPaused.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.find(ctx, inst.Name)
	if err != nil {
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

// Commit is not done yet: Capabilities does not report it (DESIGN.md).
func (*Driver) Commit(context.Context, machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: commit: %w", machine.ErrUnsupported)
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
	if _, err := d.find(ctx, inst.Name); err != nil {
		return machine.Service{}, err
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
// manage:api_keys), reaching the whole organization: ADR 26-12-03-271 §5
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
		GuestOS: machine.Linux,
		CPUs:    sb.CPU,
		Memory:  sb.MemoryGiB << 30,
		Created: sb.CreatedAt,
	}
}

// gib is memory in whole GiB, rounded up, as Daytona takes it; 0 is
// Daytona's default.
func gib(memory uint64) uint64 { return (memory + 1<<30 - 1) >> 30 }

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
// destroyed, for up to waitLimit.
func (d *Driver) waitGone(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case isNotFound(err):
			return nil
		case err != nil:
			return err
		case sb.State == stateDestroyed:
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: sandbox %s is still %s: %w", id, sb.State, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}
