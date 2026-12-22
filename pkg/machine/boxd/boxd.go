// Package boxd is a driver for boxd (https://boxd.sh): Linux microVMs in the
// cloud, reached through boxd's public gRPC API. It runs on every host OS,
// because the hypervisor is not on the host.
//
// boxd has no disk images to hand out, only machines and snapshots of them,
// and keeps no labels on either, so the driver maps the seam's VMs (ADR
// 26-11-03-606) onto their names and keeps nothing on the host (ADR
// 26-10-23-417):
//
//   - A VM is a boxd machine named dvm-<pool>--<name>: fresh, made from
//     the driver's base (machine.Config.Base, or boxd's default image), or
//     restored from a committed VM's snapshot, and powered off in order once
//     made, so its first boot is a cold boot of its disk.
//   - A committed VM is a boxd snapshot (memory and disk) of the guest booted
//     from the committed disk, under the same name, and its machine deleted.
//     A snapshot is whole: no VM restored from one needs it again.
//
// There is no install: a fresh VM starts from boxd's image.
//
// There is no hypervisor socket to the guest, and no disco-vm agent in it.
// The guest's operations (machine.Guest) are boxd's authenticated Exec stream:
// a command through sudo, tar over its stdin and stdout for copies (guest.go).
// The instance's service is reached at its ingress URL, and no guest port is
// dialed. A machine's power is boxd's: a guest that powers itself off from
// inside is left running by boxd, and reads as running until it is stopped.
package boxd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

func init() {
	machine.Register("boxd", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// waitLimit bounds each wait for a machine or snapshot to change state.
	waitLimit = 10 * time.Minute

	// maxMachineName is the longest name a machine can have: it is a DNS
	// label in its proxy's domain.
	maxMachineName = 63
)

// appearLimit bounds the wait for boxd to find a machine it has just made,
// and appearEvery is how often a call boxd answered NotFound is made again
// meanwhile.
var (
	appearLimit = time.Minute
	appearEvery = 250 * time.Millisecond
)

// goneLimit bounds a Destroy's wait for boxd's reads to stop finding what it
// deleted, and goneEvery is how often it reads again.
var (
	goneLimit = time.Minute
	goneEvery = 250 * time.Millisecond
)

// waitEvery is how often a wait for a machine's state asks for it: a boot
// is about a second (2026-11-16, nyc and fra), so a second's poll cost up
// to one again.
var waitEvery = 200 * time.Millisecond

// raceGrace is how long a wait goes on reading a machine whose boot boxd
// refuses, FailedPrecondition, in one state: boxd moved it on and has yet to
// say so. A suspended machine StartVm resumed read suspended, and refused
// ResumeVm "VM is starting", and ran a second later (fra, 2026-11-22).
var raceGrace = 10 * time.Second

// Driver is the boxd driver.
type Driver struct {
	api  *client
	pool string
	// base is the image a fresh VM is made from; empty is boxd's default
	// image (GetConfig).
	base string
	// maxMachines is the key's org's machine limit, as Check (or a create
	// refused at it) last read it; zero until then.
	maxMachines atomic.Int64
	// kind is the key's kind, once Check or an operation that needs it has
	// read it.
	kind kindCache
	// accountInGuest is Config.AccountInGuest: machines are made without
	// boxd's isolated.
	accountInGuest bool
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty),
// on the cluster and in the region its configuration (cfg.DriverConfig)
// names, that
// authenticates with the key cfg.Keys answers on each call. It dials
// nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("boxd", cfg.DriverConfig)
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
	return &Driver{api: newClient(conf, cfg), pool: pool, base: cfg.Base, accountInGuest: conf.AccountInGuest}, nil
}

func (*Driver) Name() string { return "boxd" }

func (d *Driver) Capabilities() machine.Capabilities {
	var maxMachines map[machine.OS]int
	if n := d.maxMachines.Load(); n > 0 {
		// The org's limit counts every machine billed to it, stopped ones
		// and other members' included, and boxd refuses a create past it.
		maxMachines = map[machine.OS]int{machine.Linux: int(n)}
	}
	// Until the kind is known these are a member key's. An org key makes no
	// fenced VM (Create), and neither does accountInGuest, whose machines are
	// on the default network. Only such a machine has the metadata adapter,
	// so only accountInGuest makes one that can run the driver in-machine.
	kind := d.kind.last()
	keys := keyCapabilities
	if kind == kindOrg {
		keys = machine.KeyCapabilities{Mode: machine.KeysNone}
	}
	return machine.Capabilities{
		MaxMachines: maxMachines,
		GuestOS:     []machine.OS{machine.Linux},
		Commit:      true,
		Pause:       true,
		Keys:        keys,
		InMachine:   kind == kindMember && d.accountInGuest,
		EgressTo:    kind == kindMember && !d.accountInGuest,
		// Kill asks boxd to stop the machine and waits for it, for
		// defaultKillLimit at most. The engine waits killMargin longer, so
		// it does not abandon a stop boxd is still carrying out (vm#385),
		// and a Kill that runs out returns its own error.
		KillLimit: defaultKillLimit + killMargin,
		URLs:      urlCapabilities(kind),
	}
}

// urlCapabilities is which URLs a VM made with a key of the kind has. Ingress
// is the default proxy, closed for a VM whose ingress URL is asked off. The
// pool URL is the direct one, on the network a fence puts a VM and its target
// on, and only a fenced VM has a use for it, so an org key gives none.
func urlCapabilities(kind keyKind) machine.URLCapabilities {
	urls := machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLAlways}
	if kind == kindOrg {
		urls.Pool = machine.URLNever
	}
	return urls
}

