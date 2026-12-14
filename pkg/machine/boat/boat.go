// Package boat is a driver for Boat (https://boat.dev): Linux VMs as Boat's
// persistent Ubuntu sandboxes, behind its REST API
// (https://boat.dev/api/v1). It runs on every host OS, because the
// hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox labeled with its pool and its name, a fresh one
// named dvm-<pool>--<name> (names.go). A fresh VM is a sandbox of Boat's Ubuntu.
// Boat boots it with systemd as PID 1, so the driver runs nothing in it to
// supervise the guest. The guest's operations are SSH sessions, as a key of
// the driver's own that it installs at every start (guest.go, ssh.go, ADR
// 26-12-08-916). See DESIGN.md for what Boat does not offer.
package boat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("boat", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// waitLimit bounds each wait for a sandbox to change state.
	waitLimit = 10 * time.Minute
	// killMargin is how much longer than a Kill's own bound, waitLimit,
	// the engine waits for it (Capabilities.KillLimit).
	killMargin = time.Minute
	// pollEvery is how often a wait reads the sandbox again.
	pollEvery = time.Second
	// listLimit bounds a wait for Boat's listing to catch up with a create
	// or a delete.
	listLimit = 2 * time.Minute
)

// Driver is the boat driver.
type Driver struct {
	api  *api
	pool string
	// key is the driver's own SSH key, which it installs on every sandbox
	// it starts or attaches to.
	key *sshKey
	// dial opens the connection to a sandbox's SSH server; a test points it
	// at its own.
	dial dialFunc
	// poll is pollEvery, shorter in a test.
	poll time.Duration
	// fences is Config.NetworkControls: the driver holds egress fences, as
	// Boat's network policy.
	fences bool
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// that calls Boat with the key cfg.Keys answers on each call, and reaches
// its guests with an SSH key made here, in memory. It calls nothing until
// it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("boat", cfg.DriverConfig)
	if err != nil {
		return nil, err
	}
	conf, err := decode(config)
	if err != nil {
		return nil, err
	}
	if cfg.Base != "" && cfg.Base != Base {
		return nil, fmt.Errorf("boat: a base of %q: a fresh VM is Boat's Ubuntu (%s): %w", cfg.Base, Base, machine.ErrUnsupported)
	}
	key, err := newSSHKey()
	if err != nil {
		return nil, err
	}
	pool := cfg.Pool
	if pool == "" {
		pool = machine.DefaultPool
	}
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, key: key, dial: tcpDial(cfg.Dialer()), poll: pollEvery, fences: conf.fences()}, nil
}

func (*Driver) Name() string { return "boat" }

func (d *Driver) Capabilities() machine.Capabilities {
	caps := machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// A committed VM is a fork of its stopped sandbox, and a copy a
		// fork of that (Commit).
		Commit: true,
		// The service is at its port's hosted URL, which answers only the
		// port's token, in the URL: the same for every caller and call, with
		// no expiry, and revoked by no handle (Service; ADR 26-12-08-916).
		// Sandboxes have no path to each other's services, so a peer
		// reaches one there too.
		URLs: machine.URLCapabilities{Ingress: machine.URLAlways, Pool: machine.URLAlways, Credential: true, Shared: true},
		// Kill asks Boat for its forced stop and waits for the sandbox to
		// stop, all within waitLimit. How long Boat's stop takes has not been
		// measured; archil's regularly takes more than the engine's default
		// minute (vm#385). The engine waits killMargin longer than Kill's
		// bound, so a Kill that runs out of time returns its own error,
		// naming the state Boat last reported.
		KillLimit: waitLimit + killMargin,
	}
	// Boat's network policy, outside the VM: deny for nothing, allow for a
	// list. Not close-dns: under an allow list of addresses alone, the
	// guest still resolves any name (seen Dec 9, 2026).
	if d.fences {
		caps.Egress = []machine.EgressFence{machine.EgressNone, machine.EgressAllow}
	}
	return caps
}

// Check lists the pool's sandboxes, which needs a key, and asks Boat
// whether the account may start a sandbox now, so a plan that refuses every
// start fails here rather than at the first create. A scoped key may lack
// account.read, which the limits need (403 api_key_action_forbidden,
// seen live Dec 9, 2026, on a key issued without account rights): the
// listing has shown the key works, so the limits go unread and a plan that
// refuses starts fails at the first create instead.
//
// Boat caps the sandboxes an account runs at once (maxActiveSandboxes, 2 on
// a trial), and refuses a create, a resume or a fork past it with 429
// limit_reached, which is machine.ErrCapacity. It is not reported as
// Capabilities.MaxRunning: a create on Boat runs its sandbox before Create
// stops it, so a create needs a free slot too, which MaxRunning does not
// allow for; and the cap is the account's, shared by every pool.
func (d *Driver) Check(ctx context.Context) error {
	if _, err := d.api.sandboxes(ctx, d.poolLabels("")); err != nil {
		return err
	}
	l, err := d.api.limits(ctx)
	if _, code := statusOf(err); code == codeActionForbidden {
		return nil
	}
	if err != nil {
		return fmt.Errorf("boat: the account's limits: %w", err)
	}
	// An account running as many sandboxes as it may is working: a create
	// is ErrCapacity until one stops.
	// One blocked for billing (checkoutRequired) fails, at the cap or not.
	atCap := l.MaxActiveSandboxes > 0 && l.ActiveSandboxes >= l.MaxActiveSandboxes && !l.CheckoutRequired
	if !l.CanStart && !atCap {
		reason := "no reason given"
		if l.StartBlockedReason != nil && *l.StartBlockedReason != "" {
			reason = *l.StartBlockedReason
		}
		return fmt.Errorf("boat: Boat lets the account start no sandbox now: %s", reason)
	}
	if d.fences && l.lacks(featureNetworkControls) {
		return fmt.Errorf("boat: the account's plan has no network controls, which egress fences need (Boat's $500/month plan or higher): set networkControls false to run without fences")
	}
	return nil
}