// Check asks boxd who the key is, at the home endpoint, and reads its org's
// machine limit (Capabilities.MaxMachines) and the key's kind (readKind). With
// a member key it fails when a host-bound secret of the org or of the key's
// owner would reach the driver's machines, since boxd lets a machine reach
// such a secret's hosts whatever its egress allowlist says. boxd does not let
// an org key see the secrets, so with one it passes without knowing whether
// any would (ADR 26-12-22-440 §5). It also finds the region's endpoint, which
// needs the region to be one the key's org has enabled, and lists the
// machines there, so an endpoint that does not answer, or refuses the key,
// fails here rather than at the first create.
func (d *Driver) Check(ctx context.Context) error {
	account, err := d.api.Account()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := account.Whoami(ctx, &boxdapi.WhoamiRequest{}); err != nil {
		return fmt.Errorf("boxd: %s: %w", d.api.addr, err)
	}
	limit, err := d.machineLimit(ctx, account)
	if err != nil {
		return err
	}
	cred, err := d.api.credential(ctx)
	if err != nil {
		return err
	}
	kind, secrets, err := d.readKind(ctx, cred)
	if err != nil {
		return err
	}
	if kind == kindMember {
		if err := hostBoundSecrets(secrets, limit.GetOrgName()); err != nil {
			return err
		}
	}
	api, err := d.api.API(ctx)
	if err != nil {
		return err
	}
	if _, err := api.ListVms(ctx, &boxdapi.ListVmsRequest{}); err != nil {
		return fmt.Errorf("boxd: region %s: %w", d.api.region, err)
	}
	return nil
}

// vmRef is a machine the driver reaches.
type vmRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// prefix starts the name of everything the driver makes for its pool.
func (d *Driver) prefix() string { return machine.ResourcePrefix(namePrefix, d.pool) }

// machineName is a VM's machine, and a committed VM's snapshot.
func (d *Driver) machineName(name string) string { return d.prefix() + name }

// Install is not offered: a fresh VM starts from boxd's image instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("boxd: installs nothing from media; create a fresh VM from its image: %w", machine.ErrUnsupported)
}

// baseImage is the image a fresh VM is made from: the driver's configured
// one, or boxd's default.
func (d *Driver) baseImage(ctx context.Context, api boxdapi.BoxdApiClient) (string, error) {
	if d.base != "" {
		return d.base, nil
	}
	config, err := api.GetConfig(ctx, &boxdapi.GetConfigRequest{})
	if err != nil {
		return "", fmt.Errorf("boxd: read the default image: %w", err)
	}
	if config.GetDefaultImage() == "" {
		return "", fmt.Errorf("boxd: no default image to make a fresh VM from: %w", machine.ErrUnsupported)
	}
	return config.GetDefaultImage(), nil
}

// Create makes the VM's machine: restored from the committed VM's snapshot,
// or made fresh from the driver's image, at the size it asks for, fenced as
// it asks the moment boxd answers, with its default proxy pinned to the
// service port, or closed if its ingress URL is asked off; then
// powered off in order, so its first boot is a cold boot. With spec.Start a
// fresh machine is left running, since the machine CreateVm booted from its
// image is a cold boot already, and a restored one, which resumes its
// snapshot's memory, is powered off as ever and then started, so it boots
// cold too (ADR 26-11-23-458 §2, ADR 26-10-15-851); one that does not
// start is removed. With a member key the machine is private to the key's
// owner; with an org key it is shared with the org, and one boxd does not
// report shared is removed (ADR 26-12-22-440 §2).
//
// The machine is isolated unless the driver has accountInGuest, and one boxd
// does not report isolated is removed (ADR 26-12-17-886 §2). With
// accountInGuest a fence is refused (§5).
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := machine.ValidateName(spec.Name); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start != nil && spec.Start.GUI {
		return machine.Instance{}, fmt.Errorf("boxd: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	name := d.machineName(spec.Name)
	if len(name) > maxMachineName {
		return machine.Instance{}, fmt.Errorf("boxd: VM name %q is too long: its machine %s must be at most %d characters", spec.Name, name, maxMachineName)
	}
	if spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool) {
		return machine.Instance{}, fmt.Errorf("boxd: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	}
	if !d.kind.known() {
		// What Capabilities reports until then is refused with no call made.
		if err := spec.URLs.Check(d.Capabilities().URLs); err != nil {
			return machine.Instance{}, fmt.Errorf("boxd: %w", err)
		}
	}
	if spec.Egress != nil {
		target, err := spec.Egress.Target(d.pool)
		if err != nil {
			return machine.Instance{}, fmt.Errorf("boxd: %w", err)
		}
		spec.Egress = &target
	}
	if spec.Egress != nil && d.accountInGuest {
		return machine.Instance{}, fmt.Errorf("boxd: a VM that reaches one VM alone, with accountInGuest on: its machine would be on the org's default network; use a driver with accountInGuest off: %w", machine.ErrUnsupported)
	}
	restore := spec.From != nil
	cred, kind, err := d.keyKind(ctx)
	if err != nil {
		return machine.Instance{}, err
	}
	// The machine is made with the credential whose kind was read, so a key
	// replaced meanwhile by one of the other kind does not make it. A
	// stand-in token may still be another token by then, so the kind of a
	// token the key source answered is read again below.
	making := withBearer(ctx, cred.bearer)
	made := &maker{cred: cred, kind: kind}
	// Which URLs a machine has depends on the kind, so they are checked by the
	// kind of the key that makes this one, not by the last one read.
	if err := spec.URLs.Check(urlCapabilities(kind)); err != nil {
		return machine.Instance{}, fmt.Errorf("boxd: %w", err)
	}
	if spec.Egress != nil && kind == kindOrg {
		// The capabilities say so too, once the kind is known. The fence is
		// reported with an org key once a run on boxd shows that it holds with
		// one (ADR 26-12-22-440), and none has been made.
		return machine.Instance{}, fmt.Errorf("boxd: a VM that reaches one VM alone, with an org key: it has not been shown on boxd that the fence holds with one; use a member key: %w", machine.ErrUnsupported)
	}
	api, err := d.api.API(ctx)
	if err != nil {
		return machine.Instance{}, err
	}
	// A committed VM holds its name with no machine, which boxd would let a
	// new machine take, so the snapshot of the name is asked for, at once
	// with a restore's own; a machine of the name is boxd's to refuse
	// (taken, below).
	var from *boxdapi.SnapshotInfo
	var fromErr error
	var reading sync.WaitGroup
	if restore {
		// boxd restores only a snapshot: a From that is a machine is no
		// committed VM boxd has.
		reading.Go(func() { from, fromErr = d.snapshotOf(ctx, api, *spec.From) })
	}
	held, err := snapshotNamed(ctx, api, name)
	reading.Wait()
	switch {
	case err != nil:
		return machine.Instance{}, err
	case held.GetStatus() == "ready" || held.GetStatus() == "failed":
		return machine.Instance{}, fmt.Errorf("boxd: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	// A restore of an isolated snapshot is isolated whatever is asked, since
	// boxd's restores are one-way.
	isolated := !d.accountInGuest
	var networks []string
	if spec.Egress != nil {
		if err := joinTarget(ctx, api, *spec.Egress); err != nil {
			return machine.Instance{}, err
		}
		networks = []string{targetNetwork(*spec.Egress)}
	}
	config := &boxdapi.VmConfig{Vcpu: uint32(spec.CPUs), MemoryBytes: spec.Memory}
	var created *boxdapi.CreateVmResponse
	if restore {
		// Not a := of err: the restore's own error below has to reach the
		// check after this branch. A shadowed err there made a refused
		// restore go on as made, with no machine (vm#247).
		if fromErr != nil {
			return machine.Instance{}, fromErr
		}
		if from == nil {
			return machine.Instance{}, fmt.Errorf("boxd: no committed VM %s, a snapshot of that name and ID; commit it first: %w", spec.From.Name, machine.ErrNotFound)
		}
		// By name, as boxd's own restores are: a committed VM's name is
		// its snapshot's, and no second VM of the pool takes it. At the
		// snapshot's size: boxd refuses a restore asked for another
		// (InvalidArgument, fra, 2026-12-01), so a size asked is set once
		// the machine is stopped, below.
		created, err = api.CreateVmFromSnapshot(making, &boxdapi.CreateVmFromSnapshotRequest{
			Snapshot: d.machineName(spec.From.Name), Name: name, Isolated: isolated,
		})
		if isNotFound(err) {
			return machine.Instance{}, fmt.Errorf("boxd: committed VM %s: %w", spec.From.Name, machine.ErrNotFound)
		}
	} else {
		var image string
		image, err = d.baseImage(ctx, api)
		if err != nil {
			return machine.Instance{}, err
		}
		created, err = api.CreateVm(making, &boxdapi.CreateVmRequest{
			Name: name, ImageRef: image, RestartPolicy: "never", Config: config,
			Isolated: isolated, Networks: networks, Shared: kind == kindOrg,
		})
	}
	if err != nil {
		// boxd refuses a name a machine has, CreateVm with
		// FailedPrecondition and a restore with AlreadyExists (2026-11-16),
		// and FailedPrecondition is not that refusal alone, so the machine
		// of the name is looked for on those two only: a create whose answer
		// was lost is never reported as another's name.
		if code := status.Code(err); code == codes.FailedPrecondition || code == codes.AlreadyExists {
			if vm, lookErr := machineNamed(ctx, api, name); lookErr == nil && vm != nil {
				return machine.Instance{}, fmt.Errorf("boxd: a VM named %q: %w", spec.Name, machine.ErrExists)
			}
		}
		if limit, full := d.atLimit(ctx); full {
			return machine.Instance{}, fmt.Errorf("boxd: org %s has %d machines, its limit, stopped ones and every member's counted; destroy one, or have the org's owner ask boxd for more: %w (create %s: %w)",
				limit.GetOrgName(), limit.GetVmCount(), machine.ErrCapacity, name, err)
		}
		return machine.Instance{}, fmt.Errorf("boxd: create %s: %w", name, err)
	}
	vm := created.GetVmId()
	fresh := newlyMade{deadline: time.Now().Add(appearLimit)}
	// Neither create takes an allowlist, and a restore takes no networks, so
	// the machine runs as open as that until these calls: nothing comes first.
	switch {
	case spec.Egress != nil:
		err = fresh.step(ctx, func() error { return fence(ctx, api, vm, *spec.Egress) })
	case restore:
		err = fresh.step(ctx, func() error { return unfence(ctx, api, vm) })
	}
	if isolated {
		// A bare driver's every promise rests on boxd having isolated the
		// machine. One it did not is also why a fence does not read back, so
		// that refusal answers before the fence's error.
		bare := fresh.step(ctx, func() error { return checkIsolated(ctx, api, vm, name) })
		if err == nil || errors.Is(bare, machine.ErrUnsupported) {
			err = bare
		}
	}
	if err == nil && cred.given {
		err = d.checkKind(ctx, cred, kind)
	}
	if err == nil && kind == kindOrg {
		// boxd shares an org key's machines, restored ones too (fra and nyc,
		// 2026-12-22), but does not document it of a restore, which takes no
		// shared field, so both creates are read back.
		err = fresh.step(ctx, func() error { return checkShared(ctx, api, vm) })
	}
	if err == nil {
		err = fresh.step(ctx, func() error { return d.settle(ctx, api, vm) })
	}
	if err == nil {
		err = fresh.step(ctx, func() error {
			_, err := waitVM(ctx, api, vm, "running")
			return err
		})
	}
	if err == nil && spec.URLs.Ingress.Mode == machine.URLOff {
		err = fresh.step(ctx, func() error { return closeProxies(ctx, api, vm) })
	} else if err == nil {
		err = fresh.step(ctx, func() error {
			_, err := pinProxy(ctx, api, vm, guest.ServicePort)
			return err
		})
	}
	if err == nil && (restore || spec.Start == nil) {
		// A snapshot is of a running guest, and a new machine runs. Stop
		// it, so the first boot is a cold boot of its disk. A fresh one
		// asked to start booted cold from its image, and is left running.
		err = fresh.step(ctx, func() error { return powerOff(ctx, api, vm) })
	}
	if err == nil && restore && (spec.CPUs != 0 || spec.Memory != 0) {
		// boxd restored it at the snapshot's size, and resizes only a
		// stopped machine, which a restore now is.
		err = fresh.step(ctx, func() error {
			if _, err := api.ResizeVm(ctx, &boxdapi.ResizeVmRequest{VmId: vm, Vcpu: config.GetVcpu(), MemoryBytes: config.GetMemoryBytes()}); err != nil {
				return fmt.Errorf("boxd: size %s: %w", name, err)
			}
			return nil
		})
	}
	if err != nil {
		if kind == kindOrg && !fresh.seen && isNotFound(err) {
			err = fmt.Errorf("%w (an org key finds only the org's shared machines, so boxd may have made this one private to a person)", err)
		}
		if undo := d.destroyVM(vm, fresh.seen, made); undo != nil {
			err = errors.Join(err, fmt.Errorf("boxd: undo the create of %s: %w", name, undo))
		}
		return machine.Instance{}, err
	}
	info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: vm})
	if err != nil {
		if spec.Start != nil {
			// A machine left running is not left behind unlisted.
			if undo := d.destroyVM(vm, true, made); undo != nil {
				err = errors.Join(err, fmt.Errorf("boxd: undo the create of %s: %w", name, undo))
			}
		}
		return machine.Instance{}, fmt.Errorf("boxd: machine %s: %w", name, err)
	}
	inst := d.instance(info)
	if restore && spec.Start != nil {
		if _, err := d.Start(ctx, inst, *spec.Start); err != nil {
			if undo := d.destroyVM(vm, true, made); undo != nil {
				return machine.Instance{}, fmt.Errorf("boxd: VM %s did not start, and removing it failed, so it may still be there: %w", spec.Name, errors.Join(err, undo))
			}
			return machine.Instance{}, fmt.Errorf("boxd: VM %s did not start, so it was removed: %w", spec.Name, err)
		}
	}
	return inst, nil
}

// checkIsolated is an error for a machine asked to be isolated that boxd does
// not report so.
func checkIsolated(ctx context.Context, api boxdapi.BoxdApiClient, id, name string) error {
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	if err != nil {
		return fmt.Errorf("boxd: machine %s: %w", name, err)
	}
	if !vm.GetIsolated() {
		return fmt.Errorf("boxd: %s was asked to be isolated, and boxd made it without, so its guest would hold the account: %w", name, machine.ErrUnsupported)
	}
	return nil
}

// newlyMade is a machine boxd has just made, which boxd may answer NotFound
// for a moment: right after CreateVm answered, SetAutoSuspendTimeout did
// (region fra, 2026-11-15), and boxd does not say that every call sees a new
// machine at once. Each step of its create is made again while it fails on a
// NotFound, until deadline.
type newlyMade struct {
	deadline time.Time
	// seen is whether a step has succeeded: boxd has shown the machine.
	seen bool
}

// step runs one step of the create, again after a NotFound until the
// deadline. Each step is one that can be made twice.
func (m *newlyMade) step(ctx context.Context, do func() error) error {
	for {
		err := do()
		if err == nil {
			m.seen = true
			return nil
		}
		if !isNotFound(err) || !time.Now().Before(m.deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(appearEvery):
		}
	}
}

// RevokeCredential is ErrUnsupported: the driver mints no credential.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("boxd: no credential to revoke: %w", machine.ErrUnsupported)
}

// Report is empty: boxd's image boots systemd as its PID 1, under nothing of
// boxd's that reports on it.
func (*Driver) Report(context.Context, machine.Instance) (machine.Report, error) {
	return machine.Report{}, nil
}

// settle turns off boxd's idle timers. A guest reached only through Exec looks
// idle to boxd, and a machine suspended or hibernated under a running instance
// would look to the engine like a hung guest.
func (d *Driver) settle(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	if _, err := api.SetAutoSuspendTimeout(ctx, &boxdapi.SetAutoSuspendTimeoutRequest{VmId: vm}); err != nil {
		return fmt.Errorf("boxd: disable auto-suspend on %s: %w", vm, err)
	}
	if _, err := api.SetAutoHibernateTimeout(ctx, &boxdapi.SetAutoHibernateTimeoutRequest{VmId: vm}); err != nil {
		return fmt.Errorf("boxd: disable auto-hibernate on %s: %w", vm, err)
	}
	return nil
}

// heldPaused reports a status of a machine boxd holds paused: suspended or
// in standby, its memory kept, or hibernated, its memory on disk. Start
// resumes or wakes it (untilRunning); nothing else does.
func heldPaused(status string) bool {
	return status == "suspended" || status == "standby" || status == "hibernated"
}

// Start is Boot, since boxd owns the machine, whatever process started it,
// but for a machine boxd holds paused, which it resumes rather than refuse.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.boot(ctx, inst, opts)
}