// Install is not offered: a fresh VM is Boat's Ubuntu.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("boat: a fresh VM is Boat's Ubuntu: %w", machine.ErrUnsupported)
}

// boatSize is one of Boat's sandbox sizes (CreateSandboxRequest.type).
type boatSize struct {
	name   string
	cpus   int
	memory uint64
}

// sizes are Boat's, smallest first (Boat's pricing page, read Dec 8, 2026).
// large and xlarge need a paid plan of $100 and $250 a month.
var sizes = []boatSize{
	{"small", 2, 4 << 30},
	{"default", 4, 8 << 30},
	{"large", 8, 16 << 30},
	{"xlarge", 16, 32 << 30},
}

// sizeFor is the Boat size of exactly cpus and memory, either of them
// zero for any, or Boat's default where both are. Boat makes a sandbox
// only at one of its sizes, and the driver holds a VM to the size asked
// (Definition.Sizes), so any other is refused rather than rounded up. No
// two sizes share a vCPU count or a memory, so one alone names a size.
func sizeFor(cpus int, memory uint64) (string, error) {
	if cpus == 0 && memory == 0 {
		return "default", nil
	}
	for _, s := range sizes {
		if (cpus == 0 || s.cpus == cpus) && (memory == 0 || s.memory == memory) {
			return s.name, nil
		}
	}
	var have []string
	for _, s := range sizes {
		have = append(have, fmt.Sprintf("%d vCPUs and %d GiB", s.cpus, s.memory>>30))
	}
	return "", fmt.Errorf("boat: a VM of %d vCPUs and %d MiB: Boat's sizes are %s: %w", cpus, memory>>20, strings.Join(have, ", "), machine.ErrUnsupported)
}