// Boot boots the stopped machine; one boxd holds paused is
// machine.ErrPaused.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	state, err := d.State(ctx, inst)
	if err != nil {
		return nil, err
	}
	if state == machine.StatePaused {
		return nil, fmt.Errorf("boxd: %s: %w", inst.Name, machine.ErrPaused)
	}
	return d.boot(ctx, inst, opts)
}

func (d *Driver) boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("boxd: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	api, err := d.api.API(ctx)
	if err != nil {
		return nil, err
	}
	// The fence is read from the machine, never from inst, which may be from
	// a list, and a list reports none (ADR 26-12-22-165).
	fenced, err := vmNow(ctx, api, inst.ID)
	if err != nil {
		return nil, d.refuseCommitted(ctx, api, inst, fmt.Errorf("boxd: the fence of %s: %w", inst.Name, err))
	}
	switch egress := egressOf(fenced); {
	case egress == nil:
	case egress.Instance != "":
		// A target made again under its name is a new machine, on no network
		// of the fence's. One that is gone, or that can't be joined, leaves
		// the VM reaching nothing, as a stopped one does.
		err := joinTarget(ctx, api, *egress)
		if err != nil && !errors.Is(err, machine.ErrNotFound) && !errors.Is(err, machine.ErrUnsupported) && !errors.Is(err, errUnfinished) {
			return nil, err
		}
	default:
		if err := cutShort(fenced, inst.Name); err != nil {
			return nil, err
		}
	}
	ref := vmRef{ID: inst.ID, Name: d.machineName(inst.Name)}
	// The expected machine is stopped, at the size it asks for, so StartVm
	// is asked next, with nothing but the fence read before it. boxd answers it OK for a
	// machine starting or running too, and resumes a suspended one; a
	// machine in any other state is seen, and booted, by the wait.
	if _, err := api.StartVm(ctx, &boxdapi.StartVmRequest{VmId: ref.ID}); err != nil {
		err = d.refuseCommitted(ctx, api, inst, fmt.Errorf("boxd: boot %s: %w", ref.Name, err))
		if errors.Is(err, machine.ErrCommitted) || isNotFound(err) {
			return nil, err
		}
	}
	// Running is boxd's word, and the boot's end: nothing in the guest is
	// waited for. boxd holds an Exec sent while the guest boots until it
	// answers, and one that does not reach it is machine.ErrUnreachable,
	// which the engine tries again.
	if err := untilRunning(ctx, api, ref, inst); err != nil {
		return nil, err
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "boxd: %s (%s) is running\n", ref.Name, ref.ID)
	}
	return newVM(api, ref), nil
}