// Create makes the VM's sandbox, fresh, labeled as the VM, at its size, and
// stops it, or, with spec.Start, leaves it running with its SSH server
// answering, as Start does. A create that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	size, err := sizeFor(spec.CPUs, spec.Memory)
	if err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.sandboxOf(ctx, machine.Instance{Name: spec.Name}); err == nil {
		return machine.Instance{}, fmt.Errorf("boat: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	made := ""
	inst, err := d.create(ctx, spec, size, &made)
	if err != nil {
		if made != "" {
			undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			derr := d.removeSandbox(undoCtx, made)
			if derr == nil {
				derr = d.waitListed(undoCtx, spec.Name, made, false)
			}
			if derr != nil {
				return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", err, made, derr)
			}
		}
		return machine.Instance{}, err
	}
	return inst, nil
}

// refuse refuses what the driver does not do, before anything is made.
func (d *Driver) refuse(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	if err := d.checkName(spec.Name); err != nil {
		return err
	}
	caps := d.Capabilities()
	switch {
	case spec.From != nil && spec.From.Pool != "" && spec.From.Pool != d.pool:
		return fmt.Errorf("boat: a VM made from %s of pool %s: %w", spec.From.Name, spec.From.Pool, machine.ErrUnsupported)
	case spec.Start != nil && spec.Start.GUI:
		return fmt.Errorf("boat: a window on the guest's display: %w", machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("boat: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("boat: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("boat: networks: %w", machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("boat: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	case checkFence(spec.Egress) != nil:
		return checkFence(spec.Egress)
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return fmt.Errorf("boat: %w", err)
	}
	return nil
}

func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec, size string, made *string) (machine.Instance, error) {
	name := d.sandboxName(spec.Name)
	var sb sandbox
	if spec.From != nil {
		src, err := d.source(ctx, *spec.From)
		if err != nil {
			return machine.Instance{}, err
		}
		// No size asked is the committed VM's own, not Boat's default.
		token := fsutil.RandomHex(16)
		body := forkSandbox{Labels: d.labels(spec), Type: size}
		body.Labels[labelMadeBy] = token
		// A new VM holds the spec's fence, never the committed VM's, which
		// a fork sent no policy keeps. A policy is written only where one
		// must be: it needs network.write and Boat's plan.
		body.Network = policyOf(spec.Egress)
		if body.Network == nil {
			srcNet, err := d.policy(ctx, src.ID)
			if err != nil {
				return machine.Instance{}, fmt.Errorf("boat: the fence of %s: %w", spec.From.Name, err)
			}
			// Only a policy of the committed VM's own is kept by a fork and
			// must be replaced, a fence or an open one; one it follows from
			// its environment, the copy follows too. With networkControls
			// off, an open one is kept, since it fences nothing.
			switch {
			case fenceOf(srcNet) != nil && !d.fences:
				return machine.Instance{}, fmt.Errorf("boat: %s holds a fence (Boat's network policy), which a copy would keep, and networkControls is off to remove it: %w", spec.From.Name, machine.ErrUnsupported)
			case srcNet.own() && d.fences:
				body.Network = unfenced
			}
		}
		if spec.CPUs == 0 && spec.Memory == 0 {
			body.Type = ""
		}
		id, err := d.api.fork(ctx, src.ID, body, token)
		if err != nil {
			err = fmt.Errorf("boat: fork %s for %s: %w", spec.From.Name, spec.Name, err)
			*made, err = d.made(ctx, spec.Name, token, err)
			return machine.Instance{}, err
		}
		*made = id
		if sb, err = d.api.sandbox(ctx, id); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: read fork %s for %s: %w", id, spec.Name, err)
		}
	} else {
		token := fsutil.RandomHex(16)
		body := createSandbox{Name: name, Type: size, Labels: d.labels(spec), Network: policyOf(spec.Egress)}
		body.Labels[labelMadeBy] = token
		created, err := d.api.createSandbox(ctx, body, token)
		if err != nil {
			err = fmt.Errorf("boat: create a sandbox for %s: %w", spec.Name, err)
			*made, err = d.made(ctx, spec.Name, token, err)
			return machine.Instance{}, err
		}
		*made = created.ID
		sb = created
	}
	// Two creates of a name both passed their checks: the older sandbox is
	// the VM, and the other's create gives way.
	if err := d.waitListed(ctx, spec.Name, sb.ID, true); err != nil {
		return machine.Instance{}, err
	}
	all, err := d.listed(ctx, d.poolLabels(spec.Name))
	if err != nil {
		return machine.Instance{}, err
	}
	if vm, ok := d.vms(all)[spec.Name]; ok && vm.ID != sb.ID {
		return machine.Instance{}, fmt.Errorf("boat: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	if sb, err = waitFor(ctx, d.api, sb.ID, d.poll, up); err != nil {
		return machine.Instance{}, err
	}
	// Boat runs what it makes: the fence is in place, and is the one
	// asked, before the guest is reached and before Create returns, or the
	// environment's policy where none is asked. A sandbox that holds another
	// is removed (Create).
	policy, err := d.enforced(ctx, sb.ID, spec.Egress)
	if err != nil {
		return machine.Instance{}, err
	}
	if spec.Start == nil {
		if err := d.stopAndWait(ctx, sb.ID, false); err != nil {
			return machine.Instance{}, err
		}
		return d.read(ctx, sb.ID, spec.Name, policy)
	}
	m := newMachine(d, sb, spec.Name)
	m.fenced.Store(true)
	if err := m.ready(ctx); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start.Console != nil {
		fmt.Fprintf(spec.Start.Console, "boat: %s (%s) is running\n", spec.Name, name)
	}
	return d.read(ctx, sb.ID, spec.Name, policy)
}

// made finds the sandbox a create or fork of a VM made whose call failed
// with cause, by the token it labeled it with (labelMadeBy), and returns
// its ID for the caller to remove. A call Boat refused (a 4xx) made
// nothing; one with no answer, a canceled one, or a 5xx may still have
// been taken, so Boat's listing is read for its token until listLimit,
// detached from a canceled ctx. One not found by then is named in the
// error, as it may yet be made.
func (d *Driver) made(ctx context.Context, name, token string, cause error) (string, error) {
	if refused(cause) {
		return "", cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listLimit)
	defer cancel()
	labels := d.poolLabels(name)
	labels[labelMadeBy] = token
	for {
		all, err := d.api.sandboxes(ctx, labels)
		if err == nil {
			if i := slices.IndexFunc(all, live); i >= 0 {
				return all[i].ID, cause
			}
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = fmt.Errorf("none listed after %s", listLimit)
			}
			return "", fmt.Errorf("%w (a sandbox it may have made, labeled %s=%s, may be left: %w)", cause, labelMadeBy, token, err)
		case <-time.After(d.poll):
		}
	}
}

// viewed is the VM called name, listed as sandbox sb, with its fence, and
// false where it went since. A commit may have deleted the sandbox and left
// its fork the VM, so one not found is looked for again by name. A policy
// alone not found, of a sandbox Boat still lists, is an error: a VM is never
// left out on that.
func (d *Driver) viewed(ctx context.Context, name string, sb sandbox) (machine.Instance, bool, error) {
	for {
		inst, err := d.fenced(ctx, d.instance(name, sb))
		if !isNotFound(err) {
			return inst, err == nil, err
		}
		all, lerr := d.listed(ctx, d.poolLabels(name))
		if lerr != nil {
			return inst, false, lerr
		}
		now, ok := d.vms(all)[name]
		if !ok {
			return inst, false, nil
		}
		if now.ID == sb.ID {
			return inst, false, err
		}
		sb = now
	}
}

// read is the VM of a sandbox, as Boat has it now, that holds the policy n.
func (d *Driver) read(ctx context.Context, id, name string, n sandboxNetwork) (machine.Instance, error) {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return machine.Instance{}, err
	}
	inst := d.instance(name, sb)
	inst.Egress = fenceOf(n)
	return inst, nil
}

// instance is a VM as its sandbox reports it.
func (d *Driver) instance(name string, sb sandbox) machine.Instance {
	return machine.Instance{
		ID: sb.ID, Name: name, Pool: d.pool, GuestOS: machine.Linux,
		CPUs: sb.VCPU, Memory: sb.memory(), Created: sb.created(),
		From: sb.Labels[labelFrom],
	}
}

// source is the stopped sandbox of a committed VM a new VM is forked from:
// one gone is machine.ErrNotFound, and one running is refused, as a
// committed VM is stopped.
func (d *Driver) source(ctx context.Context, from machine.Instance) (sandbox, error) {
	sb, err := d.sandboxOf(ctx, machine.Instance{Name: from.Name, ID: from.ID})
	if err != nil {
		return sb, err
	}
	if sb.State != stateArchived {
		return sb, fmt.Errorf("boat: VM %s is %s, not a stopped committed VM", from.Name, sb.State)
	}
	return sb, nil
}

// viewsAtOnce is how many VMs' fences a listing reads at a time.
const viewsAtOnce = 8

// instances reads the pool's VMs, a name's alone when name is not empty. A VM
// whose fence can't be read fails it, with networkControls off too, as Boat
// keeps a fence set before: left out it would read as gone, and listed as
// unfenced.
func (d *Driver) instances(ctx context.Context, name string) ([]machine.Instance, error) {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return nil, fmt.Errorf("boat: list sandboxes: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		out    []machine.Instance
		failed error
		mu     sync.Mutex
		wg     sync.WaitGroup
	)
	slots := make(chan struct{}, viewsAtOnce)
	for n, sb := range d.vms(all) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			inst, ok, err := d.viewed(ctx, n, sb)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil && failed == nil:
				// The others end too, and their errors are this one's.
				failed = err
				cancel()
			case ok:
				out = append(out, inst)
			}
		})
	}
	wg.Wait()
	if failed != nil {
		return nil, failed
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if machine.ValidateName(name) != nil {
		return machine.Instance{}, fmt.Errorf("boat: VM %q: %w", name, machine.ErrNotFound)
	}
	all, err := d.instances(ctx, name)
	if err != nil {
		return machine.Instance{}, err
	}
	if len(all) == 0 {
		return machine.Instance{}, fmt.Errorf("boat: VM %q: %w", name, machine.ErrNotFound)
	}
	return all[0], nil
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	return d.instances(ctx, "")
}

// sandboxOf is the sandbox that is the VM: of the listing, joined by the
// sandbox of the instance's ID read by ID where it is live and labeled as
// the VM (the listing may lag a create), the oldest (vms); or
// machine.ErrNotFound.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	if machine.ValidateName(inst.Name) != nil {
		return sandbox{}, fmt.Errorf("boat: VM %q: %w", inst.Name, machine.ErrNotFound)
	}
	all, err := d.listed(ctx, d.poolLabels(inst.Name))
	if err != nil {
		return sandbox{}, err
	}
	if inst.ID != "" && !slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == inst.ID }) {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && live(sb) && sb.Labels[labelPool] == d.pool && sb.Labels[labelInstance] == inst.Name:
			all = append(all, sb)
		case err != nil && !isNotFound(err):
			return sb, err
		}
	}
	if sb, ok := d.vms(all)[inst.Name]; ok {
		return sb, nil
	}
	return sandbox{}, fmt.Errorf("boat: VM %q: %w", inst.Name, machine.ErrNotFound)
}

// listed is Boat's listing of the pool's sandboxes, a VM's alone with its
// labels, each read again by its ID: a sandbox
// read gone is dropped, and the rest are as the read has them.
func (d *Driver) listed(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	all, err := d.api.sandboxes(ctx, labels)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, sb := range all {
		if !live(sb) {
			continue
		}
		fresh, err := d.api.sandbox(ctx, sb.ID)
		switch {
		case isNotFound(err):
			continue
		case err != nil:
			return nil, err
		case live(fresh):
			out = append(out, fresh)
		}
	}
	return out, nil
}

// waitListed waits until Boat's listing of the VM's sandboxes has the
// sandbox id, live (listed), or does not (!listed).
func (d *Driver) waitListed(ctx context.Context, name, id string, listed bool) error {
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		all, err := d.api.sandboxes(ctx, d.poolLabels(name))
		if err != nil {
			return err
		}
		has := slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == id && live(sb) })
		if has == listed {
			return nil
		}
		select {
		case <-ctx.Done():
			if listed {
				return fmt.Errorf("boat: Boat's listing does not show sandbox %s yet: %w", id, ctx.Err())
			}
			return fmt.Errorf("boat: Boat's listing still shows sandbox %s: %w", id, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// Destroy deletes every sandbox labeled for the VM, the VM's own last, and
// returns once Boat no longer lists them. A VM already gone is not an
// error.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	// A name no VM can have has nothing to destroy.
	if valid := machine.ValidateName(inst.Name) == nil; !valid {
		return nil
	}
	all, err := d.listed(ctx, d.poolLabels(inst.Name))
	if err != nil {
		return err
	}
	vm, isVM := d.vms(all)[inst.Name]
	var order []sandbox
	for _, sb := range all {
		if live(sb) && sb.Labels[labelPool] == d.pool && sb.Labels[labelInstance] == inst.Name && (!isVM || sb.ID != vm.ID) {
			order = append(order, sb)
		}
	}
	if isVM {
		order = append(order, vm)
	}
	if inst.ID != "" && !slices.ContainsFunc(order, func(sb sandbox) bool { return sb.ID == inst.ID }) {
		// The listing may lag a create: a VM made a moment ago may be read
		// by its ID alone, even beside another listed for its name. Only
		// Boat's not found is a VM gone.
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case isNotFound(err):
		case err != nil:
			return fmt.Errorf("boat: destroy %s: read sandbox %s: %w", inst.Name, inst.ID, err)
		case live(sb) && sb.Labels[labelPool] == d.pool && sb.Labels[labelInstance] == inst.Name:
			order = append(order, sb)
		}
	}
	for _, sb := range order {
		if err := d.removeSandbox(ctx, sb.ID); err != nil {
			return fmt.Errorf("boat: destroy %s: %w", inst.Name, err)
		}
	}
	for _, sb := range order {
		if err := d.waitListed(ctx, inst.Name, sb.ID, false); err != nil {
			return fmt.Errorf("boat: destroy %s: %w", inst.Name, err)
		}
	}
	return nil
}