// untilRunning polls a machine Boot has asked StartVm of until boxd says it
// runs, and boots it from whatever else it finds: a stop still settling (a
// `disco-vm stop` a moment ago) is waited out and what it leaves started, a
// suspended machine resumed, a hibernated one woken. A machine that stops
// once it has been seen coming up ends the wait: a concurrent stop, or the
// guest's own power-off, is not undone.
//
// A machine at another size than inst asks (zero asks for none) is resized
// once, stopped first, since boxd resizes only a stopped machine: before its
// start where the wait finds it stopped, and otherwise, where this Boot's
// StartVm started it at its old size, by flushing its writes and stopping it
// mid-boot, then starting it again. One already running when the wait first
// sees it is left at its size, as a machine Boot did not start.
//
// boxd refuses a call that boots a machine (StartVm, ResumeVm, WakeVm) with
// FailedPrecondition when the machine has moved on since it was read, as a
// suspended machine StartVm is already resuming does ("VM is starting (must
// be suspended to resume)"). The wait reads it again rather than failing,
// and fails once boxd has refused it so in one state for raceGrace. A
// refused StopVm, the resize's, is no race: it fails the wait at once.
func untilRunning(ctx context.Context, api boxdapi.BoxdApiClient, ref vmRef, inst machine.Instance) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	cpus, memory := uint32(inst.CPUs), inst.Memory
	last := ""
	// ranBefore: the wait first found the machine running, so Boot did not
	// start it. up: the wait has seen it come up since it was last started.
	// resized: its one resize has begun. stopped: the wait stopped it
	// itself, to resize it.
	first, ranBefore, up, resized, stopped := true, false, false, false, false
	// refusedIn is the state the machine read as when boxd refused,
	// FailedPrecondition, the call that boots it from there, and refusedAt
	// when it first did: the refusals are a race until raceGrace has passed
	// with the machine still reading so.
	refusedIn, refusedAt := "", time.Time{}
	for {
		info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: ref.ID})
		if isNotFound(err) {
			return fmt.Errorf("boxd: machine %s is gone: %w", ref.Name, err)
		}
		if err == nil {
			last = info.GetStatus()
			if first {
				ranBefore, first = last == "running", false
			}
			if last != refusedIn {
				refusedIn, refusedAt = "", time.Time{}
			}
			booting := false
			resize := !resized && ((cpus != 0 && cpus != info.GetVcpu()) || (memory != 0 && memory != info.GetMemoryBytes()))
			switch last {
			case "running", "starting":
				if stopped {
					// The wait's own stop has not shown yet: boxd's stop
					// settles after StopVm answers.
					break
				}
				if resize && !ranBefore {
					// This Boot's StartVm started it at its old size.
					resized, stopped = true, true
					if err := syncDisks(ctx, api, ref.ID); err != nil {
						return fmt.Errorf("boxd: resize %s: %w", ref.Name, err)
					}
					_, err = api.StopVm(ctx, &boxdapi.StopVmRequest{VmId: ref.ID})
					break
				}
				if last == "running" {
					return nil
				}
				up = true
			case "stopping":
				if up && !stopped {
					return fmt.Errorf("boxd: machine %s stopped before it ran", ref.Name)
				}
			case "stopped":
				if up && !stopped {
					return fmt.Errorf("boxd: machine %s stopped before it ran", ref.Name)
				}
				if resize || stopped {
					resized = true
					if _, err := api.ResizeVm(ctx, &boxdapi.ResizeVmRequest{VmId: ref.ID, Vcpu: cpus, MemoryBytes: memory}); err != nil {
						return fmt.Errorf("boxd: resize %s: %w", ref.Name, err)
					}
				}
				up, stopped, booting = false, false, true
				_, err = api.StartVm(ctx, &boxdapi.StartVmRequest{VmId: ref.ID})
			case "standby", "suspended":
				booting = true
				_, err = api.ResumeVm(ctx, &boxdapi.ResumeVmRequest{VmId: ref.ID})
			case "hibernated":
				booting = true
				_, err = api.WakeVm(ctx, &boxdapi.WakeVmRequest{VmId: ref.ID})
			default:
				return fmt.Errorf("boxd: machine %s is %s", ref.Name, last)
			}
			switch {
			case err == nil:
			case booting && status.Code(err) == codes.FailedPrecondition && (refusedIn != last || time.Since(refusedAt) < raceGrace):
				// boxd moved the machine on between the read and the call
				// (its own resume of a machine StartVm resumed): a read to
				// come says where it went.
				if refusedIn != last {
					refusedIn, refusedAt = last, time.Now()
				}
			default:
				return fmt.Errorf("boxd: boot %s, which is %s: %w", ref.Name, last, err)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boxd: machine %s is %q, waiting for it to run: %w", ref.Name, last, ctx.Err())
		case <-time.After(waitEvery):
		}
	}
}