// removeSandbox deletes a sandbox, as it is, running or not, and waits
// until a read of it answers 404. Boat says a sandbox is gone from every
// read once its deletion operation exists; the purge of its data goes on
// after, and is not waited for. Its operation is not read: one read
// blocked for a moment and then completed (Dec 8, 2026), so blocked is no
// failure.
func (d *Driver) removeSandbox(ctx context.Context, id string) error {
	_, err := d.api.deleteSandbox(ctx, id)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case isNotFound(err) || err == nil && !live(sb):
			return nil
		case err != nil:
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox %s is still %s after its delete: %w", id, sb.State, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// stopAndWait stops a sandbox and waits until Boat reads it archived. One
// archived is left so; one archiving is waited for; one starting is
// stopped once Boat takes a stop (stopWhenAble).
func (d *Driver) stopAndWait(ctx context.Context, id string, force bool) error {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return err
	}
	switch sb.State {
	case stateArchived:
		return nil
	case stateArchiving:
	default:
		stopCtx, cancel := context.WithTimeout(ctx, waitLimit)
		err := d.stopWhenAble(stopCtx, id, force)
		cancel()
		if err != nil {
			return fmt.Errorf("boat: stop sandbox %s: %w", id, err)
		}
	}
	_, err = waitFor(ctx, d.api, id, d.poll, isState(stateArchived))
	return err
}

// stopWhenAble asks Boat's stop, and asks again while Boat answers that
// the sandbox can't take one yet (409, as one provisioning answers), until
// it does, the sandbox is read stopped or gone, or ctx ends.
func (d *Driver) stopWhenAble(ctx context.Context, id string, force bool) error {
	for {
		err := d.api.stop(ctx, id, force)
		switch {
		case err == nil || isNotFound(err):
			return nil
		case !isConflict(err):
			return err
		}
		if sb, rerr := d.api.sandbox(ctx, id); isNotFound(rerr) || rerr == nil && (sb.State == stateArchived || !live(sb) || sb.State == stateError) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (Boat last answered: %w)", ctx.Err(), err)
		case <-time.After(d.poll):
		}
	}
}

// isState is a test of a state against one.
func isState(want string) func(string) bool { return func(s string) bool { return s == want } }

// waitFor reads the sandbox until done says its state is one waited for,
// and fails on a sandbox that failed or that Boat called off when that is not
// waited for, or after waitLimit.
func waitFor(ctx context.Context, a *api, id string, poll time.Duration, done func(string) bool) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := a.sandbox(ctx, id)
		switch {
		case err != nil:
			return sb, err
		case done(sb.State):
			return sb, nil
		case sb.State == stateError || sb.State == stateCancelled:
			return sb, fmt.Errorf("boat: sandbox %s is %s: %s", id, sb.State, sb.reason())
		}
		select {
		case <-ctx.Done():
			return sb, fmt.Errorf("boat: sandbox %s is still %s: %w", id, sb.State, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// Start resumes the stopped sandbox, waits until it accepts commands, and
// until its SSH server answers with the driver's key installed; one already
// running is left as it is, and its SSH server reached the same way. A
// failed sandbox is resumed, as Boat says it takes. Boat runs the sandbox,
// so Boot is Start.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("boat: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.State == stateArchiving {
		if sb, err = waitFor(ctx, d.api, sb.ID, d.poll, isState(stateArchived)); err != nil {
			return nil, err
		}
	}
	id := sb.ID
	// undo stops a sandbox this call resumed, so a start that fails is not
	// left running; one running before the call is left as it was.
	// A resume whose answer was lost may have been taken, so a failed one
	// is taken back too; a stop of a stopped sandbox does nothing.
	var undo func(context.Context) error
	resume := !up(sb.State) && !starting[sb.State]
	if resume {
		undo = func(ctx context.Context) error { return d.stopAndWait(ctx, id, true) }
	}
	fail := func(err error) (machine.Machine, error) {
		if undo == nil {
			return nil, err
		}
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if uerr := undo(undoCtx); uerr != nil {
			return nil, fmt.Errorf("%w (and taking back the start failed, so sandbox %s may still run: %w)", err, id, uerr)
		}
		return nil, err
	}
	if resume {
		if err := d.api.resume(ctx, id); err != nil {
			err = fmt.Errorf("boat: resume %s: %w", inst.Name, err)
			// A resume Boat refused (a 4xx, such as the 409 its OpenAPI
			// documents for a sandbox not stopped, or 429 at the cap) did
			// nothing to take back, and a stop then could stop another
			// caller's VM: only a resume whose outcome is unknown (no
			// answer, or a 5xx) is taken back. Boat answers a resume of a
			// running sandbox 202, not 409 (DESIGN.md, known races).
			if refused(err) {
				return nil, err
			}
			return fail(err)
		}
	}
	if sb, err = waitFor(ctx, d.api, id, d.poll, up); err != nil {
		return fail(err)
	}
	// A fence saved while the VM was stopped is applied as it starts, with
	// networkControls off too: Boat enforces a fence set before.
	if err := d.enforcedAsSaved(ctx, id); err != nil {
		return fail(err)
	}
	m := newMachine(d, sb, inst.Name)
	m.fenced.Store(true)
	if err := m.ready(ctx); err != nil {
		return fail(err)
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "boat: %s (%s) is running\n", inst.Name, sb.Name)
	}
	return m, nil
}