// State is boxd's, as Attach reads it: a machine suspended, in standby, or
// hibernated is paused (the driver turns boxd's idle timers off, so only
// someone else's SuspendVm leaves one so); running or starting is running;
// anything else is stopped.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	_, err := d.Attach(ctx, inst)
	switch {
	case err == nil:
		return machine.StateRunning, nil
	case errors.Is(err, machine.ErrPaused):
		return machine.StatePaused, nil
	case errors.Is(err, machine.ErrNotRunning):
		return machine.StateStopped, nil
	default:
		return "", err
	}
}

// Attach finds the instance's machine through the API, as any process can.
// Its state is boxd's: a guest that powered itself off from inside is left
// running by boxd, and reads as running until `disco-vm stop`.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	api, err := d.api.API(ctx)
	if err != nil {
		return nil, err
	}
	ref := vmRef{ID: inst.ID, Name: d.machineName(inst.Name)}
	info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: ref.ID})
	switch {
	case isNotFound(err):
		return nil, fmt.Errorf("boxd: machine %s is gone: %w", ref.Name, machine.ErrNotRunning)
	case err != nil:
		// A committed VM's ID is its snapshot's (a failed snapshot listed
		// in its place's too), which GetVm need not answer NotFound for: it
		// has no machine, so it is not running, whatever boxd says of the ID.
		if snap, snapErr := snapshotNamed(ctx, api, ref.Name); snapErr == nil && snap != nil && snap.GetSnapshotId() == inst.ID {
			return nil, fmt.Errorf("boxd: %s is a snapshot: %w", inst.Name, machine.ErrNotRunning)
		}
		return nil, fmt.Errorf("boxd: machine %s: %w", ref.Name, err)
	}
	switch state := info.GetStatus(); {
	case state == "running" || state == "starting":
		return newVM(api, ref), nil
	case heldPaused(state):
		return nil, fmt.Errorf("boxd: machine %s is %s: %w", ref.Name, state, machine.ErrPaused)
	default:
		return nil, fmt.Errorf("boxd: machine %s is %s: %w", ref.Name, state, machine.ErrNotRunning)
	}
}

// Commit boots the stopped VM from its disk, snapshots it under its name,
// and deletes the machine: a boxd snapshot can only be taken of a running
// machine. The snapshot's disk is the one the guest flushed at its last
// orderly shutdown. A VM whose create was cut short is refused, as Start
// refuses it, since its guest would boot open.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	api, err := d.api.API(ctx)
	if err != nil {
		return machine.Instance{}, err
	}
	ref := vmRef{ID: inst.ID, Name: d.machineName(inst.Name)}
	info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: ref.ID})
	if err != nil {
		return machine.Instance{}, d.refuseCommitted(ctx, api, inst, fmt.Errorf("boxd: machine %s: %w", ref.Name, err))
	}
	if info.GetStatus() != "stopped" {
		return machine.Instance{}, fmt.Errorf("boxd: commit needs a stopped machine; %s is %s", ref.Name, info.GetStatus())
	}
	if err := cutShort(info, inst.Name); err != nil {
		return machine.Instance{}, err
	}
	if err := markCopies(ctx, api, info); err != nil {
		return machine.Instance{}, err
	}
	if _, err := api.StartVm(ctx, &boxdapi.StartVmRequest{VmId: ref.ID}); err != nil {
		return machine.Instance{}, fmt.Errorf("boxd: start %s: %w", ref.Name, err)
	}
	if _, err := waitVM(ctx, api, ref.ID, "running"); err != nil {
		return machine.Instance{}, err
	}
	if err := waitGuest(ctx, api, ref.ID); err != nil {
		return machine.Instance{}, err
	}
	// Again, from what boxd has now: a create fenced to this VM, which writes
	// its networks whole (joinTarget), may have dropped the mark meanwhile.
	if info, err = api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: ref.ID}); err != nil {
		return machine.Instance{}, fmt.Errorf("boxd: machine %s: %w", ref.Name, err)
	}
	if err := markCopies(ctx, api, info); err != nil {
		return machine.Instance{}, err
	}
	created, err := api.CreateSnapshot(ctx, &boxdapi.CreateSnapshotRequest{Vm: ref.ID, Name: ref.Name})
	if err != nil {
		return machine.Instance{}, fmt.Errorf("boxd: snapshot %s: %w", ref.Name, err)
	}
	snap, err := waitSnapshot(ctx, api, ref.Name, created.GetVersion())
	if err != nil {
		return machine.Instance{}, err
	}
	// The snapshot is the VM now. A machine left by a delete that fails is
	// removed with it (Destroy).
	_ = d.destroyVM(ref.ID, true, nil)
	return d.committed(snap), nil
}

// Destroy removes a VM's machine, or a committed VM's snapshot (or a failed
// one listed in its place) and any machine of its name a Commit left. A
// machine restored from the snapshot has a disk of its own, and outlives it.
//
// A machine's Destroy takes the snapshot of its name with it unless that was
// ready before the machine was destroyed: that one is a Commit that
// finished, the committed VM, which stays, even for a caller still holding
// the machine. Anything else is the machine's own Commit in flight, which
// nothing lists: a pending or failed snapshot is deleted first, since boxd
// makes a pending one ready once its machine is destroyed, and one that
// appears while the machine is destroyed is deleted after. A Commit racing
// its own VM's Destroy fails, or, in the moment between its snapshot's
// ready and the delete, reports a VM the Destroy has removed.
//
// Destroy returns once none of the reads Instance makes finds what it
// removed (untilGone).
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	api, err := d.api.API(ctx)
	if err != nil {
		return err
	}
	name := d.machineName(inst.Name)
	before, err := d.snapshotFound(ctx, api, name)
	if err != nil {
		return err
	}
	if before != nil && before.GetSnapshotId() == inst.ID {
		listed, err := api.ListVms(ctx, &boxdapi.ListVmsRequest{})
		if err != nil {
			return fmt.Errorf("boxd: list machines: %w", err)
		}
		var left []string
		for _, vm := range listed.GetVms() {
			if vm.GetName() == name {
				left = append(left, vm.GetVmId())
			}
		}
		// Instance would find a machine that only GetVm finds.
		vm, err := machineNamed(ctx, api, name)
		if err != nil {
			return err
		}
		if vm != nil && !slices.Contains(left, vm.GetVmId()) {
			left = append(left, vm.GetVmId())
		}
		for _, id := range left {
			if err := removeMachine(ctx, api, name, id); err != nil {
				return err
			}
		}
		return d.deleteSnapshot(ctx, api, before)
	}
	finished := before.GetStatus() == "ready"
	if before != nil && !finished {
		if err := d.deleteSnapshot(ctx, api, before); err != nil {
			return err
		}
	}
	if err := removeMachine(ctx, api, name, inst.ID); err != nil {
		return err
	}
	if finished {
		return nil
	}
	after, err := d.snapshotFound(ctx, api, name)
	if err != nil || after == nil {
		return err
	}
	return d.deleteSnapshot(ctx, api, after)
}