// Boot is Start: Boat has no pause, so nothing is held.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.Start(ctx, inst, opts)
}

// State is the sandbox's as Boat has it: running where it accepts commands,
// or else stopped. A VM gone is stopped. One starting is read until it
// accepts commands or stops (settled).
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	}
	if sb, err = d.settled(ctx, sb); err != nil {
		return "", err
	}
	if up(sb.State) {
		return machine.StateRunning, nil
	}
	return machine.StateStopped, nil
}

// startingLimit bounds a wait for a sandbox read starting to settle.
var startingLimit = 2 * time.Minute

// settled is the sandbox once it is no longer starting. A sandbox read
// starting is on its way to running, not stopped (the Start contract,
// pkg/machine/machine.go), and is read until it accepts commands or stops.
func (d *Driver) settled(ctx context.Context, sb sandbox) (sandbox, error) {
	if !starting[sb.State] {
		return sb, nil
	}
	ctx, cancel := context.WithTimeout(ctx, startingLimit)
	defer cancel()
	return waitFor(ctx, d.api, sb.ID, d.poll, func(s string) bool { return !starting[s] })
}

// steady is the sandbox once it is neither starting (settled) nor stopping.
func (d *Driver) steady(ctx context.Context, sb sandbox) (sandbox, error) {
	sb, err := d.settled(ctx, sb)
	if err != nil || sb.State != stateArchiving {
		return sb, err
	}
	return waitFor(ctx, d.api, sb.ID, d.poll, func(s string) bool { return s != stateArchiving })
}

// Attach is the running sandbox's machine, as Boat reads it: its SSH
// server is reached at its first operation, with the driver's key
// installed again, since the host key and the keys a sandbox holds may
// have changed at a resume. A sandbox whose SSH server does not answer can
// still be stopped. One starting is waited for (settled).
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return nil, fmt.Errorf("boat: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	}
	if sb, err = d.settled(ctx, sb); err != nil {
		return nil, err
	}
	if !up(sb.State) {
		return nil, fmt.Errorf("boat: %s is %s: %w", inst.Name, sb.State, machine.ErrNotRunning)
	}
	return newMachine(d, sb, inst.Name), nil
}

// Commit makes the stopped VM a committed VM: it
// forks the VM's sandbox under the VM's labels, stops the fork (Boat starts
// a fork), and deletes the old sandbox, so the committed VM has an identity
// of its own and a VM made from it is a fork that stands alone. Until the
// old sandbox is deleted it is the older of the two, so it stays the VM
// (vms), and a commit cut short leaves the VM as it was, with a fork beside
// it that the next commit or Destroy removes. A running VM is refused.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	old, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
	}
	if old.State == stateArchiving {
		if old, err = waitFor(ctx, d.api, old.ID, d.poll, isState(stateArchived)); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
		}
	}
	if old.State != stateArchived {
		return machine.Instance{}, fmt.Errorf("boat: commit needs a stopped VM; %s is %s", inst.Name, old.State)
	}
	if err := d.clearLeftovers(ctx, inst.Name, old); err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
	}
	was, err := d.fenced(ctx, d.instance(inst.Name, old))
	if err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
	}
	token := fsutil.RandomHex(16)
	labels := maps.Clone(old.Labels)
	labels[labelMadeBy] = token
	labels[labelForkOf] = old.ID
	var id string
	// undo removes the fork, but only while the old sandbox is read still
	// there: another commit of the VM may have deleted it, and then this
	// fork may be the VM's only disk.
	undo := func(cause error) (machine.Instance, error) {
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if sb, err := d.api.sandbox(undoCtx, old.ID); err != nil || !live(sb) {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: %w; its fork %s is kept, as the old sandbox %s may be gone", inst.Name, cause, id, old.ID)
		}
		if err := d.removeSandbox(undoCtx, id); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: %w (and its fork %s may be left: %w)", inst.Name, cause, id, err)
		}
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, cause)
	}
	id, err = d.api.fork(ctx, old.ID, forkSandbox{Labels: labels}, token)
	if err != nil {
		// A fork whose answer was lost is found by its token and undone.
		cause := fmt.Errorf("fork sandbox %s: %w", old.ID, err)
		if id, err = d.made(ctx, inst.Name, token, cause); id == "" {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
		}
		return undo(cause)
	}
	if _, err := waitFor(ctx, d.api, id, d.poll, up); err != nil {
		return undo(err)
	}
	if err := d.stopAndWait(ctx, id, false); err != nil {
		return undo(err)
	}
	// The fork keeps the VM's fence from its source for good (whether it is
	// enforced from the fork's first moment isn't measured): a commit cut short may leave the fork the VM, which
	// must not then be open. No policy is written, so a commit needs neither
	// network.write nor Boat's plan. A VM made from the committed VM is sent
	// its own spec's fence; one with none is sent environment only where
	// the committed VM holds a policy of its own, an open one included, and
	// otherwise nothing (create). Before the old sandbox goes, the fork is read to hold the
	// VM's fence (heirsFence).
	if err := d.waitListed(ctx, inst.Name, id, true); err != nil {
		return undo(err)
	}
	commitStep("before-delete", id)
	// The fork must still be there when the old sandbox goes, or the VM
	// would have no disk (another commit's clearLeftovers, or a person).
	if f, err := d.api.sandbox(ctx, id); err != nil || !live(f) || f.State != stateArchived {
		if err == nil {
			err = fmt.Errorf("its fork %s is %s", id, f.State)
		}
		return undo(fmt.Errorf("before deleting the old sandbox: %w", err))
	}
	// The oldest fork becomes the VM once the old sandbox goes, so it must
	// hold the VM's fence first, read last, and the old one is kept where
	// they differ. It may be another commit's.
	fence, err := d.heirsFence(ctx, inst.Name, old.ID, id, was.Egress)
	if err != nil {
		return undo(err)
	}
	if err := d.removeSandbox(ctx, old.ID); err != nil {
		// A delete Boat took can't be taken back, and one whose answer was
		// lost may still be taken after a read finds the old sandbox there,
		// so once it is sent the fork is never removed: it may be the VM's
		// only disk. Where the old sandbox stays, it is still the VM, being
		// older, and the next commit or Destroy removes the fork.
		return machine.Instance{}, fmt.Errorf("boat: commit %s: delete the old sandbox %s: %w; its fork %s is kept, as it may be the VM's only disk", inst.Name, old.ID, err, id)
	}
	if err := d.waitListed(ctx, inst.Name, old.ID, false); err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
	}
	// Two commits at once each forked the VM: the oldest fork is the VM
	// now, and a commit whose own fork is not it removes its own.
	vm, err := d.sandboxOf(ctx, machine.Instance{Name: inst.Name})
	if err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
	}
	// This commit's fork is removed only once the VM's sandbox reads
	// stopped and whole: a winner still being made by another commit may
	// yet fail, and then this fork is the VM. A fork kept is removed by the
	// next commit or Destroy.
	if vm.ID != id && vm.State == stateArchived {
		if err := d.removeSandbox(ctx, id); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: remove its fork %s, which another commit's fork outlived: %w", inst.Name, id, err)
		}
	}
	// The commit is done, so a fence Boat can't serve now fails nothing: its
	// own fork holds the one read before the old sandbox went.
	committed, err := d.fenced(ctx, d.instance(inst.Name, vm))
	if err != nil && !lasting(err) && vm.ID == id {
		committed.Egress, err = fence, nil
	}
	if err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: it is committed, as sandbox %s: %w", inst.Name, vm.ID, err)
	}
	return committed, nil
}

// sameFenceLimit bounds heirsFence's wait for the VM and its forks to hold one
// fence.
var sameFenceLimit = 10 * time.Second

// heirsFence is the fence of the VM called name, whose sandbox is old, once
// its forks hold it too: own, and the one that becomes the VM when old goes
// (the heir), which may be another commit's older one. The three are read
// together, again for a moment where they differ, since a SetEgress writes
// one after the other (fenceForks). A heir that failed is refused: Boat may
// not take a fence for it.
//
// Another commit may delete old meanwhile, having checked the fork it left.
// Then own is held to last, the fence old was last read with. One that holds
// another passes where Commit removes it, the heir being whole, and where it
// is the VM and holds a fence still.
func (d *Driver) heirsFence(ctx context.Context, name, old, own string, last *machine.Egress) (*machine.Egress, error) {
	deadline := time.Now().Add(sameFenceLimit)
	for {
		all, err := d.listed(ctx, d.poolLabels(name))
		if err != nil {
			return nil, err
		}
		forks := slices.DeleteFunc(all, func(sb sandbox) bool { return sb.ID == old })
		heir, ok := d.vms(forks)[name]
		if !ok || !slices.ContainsFunc(forks, func(sb sandbox) bool { return sb.ID == own }) {
			return nil, fmt.Errorf("its fork %s is no longer listed", own)
		}
		n, err := d.policy(ctx, old)
		gone := isNotFound(err)
		switch {
		case gone:
			if _, serr := d.api.sandbox(ctx, old); !isNotFound(serr) {
				return nil, fmt.Errorf("the fence of sandbox %s: %w", old, err)
			}
		case err != nil:
			return nil, fmt.Errorf("the fence of sandbox %s: %w", old, err)
		case !knownMode(n.Mode):
			return nil, fmt.Errorf("sandbox %s holds a policy of %w: %q", old, errMode, n.Mode)
		default:
			last = fenceOf(n)
		}
		if heir.ID != own && heir.State == stateError {
			return nil, fmt.Errorf("another commit's fork %s failed, and would be the VM", heir.ID)
		}
		err = d.holdsFence(ctx, own, last)
		if err != nil && gone && heir.ID == own {
			// A SetEgress may have changed the fence since last was read,
			// and the other commit checked this fork against that one. An
			// open fork is no such change.
			if n, nerr := d.policy(ctx, own); nerr == nil && fenceOf(n) != nil {
				return fenceOf(n), nil
			}
		}
		switch {
		case err == nil && (gone || heir.ID == own):
			return last, nil
		case gone && heir.ID != own && heir.State == stateArchived:
			return last, nil
		case err == nil:
			err = d.holdsFence(ctx, heir.ID, last)
			if err == nil {
				return last, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(d.poll):
		}
	}
}

// holdsFence is an error unless the sandbox holds the fence want, as Boat
// reports it.
func (d *Driver) holdsFence(ctx context.Context, id string, want *machine.Egress) error {
	n, err := d.policy(ctx, id)
	switch {
	case err != nil:
		return fmt.Errorf("the fence of its fork %s: %w", id, err)
	case !knownMode(n.Mode):
		return fmt.Errorf("its fork %s holds a policy of %w: %q", id, errMode, n.Mode)
	case !holds(n, want):
		return fmt.Errorf("its fork %s holds the policy %s %v (%s), not the VM's fence", id, n.Mode, n.Allow, n.Source)
	}
	return nil
}

// commitStep is called at a step of a commit with its fork's ID; a test
// sets it to act there, as another commit or a person might.
var commitStep = func(_, _ string) {}

// clearLeftovers removes the sandboxes labeled for a VM other than its own
// (vm) that a commit or a create cut short left: each is newer than the
// VM, so none is the VM, and one may hold an older disk than the VM's (it
// was forked before the VM last ran), so none may become it. A fork of
// another commit still in flight is removed too, and that commit then
// fails with the VM as it was (Commit reads its fork before it deletes the
// old sandbox). The VM is read before each removal, and once it is gone
// nothing more is removed: another commit has published its fork, which
// may be among these.
func (d *Driver) clearLeftovers(ctx context.Context, name string, vm sandbox) error {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return err
	}
	for _, sb := range all {
		if sb.ID == vm.ID || sb.Labels[labelPool] != d.pool || sb.Labels[labelInstance] != name ||
			!older(vm, sb) {
			continue
		}
		if _, err := d.api.sandbox(ctx, vm.ID); err != nil {
			return fmt.Errorf("read the VM's sandbox %s before removing what an earlier commit left: %w", vm.ID, err)
		}
		if err := d.removeSandbox(ctx, sb.ID); err != nil {
			return fmt.Errorf("remove sandbox %s left by an earlier commit: %w", sb.ID, err)
		}
	}
	return nil
}