// snapshotFound is boxd's snapshot of a name, whatever its status, as
// snapshotNamed reads it, or else as ListSnapshots lists it: a Destroy that
// took a wrong NotFound for no snapshot would leave a committed VM, or
// delete a finished Commit's as its machine's.
func (d *Driver) snapshotFound(ctx context.Context, api boxdapi.BoxdApiClient, name string) (*boxdapi.SnapshotInfo, error) {
	snap, err := snapshotNamed(ctx, api, name)
	if err != nil || snap != nil {
		return snap, err
	}
	snaps, err := d.snapshots(ctx, api)
	if err != nil {
		return nil, err
	}
	for _, snap := range snaps {
		if snap.GetName() == name {
			return snap, nil
		}
	}
	return nil, nil
}

// deleteSnapshot deletes a snapshot, and waits until neither GetSnapshot nor
// ListSnapshots finds it; one already gone is not an error. It is deleted and
// looked for by its ID, so that another taken under its name meanwhile is
// neither deleted nor waited for.
func (d *Driver) deleteSnapshot(ctx context.Context, api boxdapi.BoxdApiClient, snap *boxdapi.SnapshotInfo) error {
	name, id := snap.GetName(), snap.GetSnapshotId()
	return untilGone(ctx, fmt.Sprintf("snapshot %s (%s)", name, id), func(ctx context.Context) error {
		_, err := api.DeleteSnapshot(ctx, &boxdapi.DeleteSnapshotRequest{Name: id})
		return err
	}, func(ctx context.Context) (bool, error) {
		got, err := snapshotNamed(ctx, api, name)
		if err != nil || got.GetSnapshotId() == id {
			return true, err
		}
		snaps, err := d.snapshots(ctx, api)
		return slices.ContainsFunc(snaps, func(s *boxdapi.SnapshotInfo) bool { return s.GetSnapshotId() == id }), err
	})
}

// removeMachine destroys the machine of a name and ID, and waits until
// neither GetVm nor ListVms finds it, or finds it destroying; one already
// gone is not an error.
func removeMachine(ctx context.Context, api boxdapi.BoxdApiClient, name, id string) error {
	return untilGone(ctx, fmt.Sprintf("machine %s (%s)", name, id), func(ctx context.Context) error {
		_, err := api.DestroyVm(ctx, &boxdapi.DestroyVmRequest{VmId: id})
		return err
	}, func(ctx context.Context) (bool, error) {
		vm, err := machineNamed(ctx, api, name)
		if err != nil || vm.GetVmId() == id {
			return true, err
		}
		state, err := listedState(ctx, api, id)
		return state != "" && state != "destroying", err
	})
}

// untilGone removes something of boxd's, and returns once found no longer
// finds it, or fails after goneLimit, naming it. boxd's answer to the removal
// is not enough: a committed VM was once still found just after its Destroy
// (nyc, 2026-12-22, vm#409), whether because a read lagged the delete or
// because the delete was never made is not known. A removal answered
// NotFound is made again while found still finds it, since boxd has answered
// NotFound for a machine that was there; one answered OK is not.
func untilGone(ctx context.Context, what string, remove func(context.Context) error, found func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, goneLimit)
	defer cancel()
	for removed := false; ; {
		if !removed {
			err := remove(ctx)
			if err != nil && !isNotFound(err) {
				return fmt.Errorf("boxd: remove %s: %w", what, err)
			}
			removed = err == nil
		}
		there, err := found(ctx)
		switch {
		case err != nil:
			return fmt.Errorf("boxd: %s may be left: %w", what, err)
		case !there:
			return nil
		}
		select {
		case <-ctx.Done():
			if !removed {
				return fmt.Errorf("boxd: %s is left: boxd answers NotFound to its removal, and still finds it: %w", what, ctx.Err())
			}
			return fmt.Errorf("boxd: %s was removed, and boxd still finds it: %w", what, ctx.Err())
		case <-time.After(goneEvery):
		}
	}
}