// View is unsupported: the driver opens no window on a guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error {
	return fmt.Errorf("boat: a window: %w", machine.ErrUnsupported)
}

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error {
	return fmt.Errorf("boat: a window: %w", machine.ErrUnsupported)
}

// IssueKey can't yet: Boat makes scoped keys (POST /api-keys/scoped), which
// the driver does not use so far.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("boat: the driver issues no keys: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("boat: it issues no keys: %w", machine.ErrCannotIssue)
}

// Listen is where a guest's service listens: on the guest's loopback, at
// the service's port. Boat relays the port's hosted URL to it there
// (Service), and a sandbox has a public address (its SSH server's), so a
// service on every address could be reached from the internet with no
// token.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:127.0.0.1:%d", guest.ServicePort), nil
}

// Service hosts guest.ServicePort (POST .../host) and gives its URL, as the
// ingress URL and the pool URL both, since sandboxes have no path to each
// other. Boat's edge answers it only with the port's token, in the URL's
// _token, and relays it to the guest's loopback (Listen). The token is the
// port's: Boat gives the same one at every call, to every caller, with no
// expiry, and revokes none alone, so the credential is shared
// (URLCapabilities.Shared), with no ID and no Expires. It ends with the
// sandbox: a destroy deletes it, and a commit deletes it for a fork with
// URLs of its own (ADR 26-12-08-916). Boat hosts a port of a running
// sandbox alone, so a stopped VM's is ErrNotRunning. The URL is a secret,
// so no error holds it, and none is given before the VM's fence is enforced,
// as another process may still be starting it (awaitFence).
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, err)
	}
	if sb, err = d.settled(ctx, sb); err != nil {
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, err)
	}
	if !up(sb.State) {
		return machine.Service{}, fmt.Errorf("boat: %s's service: the VM is %s: %w", inst.Name, sb.State, machine.ErrNotRunning)
	}
	if err := d.enforcedAsSaved(ctx, sb.ID); err != nil {
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, err)
	}
	h, err := d.api.host(ctx, sb.ID, guest.ServicePort)
	switch {
	case isNotRunning(err):
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w: %w", inst.Name, err, machine.ErrNotRunning)
	case err != nil:
		return machine.Service{}, fmt.Errorf("boat: %s's service: host port %d: %w", inst.Name, guest.ServicePort, err)
	}
	token, err := hostedToken(h)
	if err != nil {
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, err)
	}
	return machine.Service{IngressURL: h.URL, PoolURL: h.URL, Credential: &machine.Credential{Token: token}}, nil
}

// tokenParam is the query parameter of a hosted URL that holds its port's
// token.
const tokenParam = "_token"

// hostedToken is the token in a hosted port's URL, refusing a URL that is
// not https, a port Boat serves with no token (public), and one not
// relayed to the guest's loopback, where the service listens. Its errors
// never hold the URL.
func hostedToken(h hosted) (string, error) {
	u, err := url.Parse(h.URL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		return "", errors.New("the port's hosted URL is not https")
	case !h.Protected || h.Access != "private":
		return "", errors.New("the port is hosted with no token (public)")
	case !h.Localhost:
		return "", errors.New("the port is hosted without a relay to the guest's loopback")
	}
	// The token as the URL writes it, which a holder finds there
	// (machine.Credential.Check).
	token := u.Query().Get(tokenParam)
	if token == "" || !strings.Contains(h.URL, token) {
		return "", fmt.Errorf("the port's hosted URL holds no %s as written", tokenParam)
	}
	return token, nil
}

// RevokeCredential is ErrUnsupported: Boat's port token is the port's, one
// for every caller, and Boat revokes none alone, so Service's credentials
// carry no ID (ADR 26-12-08-916). A destroy and a commit still leave none
// honored: the sandbox they name goes.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("boat: Boat revokes no single port token, so a credential lasts as its machine does: %w", machine.ErrUnsupported)
}

// Report is empty: Boat's guest boots its own systemd as PID 1, under
// nothing of Boat's that reports on it.
func (*Driver) Report(context.Context, machine.Instance) (machine.Report, error) {
	return machine.Report{}, nil
}