// waitSnapshot waits until a snapshot can be restored. One that is gone once
// boxd has answered for it was deleted (a Destroy of its machine), and the
// wait fails.
func waitSnapshot(ctx context.Context, api boxdapi.BoxdApiClient, name string, version uint64) (*boxdapi.SnapshotInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	seen := false
	for {
		got, err := api.GetSnapshot(ctx, &boxdapi.GetSnapshotRequest{Name: name})
		switch {
		case isNotFound(err) && seen:
			return nil, fmt.Errorf("boxd: snapshot %s was deleted", name)
		case err == nil:
			seen = true
		case !isNotFound(err):
			return nil, fmt.Errorf("boxd: snapshot %s: %w", name, err)
		}
		info := got.GetSnapshot()
		switch {
		case info.GetStatus() == "failed":
			return nil, fmt.Errorf("boxd: snapshot %s failed", name)
		case info.GetStatus() == "ready" && info.GetVersion() >= version:
			return info, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("boxd: snapshot %s is still %q: %w", name, info.GetStatus(), ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// powerOff stops a new machine in its first boot: once systemd has finished
// starting it (waitGuest), its writes flushed (syncDisks), then StopVm, and
// the wait until boxd says it stopped, so the disk a VM's first start boots
// is one its first boot finished writing. A guest that cannot be asked to
// flush is still stopped, so it costs nothing, but powerOff fails: a disk cut
// off mid-write is not one to boot clones from, which is the rule a snapshot
// follows too.
func powerOff(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	ready, cancel := context.WithTimeout(ctx, 2*time.Minute)
	flushed := waitGuest(ready, api, vm)
	cancel()
	if flushed != nil {
		flushed = fmt.Errorf("boxd: flush %s: %w", vm, flushed)
	} else {
		flushed = syncDisks(ctx, api, vm)
	}
	if _, err := api.StopVm(ctx, &boxdapi.StopVmRequest{VmId: vm}); err != nil && !isNotFound(err) {
		return errors.Join(flushed, fmt.Errorf("boxd: stop %s: %w", vm, err))
	}
	if _, err := waitVM(ctx, api, vm, "stopped"); err != nil {
		return errors.Join(flushed, err)
	}
	return flushed
}

// syncDisks flushes the guest's writes to its disk, once boxd's Exec reaches
// it. boxd does not say whether StopVm shuts a guest down in order or cuts
// its power, so every stop that keeps the disk (Shutdown, a cold clone's)
// flushes it first. It waits for nothing else in the guest: a stop just after
// a start (which returns once the machine runs) flushes what the boot has
// written so far.
func syncDisks(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	ready, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err := machine.UntilReachable(ready, func() error {
		return runAsRoot(ready, api, vm, machine.ExecRequest{Argv: []string{"sync"}})
	})
	if err != nil {
		return fmt.Errorf("boxd: flush %s: %w", vm, err)
	}
	return nil
}

// destroyVM destroys a machine the driver made and will not hand out, and
// fails, naming it, if the machine may be left. boxd's NotFound is not proof
// that a machine is gone, since boxd has answered it for a machine it had just
// made: a machine DestroyVm does not find is gone only once ListVms does not
// list it either (or lists it destroying), and a machine no call has found yet
// (seen false) is waited for until appearLimit.
//
// Neither answer is proof to a key that replaced the one the machine was made
// with, since an org key finds no private machine and a person's finds no
// other person's. So a machine is destroyed as its maker, by, and by the
// current key only once boxd takes the maker's token no more. A token the key
// source answered may stand for another by now, so its kind is read again.
// One of the same kind and another person's cannot be told apart, and a
// machine it does not find is taken as gone. A nil by is the current key.
func (d *Driver) destroyVM(vm string, seen bool, by *maker) error {
	current, cancel := context.WithTimeout(context.Background(), appearLimit)
	defer cancel()
	api, err := d.api.API(current)
	if err != nil {
		return fmt.Errorf("boxd: machine %s is left: %w", vm, err)
	}
	ctx, asMaker, refused := current, by != nil && !by.cred.given, false
	if asMaker {
		ctx = withBearer(current, by.cred.bearer)
	}
	for {
		_, err := api.DestroyVm(ctx, &boxdapi.DestroyVmRequest{VmId: vm})
		switch {
		case err == nil:
			return nil
		case asMaker && errors.Is(err, machine.ErrUnauthorized):
			ctx, asMaker, refused = current, false, true
			continue
		case !isNotFound(err):
			return fmt.Errorf("boxd: machine %s is left: destroy: %w", vm, err)
		}
		state, err := listedState(ctx, api, vm)
		switch {
		case err != nil:
			return fmt.Errorf("boxd: machine %s may be left: %w", vm, err)
		case state == "destroying":
			return nil
		case state == "" && seen && refused:
			return fmt.Errorf("boxd: machine %s may be left: boxd refuses the token that made it, and the current key does not find it", vm)
		case state == "" && seen && by != nil && by.cred.given:
			// The key source may have answered another token since.
			now, err := d.api.credential(ctx)
			if err == nil {
				err = d.checkKind(ctx, now, by.kind)
			}
			if err != nil {
				return fmt.Errorf("boxd: machine %s may be left: the current key does not find it: %w", vm, err)
			}
			return nil
		case state == "" && seen:
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boxd: machine %s may be left: boxd answers NotFound to its destroy, and lists it %q: %w", vm, state, ctx.Err())
		case <-time.After(appearEvery):
		}
	}
}

// maker is the credential a machine was made with, and its kind then.
type maker struct {
	cred credential
	kind keyKind
}

// listedState is the state ListVms lists a machine in, or "" for none.
func listedState(ctx context.Context, api boxdapi.BoxdApiClient, vm string) (string, error) {
	listed, err := api.ListVms(ctx, &boxdapi.ListVmsRequest{})
	if err != nil {
		return "", fmt.Errorf("boxd: list machines: %w", err)
	}
	for _, v := range listed.GetVms() {
		if v.GetVmId() == vm {
			return v.GetStatus(), nil
		}
	}
	return "", nil
}

// waitVM polls until the machine reaches one of the given states, and fails
// on a state it cannot leave.
func waitVM(ctx context.Context, api boxdapi.BoxdApiClient, vm string, want ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	last := ""
	for {
		info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: vm})
		switch {
		case isNotFound(err):
			return "", fmt.Errorf("boxd: machine %s is gone: %w", vm, err)
		case err == nil:
			last = info.GetStatus()
			if slices.Contains(want, last) {
				return last, nil
			}
			if last == "failed" || last == "destroying" {
				return last, fmt.Errorf("boxd: machine %s is %s", vm, last)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("boxd: machine %s is %q, waiting for %v: %w", vm, last, want, ctx.Err())
		case <-time.After(waitEvery):
		}
	}
}

// run runs a shell command in the machine, as boxd's own user, and returns its
// combined output.
func run(ctx context.Context, api boxdapi.BoxdApiClient, vm, command string) (string, int32, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := api.Exec(ctx)
	if err != nil {
		return "", -1, err
	}
	if err := stream.Send(&boxdapi.ExecChunk{VmId: vm, Command: command}); err != nil {
		return "", -1, err
	}
	if err := stream.CloseSend(); err != nil {
		return "", -1, err
	}
	var out bytes.Buffer
	var code int32
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out.String(), code, nil
		}
		if err != nil {
			return out.String(), -1, err
		}
		out.Write(msg.GetData())
		if msg.GetExitCode() != 0 {
			code = msg.GetExitCode()
		}
	}
}
