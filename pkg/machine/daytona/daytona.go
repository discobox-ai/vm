// Package daytona is a driver for Daytona (https://daytona.com): Linux VMs
// as sandboxes of Daytona's v2 platform, every one a Firecracker microVM,
// behind its REST API (https://api.daytona.com). It runs on every host OS,
// because the hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the persistent sandbox labeled with its pool and its name, and
// named dvm-<pool>--<name> (names.go). A fresh VM is a sandbox of the
// driver's base, an OCI image (machine.Config.Base) Daytona pulls into the
// project once, or of Daytona's default image. A committed VM is a stopped
// sandbox, which Daytona does not tell from any other: that it is committed
// is the caller's to record. A VM created from one is a fork of its disk,
// which stands on its own: the committed VM can be destroyed after.
//
// Daytona's agent is the VM's PID 1 and runs nothing of the image's, so the
// driver runs systemd as PID 1 of namespaces of its own, as archil's does,
// installed with apt at Create where the base has none, and started at
// every start (systemd.go, ADR 26-11-20-447). The guest's operations are
// the toolbox's processes, entering systemd's namespaces (guest.go). See
// DESIGN.md for what Daytona does not offer.
package daytona

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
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
	// waitLimit bounds each wait for a sandbox to change status.
	waitLimit = 10 * time.Minute
	// pollEvery is how often a wait reads the sandbox again.
	pollEvery = time.Second
	// listLimit bounds a wait for Daytona's listing to catch up with a
	// create or a delete, which it lagged by about 4 s and 14 s (Dec 5,
	// 2026).
	listLimit = 2 * time.Minute
)

// Driver is the daytona driver.
type Driver struct {
	api    *api
	pool   string
	region string
	// base is the OCI image a fresh VM runs; empty is Daytona's default.
	base string
	// poll is pollEvery, shorter in a test.
	poll time.Duration
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs run cfg.Base, in the region its configuration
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
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, region: conf.Region, base: cfg.Base, poll: pollEvery}, nil
}

func (*Driver) Name() string { return "daytona" }

func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// Daytona's network policy, outside the VM: block_all for nothing,
		// allowed domains and IPv4 ranges for a list (edge.go). Not
		// close-dns: Daytona's resolver answers an allowed name (an
		// allowed example.com resolved and was reached, Dec 5, 2026), and
		// Daytona connects to nothing by name for the guest, so a fence
		// that closes DNS would cut its allowed names off too.
		Egress: []machine.EgressFence{machine.EgressNone, machine.EgressAllow},
		// A committed VM is its stopped sandbox, and a copy a fork of its
		// disk.
		Commit: true,
		// A pause is Daytona's (POST .../pause), which keeps the VM's
		// memory, and Start's resume restores it; the guest's clock was
		// within a second of the host's after one (Dec 5, 2026).
		Pause: true,
		// A preview URL answers only a token Service mints: the ingress
		// URL, unless asked off, and the pool URL either way.
		URLs: machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLAlways, Credential: true},
	}
}

// Check lists the pool's sandboxes, which needs a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.poolLabels(""))
	return err
}

// Install is not offered: a fresh VM runs the driver's base instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: a fresh VM runs an OCI image instead: %w", machine.ErrUnsupported)
}

// Create makes the VM's sandbox, fresh from the base or a fork of
// spec.From's, labeled as the VM, at its size, with its fence in place;
// has systemd run in it, under its fence, installed where a fresh one's
// base has none; and stops it, or, with spec.Start, leaves it running,
// systemd launched, as Start does. A create that fails removes what it
// made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.sandboxOf(ctx, machine.Instance{Name: spec.Name}); err == nil || errors.Is(err, ErrCommitInterrupted) {
		return machine.Instance{}, fmt.Errorf("daytona: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	var src *sandbox
	if spec.From != nil {
		from, err := d.source(ctx, *spec.From, spec.CPUs, spec.Memory)
		if err != nil {
			return machine.Instance{}, err
		}
		src = &from
	}
	made := ""
	inst, err := d.create(ctx, spec, src, &made)
	if err != nil {
		if made != "" {
			undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			derr := d.removeSandbox(undoCtx, made)
			if derr == nil {
				// The listing lags a delete: a VM whose create failed is
				// not listed after.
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
	case spec.Start != nil && spec.Start.GUI:
		return fmt.Errorf("daytona: a window on the guest's display: %w", machine.ErrUnsupported)
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return fmt.Errorf("daytona: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("daytona: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("daytona: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("daytona: networks: %w", machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("daytona: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	case spec.Data != nil:
		return fmt.Errorf("daytona: a data volume: %w", machine.ErrUnsupported)
	case spec.Cache != nil:
		return fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
	}
	if err := checkFence(spec.Egress); err != nil {
		return err
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return fmt.Errorf("daytona: %w", err)
	}
	return nil
}

// source is the sandbox of the committed VM a VM is made from, refused
// unless a fork of it is one: stopped, and of the size asked for (zero is
// any), since a fork keeps its source's.
func (d *Driver) source(ctx context.Context, from machine.Instance, cpus int, memory uint64) (sandbox, error) {
	if from.GuestOS != "" && from.GuestOS != machine.Linux {
		return sandbox{}, fmt.Errorf("daytona: VM %s is %s, and daytona's are linux: %w", from.Name, from.GuestOS, machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, from)
	switch {
	case err != nil:
		return sb, err
	case sb.Status != statusStopped:
		return sb, fmt.Errorf("daytona: a VM is made from a stopped one; %s is %s", from.Name, sb.Status)
	case (cpus != 0 && cpus != sb.vcpus()) || (memory != 0 && memory>>20 != sb.memory()>>20):
		return sb, fmt.Errorf("daytona: a VM made from %s has its size, %d vCPUs and %d MiB: %w", from.Name, sb.vcpus(), sb.memory()>>20, machine.ErrUnsupported)
	}
	return sb, nil
}

func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec, src *sandbox, made *string) (machine.Instance, error) {
	name, labels := d.sandboxName(spec.Name), d.labels(spec)
	var id string
	if src == nil {
		image, err := d.baseImage(ctx)
		if err != nil {
			return machine.Instance{}, err
		}
		body := createSandbox{
			Name: name, Image: image, Labels: labels, Region: d.region, Persistent: true,
			Lifecycle: vmLifecycle, Network: rulesOf(spec.Egress), IdempotencyKey: fsutil.RandomHex(16),
		}
		if spec.CPUs > 0 {
			body.CPU = float64(spec.CPUs) / 2
			body.CoresMax = body.CPU
		}
		if spec.Memory > 0 {
			body.MemoryMiB = spec.Memory >> 20
			body.MemoryMaxMiB = body.MemoryMiB
		}
		op, err := d.api.createSandbox(ctx, body)
		if err != nil {
			err = fmt.Errorf("daytona: create a sandbox of %s: %w", d.baseName(), err)
			if !mayHaveHappened(err) {
				return machine.Instance{}, err
			}
			// Daytona may have made it all the same. The same create, by its
			// idempotency key, answers the sandbox, so it can be removed.
			replayCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
			defer cancel()
			op, rerr := d.api.createSandbox(replayCtx, body)
			if rerr != nil {
				return machine.Instance{}, fmt.Errorf("%w (and a sandbox named %s may be left: %w)", err, name, rerr)
			}
			*made = op.ID
			return machine.Instance{}, err
		}
		id, *made = op.ID, op.ID
	} else {
		var err error
		if id, err = d.api.fork(ctx, src.ID, name); err != nil {
			err = fmt.Errorf("daytona: fork %s: %w", spec.From.Name, err)
			if mayHaveHappened(err) {
				found, ferr := d.unanswered(context.WithoutCancel(ctx), spec.Name, src.ID)
				if ferr != nil {
					return machine.Instance{}, fmt.Errorf("%w (and a sandbox named %s may be left: %w)", err, name, ferr)
				}
				*made = found
			}
			return machine.Instance{}, err
		}
		*made = id
		// A fork carries none of its source's labels (seen Dec 5, 2026),
		// and Daytona takes no labels with one.
		if err := d.api.setLabels(ctx, id, labels); err != nil {
			return machine.Instance{}, fmt.Errorf("daytona: label %s: %w", name, err)
		}
		if _, err := waitFor(ctx, d.api, id, d.poll, statusStopped); err != nil {
			return machine.Instance{}, err
		}
		if err := d.api.renew(ctx, id); err != nil {
			return machine.Instance{}, fmt.Errorf("daytona: %s's lifecycle: %w", name, err)
		}
	}
	// Two creates of a name both passed their checks: the older sandbox is
	// the VM, and the other's create gives way. The listing lags a create,
	// so it is waited for first.
	if err := d.waitListed(ctx, spec.Name, id, true); err != nil {
		return machine.Instance{}, err
	}
	all, err := d.listed(ctx, d.poolLabels(spec.Name))
	if err != nil {
		return machine.Instance{}, err
	}
	vms, interrupted := d.resolve(all)
	if _, ok := interrupted[spec.Name]; ok {
		return machine.Instance{}, fmt.Errorf("daytona: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	if vm, ok := vms[spec.Name]; ok && vm.ID != id {
		return machine.Instance{}, fmt.Errorf("daytona: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	fence, err := d.setFence(ctx, id, spec.Egress)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: fence %s: %w", spec.Name, err)
	}
	if src != nil {
		// A fork stays stopped; it carries its source's systemd.
		if spec.Start == nil {
			return d.read(ctx, id, spec.Name, fence)
		}
		inst, err := d.read(ctx, id, spec.Name, fence)
		if err != nil {
			return inst, err
		}
		if _, err := d.Start(ctx, inst, *spec.Start); err != nil {
			return machine.Instance{}, err
		}
		return d.read(ctx, id, spec.Name, fence)
	}
	sb, err := waitFor(ctx, d.api, id, d.poll, statusRunning)
	if err != nil {
		return machine.Instance{}, err
	}
	// Under the fence: a base without systemd that can't reach its mirror
	// fails here.
	m := newMachine(d.api, sb, spec.Name, d.poll)
	if err := m.ready(ctx, true); err != nil {
		return machine.Instance{}, err
	}
	if spec.Egress != nil {
		// ready may have restarted it, and setFence may have read it
		// stopped just after its create.
		if _, err := d.waitFence(ctx, id, spec.Egress, true); err != nil {
			return machine.Instance{}, fmt.Errorf("daytona: fence %s: %w", spec.Name, err)
		}
	}
	if err := m.ensureSystemd(ctx, spec.Egress != nil); err != nil {
		return machine.Instance{}, err
	}
	if err := m.launchSystemd(ctx); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start == nil {
		if err := d.stopAndWait(ctx, id); err != nil {
			return machine.Instance{}, err
		}
	} else if spec.Start.Console != nil {
		fmt.Fprintf(spec.Start.Console, "daytona: %s (%s) is running\n", spec.Name, name)
	}
	return d.read(ctx, id, spec.Name, fence)
}

// mayHaveHappened is a call that failed without Daytona refusing it: one
// that never answered, or that a gateway answered for it.
func mayHaveHappened(err error) bool {
	status, _ := statusOf(err)
	return status == 0 || status >= 500
}

// forkSearch bounds a search for a fork Daytona may have made and never
// answered for: its listing was seen to lag a few seconds.
var forkSearch = 20 * time.Second

// unanswered is the ID of the VM name's unlabeled fork of src, which a fork
// that failed may have left, or "" if none shows up within forkSearch. A
// fork takes no idempotency key, so it is found, not replayed.
func (d *Driver) unanswered(ctx context.Context, name, src string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, forkSearch+callTimeout)
	defer cancel()
	for until := time.Now().Add(forkSearch); ; {
		left, err := d.leftovers(ctx, name)
		if err != nil {
			return "", err
		}
		if i := slices.IndexFunc(left, func(sb sandbox) bool { return sb.ForkedFrom == src }); i >= 0 {
			return left[i].ID, nil
		}
		if time.Now().After(until) {
			return "", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(d.poll):
		}
	}
}

// read is the VM of a sandbox, as Daytona has it now, with the fence it
// holds.
func (d *Driver) read(ctx context.Context, id, name string, fence *machine.Egress) (machine.Instance, error) {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return machine.Instance{}, err
	}
	inst := d.instance(name, sb)
	inst.Egress = fence
	return inst, nil
}

// baseImage is the project image a fresh VM is made of: the base, pulled
// once into the project under a name of its own (baseImageName), or "" for
// Daytona's default.
func (d *Driver) baseImage(ctx context.Context) (string, error) {
	if d.base == "" {
		return "", nil
	}
	img, err := d.api.pullImage(ctx, baseImageName(d.base), d.base)
	if err != nil {
		return "", fmt.Errorf("daytona: pull %s into the project: %w", d.base, err)
	}
	return img.ID, nil
}

func (d *Driver) baseName() string {
	if d.base == "" {
		return "Daytona's default image"
	}
	return d.base
}

// instance is a VM as its sandbox reports it, without its fence.
func (d *Driver) instance(name string, sb sandbox) machine.Instance {
	return machine.Instance{
		ID: sb.ID, Name: name, Pool: d.pool, From: sb.Labels[labelFrom], GuestOS: machine.Linux,
		CPUs: sb.vcpus(), Memory: sb.memory(), Created: sb.Created,
	}
}

// instances reads the pool's VMs, a name's alone when name is not empty,
// with their fences.
func (d *Driver) instances(ctx context.Context, name string) ([]machine.Instance, error) {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return nil, fmt.Errorf("daytona: list sandboxes: %w", err)
	}
	vms, interrupted := d.resolve(all)
	// A VM whose commit was interrupted is read, by name too, at the fork a
	// commit of it would publish, stopped, so it is not taken for gone, and
	// a commit or a destroy of it is asked (Engine.Commit, Engine.Remove);
	// any other call to it reports the interruption.
	for n, cut := range interrupted {
		vms[n] = cut[0]
	}
	var out []machine.Instance
	for n, sb := range vms {
		inst := d.instance(n, sb)
		fence, err := d.fence(ctx, sb.ID)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		inst.Egress = fence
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

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if machine.ValidateName(name) != nil {
		return machine.Instance{}, fmt.Errorf("daytona: VM %q: %w", name, machine.ErrNotFound)
	}
	all, err := d.instances(ctx, name)
	if err != nil {
		return machine.Instance{}, err
	}
	if len(all) == 0 {
		return machine.Instance{}, fmt.Errorf("daytona: VM %q: %w", name, machine.ErrNotFound)
	}
	return all[0], nil
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	return d.instances(ctx, "")
}

// sandboxOf is the sandbox that is the VM: by the instance's ID where it has
// one and Daytona still has it, live and labeled as the VM, since a read by
// ID never lags; else the one of the sandboxes labeled for it that resolve
// picks, or machine.ErrNotFound.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	if machine.ValidateName(inst.Name) != nil {
		return sandbox{}, fmt.Errorf("daytona: VM %q: %w", inst.Name, machine.ErrNotFound)
	}
	all, err := d.listed(ctx, d.poolLabels(inst.Name))
	if err != nil {
		return sandbox{}, err
	}
	// The sandbox of inst.ID, read by ID, which does not lag, joins the
	// listing, which lags a create or a commit; the VM is then picked from
	// both as by name, so a call by ID and one by name reach the same VM,
	// and an ID of a sandbox that is no longer it reaches the one that is.
	if inst.ID != "" && !slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == inst.ID }) {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && live(sb) && d.ours(sb) && sb.Labels[labelInstance] == inst.Name:
			all = append(all, sb)
		case err != nil && !isNotFound(err):
			return sb, err
		}
	}
	vms, interrupted := d.resolve(all)
	if sb, ok := vms[inst.Name]; ok {
		return sb, nil
	}
	if cut, ok := interrupted[inst.Name]; ok {
		return sandbox{}, interruptedError(inst.Name, cut)
	}
	return sandbox{}, fmt.Errorf("daytona: VM %q: %w", inst.Name, machine.ErrNotFound)
}

// ErrCommitInterrupted is a VM whose commit was cut short after it deleted
// the sandbox it forked, before it published a fork: the forks hold the
// VM's disk, and no other sandbox may be taken for it. A commit of the VM
// recovers it; Destroy removes it.
var ErrCommitInterrupted = errors.New("daytona: a commit of the VM was interrupted; commit it again to recover it")

func interruptedError(name string, cut []sandbox) error {
	ids := make([]string, len(cut))
	for i, sb := range cut {
		ids[i] = sb.ID
	}
	return fmt.Errorf("daytona: VM %q, forks %v: %w", name, ids, ErrCommitInterrupted)
}

// listed is Daytona's listing of the pool's sandboxes, a VM's alone with
// its labels, each read again by its ID, which does not lag: the listing
// was seen to show a sandbox deleted, and so read, after it had once left
// it out (a VM destroyed was found again, Dec 5, 2026). A sandbox read gone
// is dropped, and the rest are as the read has them.
func (d *Driver) listed(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	all, err := d.api.sandboxes(ctx, labels)
	if err != nil {
		return nil, err
	}
	fresh := make([]sandbox, len(all))
	errs := make([]error, len(all))
	var wg sync.WaitGroup
	slots := make(chan struct{}, readsAtOnce)
	for i, sb := range all {
		if !live(sb) {
			errs[i] = errGone
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			fresh[i], errs[i] = d.api.sandbox(ctx, sb.ID)
		})
	}
	wg.Wait()
	out := all[:0]
	for i, err := range errs {
		switch {
		case errors.Is(err, errGone) || isNotFound(err):
		case err != nil:
			return nil, err
		case live(fresh[i]):
			out = append(out, fresh[i])
		}
	}
	return out, nil
}

// readsAtOnce is how many of a listing's sandboxes are read by ID at a time.
const readsAtOnce = 8

// errGone marks a listed sandbox that is not read, being deleted.
var errGone = errors.New("deleted")

// waitListed waits until Daytona's listing of the VM's sandboxes has the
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
				return fmt.Errorf("daytona: Daytona's listing does not show sandbox %s yet: %w", id, ctx.Err())
			}
			return fmt.Errorf("daytona: Daytona's listing still shows sandbox %s: %w", id, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// leftovers are the pool's sandboxes with no labels (unlabeled), each read
// again by its ID; a VM's alone when name is not empty.
func (d *Driver) leftovers(ctx context.Context, name string) ([]sandbox, error) {
	prefix := d.prefix()
	if name != "" {
		prefix = d.sandboxName(name)
	}
	all, err := d.api.named(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var out []sandbox
	for _, sb := range all {
		if n, ok := d.unlabeled(sb); !ok || name != "" && n != name {
			continue
		}
		fresh, err := d.api.sandbox(ctx, sb.ID)
		switch {
		case isNotFound(err):
		case err != nil:
			return nil, err
		default:
			if _, ok := d.unlabeled(fresh); ok {
				out = append(out, fresh)
			}
		}
	}
	return out, nil
}

// ofVM is every sandbox of the VM name: those labeled for it, and forks of
// its name with no labels.
func (d *Driver) ofVM(ctx context.Context, name string) ([]sandbox, error) {
	labeled, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return nil, err
	}
	unlabeled, err := d.leftovers(ctx, name)
	if err != nil {
		return nil, err
	}
	return append(labeled, unlabeled...), nil
}

// Destroy deletes every sandbox of the VM (ofVM), the VM's own last, and
// returns once Daytona no longer lists them. It then looks again for forks
// of what it deleted: a commit running at the same time may have made one
// the listing did not show yet. A VM already gone is not an error. A VM
// made from it is a fork under its own name that stands on its own, so a
// committed VM is destroyed whatever was made from it.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	// A name no VM can have has nothing to destroy.
	if valid := machine.ValidateName(inst.Name) == nil; !valid {
		return nil
	}
	all, err := d.ofVM(ctx, inst.Name)
	if err != nil {
		return err
	}
	vm, isVM := d.vms(all)[inst.Name]
	var order []sandbox
	for _, sb := range all {
		if !isVM || sb.ID != vm.ID {
			order = append(order, sb)
		}
	}
	if isVM {
		order = append(order, vm)
	}
	if !isVM && inst.ID != "" {
		// The listing lags a create: a VM made a moment ago may be read by
		// its ID alone. Only Daytona's not found is a VM gone; a read that
		// fails otherwise may leave the VM, so it fails the destroy.
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case isNotFound(err):
		case err != nil:
			return fmt.Errorf("daytona: destroy %s: read sandbox %s: %w", inst.Name, inst.ID, err)
		case live(sb) && d.ours(sb) && sb.Labels[labelInstance] == inst.Name:
			order = append(order, sb)
		}
	}
	deleted := map[string]bool{}
	for len(order) > 0 {
		for _, sb := range order {
			if err := d.removeSandbox(ctx, sb.ID); err != nil {
				return fmt.Errorf("daytona: destroy %s: %w", inst.Name, err)
			}
			deleted[sb.ID] = true
		}
		for _, sb := range order {
			if err := d.waitListed(ctx, inst.Name, sb.ID, false); err != nil {
				return fmt.Errorf("daytona: destroy %s: %w", inst.Name, err)
			}
		}
		again, err := d.ofVM(ctx, inst.Name)
		if err != nil {
			return fmt.Errorf("daytona: destroy %s: %w", inst.Name, err)
		}
		order = nil
		for _, sb := range again {
			if deleted[sb.ForkedFrom] && !deleted[sb.ID] {
				order = append(order, sb)
			}
		}
	}
	return nil
}

// removeSandbox deletes a sandbox and waits until Daytona reads it deleted,
// or gone. A running one is deleted as it is: nothing of it is kept.
func (d *Driver) removeSandbox(ctx context.Context, id string) error {
	if err := d.api.deleteSandbox(ctx, id); err != nil && !isNotFound(err) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case isNotFound(err) || err == nil && sb.Status == statusDeleted:
			return nil
		case err != nil:
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox %s is still %s: %w", id, sb.Status, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// stopAndWait stops a sandbox that runs and waits until it has. A running
// one has systemd killed and its writes flushed first (haltScript); a
// guest that does not answer is stopped all the same.
func (d *Driver) stopAndWait(ctx context.Context, id string) error {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return err
	}
	switch sb.Status {
	case statusStopped:
		return nil
	case statusStopping:
	default:
		m := newMachine(d.api, sb, sb.Labels[labelInstance], d.poll)
		if sb.runs() {
			m.haltQuietly(ctx)
		}
		if err := m.stopSandbox(ctx); err != nil {
			return err
		}
	}
	_, err = waitFor(ctx, d.api, id, d.poll, statusStopped)
	return err
}

// starting are the statuses of a sandbox on its way to running of its own.
var starting = map[string]bool{"queued": true, "pending": true, "assigned": true, "booting": true}

// waitFor reads the sandbox until it is in one of states, and fails on a
// failed, lost, or deleted sandbox, or after waitLimit.
func waitFor(ctx context.Context, a *api, id string, poll time.Duration, states ...string) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := a.sandbox(ctx, id)
		switch {
		case err != nil:
			return sb, err
		case slices.Contains(states, sb.Status):
			return sb, nil
		case sb.Status == statusFailed || sb.Status == statusLost || !live(sb):
			return sb, fmt.Errorf("daytona: sandbox %s is %s, not %s: %s", id, sb.Status, strings.Join(states, " or "), sb.Error)
		}
		select {
		case <-ctx.Done():
			return sb, fmt.Errorf("daytona: sandbox %s is still %s, not %s: %w", id, sb.Status, strings.Join(states, " or "), ctx.Err())
		case <-time.After(poll):
		}
	}
}

// Start starts the stopped sandbox, or resumes one paused, waits until it
// runs, restarts its timeout's countdown, and has systemd run in it, which
// a resume finds still running and a start launches again, waiting until
// it is launched, not for its boot to finish. Daytona runs the sandbox, so
// Boot is Start. A committed VM is not refused: Daytona can't tell it from
// any stopped one, and the caller never starts one.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("daytona: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.Status == statusStopping || sb.Status == statusPausing {
		if sb, err = waitFor(ctx, d.api, sb.ID, d.poll, statusStopped, statusPaused); err != nil {
			return nil, err
		}
	}
	// undo takes back the transition this call made, and only that: a
	// start is stopped and a resume paused again, so a start that fails is
	// not left running, and one running before the call is left as it was.
	var undo func(context.Context) error
	// cold is a boot this call started: only one may be restarted to bring
	// back a toolbox that does not answer (ready).
	cold := false
	id := sb.ID
	switch {
	case sb.Status == statusPaused:
		if err := d.api.resume(ctx, id); err != nil {
			return nil, fmt.Errorf("daytona: resume %s: %w", inst.Name, err)
		}
		undo = func(ctx context.Context) error { return d.pauseAndWait(ctx, id) }
	case sb.Status == statusRunning || starting[sb.Status]:
	default:
		if err := d.api.start(ctx, id); err != nil {
			return nil, fmt.Errorf("daytona: start %s: %w", inst.Name, err)
		}
		undo = func(ctx context.Context) error { return d.stopAndWait(ctx, id) }
		cold = true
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
	if sb, err = waitFor(ctx, d.api, id, d.poll, statusRunning); err != nil {
		return fail(err)
	}
	if err := d.api.renew(ctx, id); err != nil {
		return fail(fmt.Errorf("daytona: %s's lifecycle: %w", inst.Name, err))
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "daytona: %s (%s) is running\n", inst.Name, sb.Name)
	}
	m := newMachine(d.api, sb, inst.Name, d.poll)
	if err := m.ready(ctx, cold); err != nil {
		return fail(err)
	}
	// A fence set while the sandbox was stopped is applied as it starts:
	// it runs with it in place, or is not left running. It is waited for
	// after ready, which may boot the sandbox again.
	if fence, err := d.fence(ctx, id); err != nil {
		return fail(err)
	} else if fence != nil {
		if _, err := d.waitFence(ctx, id, fence, true); err != nil {
			return fail(fmt.Errorf("daytona: start %s: %w", inst.Name, err))
		}
	}
	// One whose systemd is not launched is not left running.
	if err := m.launchSystemd(ctx); err != nil {
		return fail(err)
	}
	return m, nil
}

// pauseAndWait pauses a running sandbox and waits until it has.
func (d *Driver) pauseAndWait(ctx context.Context, id string) error {
	if err := d.api.pause(ctx, id); err != nil {
		return err
	}
	_, err := waitFor(ctx, d.api, id, d.poll, statusPaused)
	return err
}

// Boot is Start, since Daytona runs the sandbox, but for one paused (or
// pausing), which is machine.ErrPaused: it is held, and Start resumes it.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.Status == statusPaused || sb.Status == statusPausing {
		return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	}
	return d.Start(ctx, inst, opts)
}

// State is the sandbox's as Daytona has it: running, paused (or pausing),
// which Start resumes, or else stopped. A VM gone is stopped. One starting
// is read until it runs or stops (settled).
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound), errors.Is(err, ErrCommitInterrupted):
		// A VM whose commit was interrupted is its forks, all stopped: so
		// it is committed again, which recovers it, or destroyed.
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	}
	if sb, err = d.settled(ctx, sb); err != nil {
		return "", err
	}
	switch sb.Status {
	case statusRunning:
		return machine.StateRunning, nil
	case statusPaused, statusPausing:
		return machine.StatePaused, nil
	}
	return machine.StateStopped, nil
}

// startingLimit bounds a wait for a sandbox read starting to settle.
var startingLimit = 2 * time.Minute

// settled is the sandbox once it is no longer starting. A read by ID
// right after a start was seen to answer an earlier status: a start that
// had waited for running, and whose toolbox then answered, was read
// assigned 0.1 s later and running again 1 s after that (Dec 8, 2026). So
// a starting sandbox is on its way to running, not stopped, and is read
// until it runs or stops.
func (d *Driver) settled(ctx context.Context, sb sandbox) (sandbox, error) {
	if !starting[sb.Status] {
		return sb, nil
	}
	ctx, cancel := context.WithTimeout(ctx, startingLimit)
	defer cancel()
	return waitFor(ctx, d.api, sb.ID, d.poll, statusRunning, statusPaused, statusPausing, statusStopping, statusStopped)
}

// Attach is the running sandbox's machine, and restarts its timeout's
// countdown where it can. One paused (or pausing) is machine.ErrPaused, and is left
// paused: Start alone resumes it. One starting is waited for (settled).
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return nil, fmt.Errorf("daytona: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	}
	if sb, err = d.settled(ctx, sb); err != nil {
		return nil, err
	}
	switch sb.Status {
	case statusRunning:
	case statusPaused, statusPausing:
		return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	default:
		return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrNotRunning)
	}
	// The countdown is restarted where Daytona takes it: a renew that fails
	// leaves the VM running as it is, its last start's 24 h still to run,
	// and fails no guest operation.
	_ = d.api.renew(ctx, sb.ID)
	return newMachine(d.api, sb, inst.Name, d.poll), nil
}

// Commit makes the stopped VM's disk the committed VM: a fork of its
// sandbox, labeled as the VM, holding its fence, and the sandbox itself
// deleted, so the committed VM has an identity of its own. Daytona revokes
// no token it signed, and a service token names its sandbox: a token from
// before reaches a sandbox gone (404, Dec 5, 2026), never the committed
// VM, even if it ran again. A fork of a stopped sandbox took 3 s. A VM
// created from the committed one is a fork of its disk too. Nothing records
// the commit (ADR 26-11-03-606).
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, ErrCommitInterrupted) {
		return d.recoverCommit(ctx, inst.Name)
	}
	if err != nil {
		return machine.Instance{}, err
	}
	if sb.Status != statusStopped {
		return machine.Instance{}, fmt.Errorf("daytona: commit needs a stopped VM; %s is %s", inst.Name, sb.Status)
	}
	fence, err := d.fence(ctx, sb.ID)
	if err != nil {
		return machine.Instance{}, err
	}
	// Everything up to the old sandbox's delete is done within commitWindow,
	// so a later commit can tell that a fork older than that is of a commit
	// that ended, or whose process died, and never deletes it.
	pre, cancelPre := context.WithTimeout(ctx, commitWindow)
	defer cancelPre()
	id, err := d.api.fork(pre, sb.ID, d.sandboxName(inst.Name))
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: fork it: %w", inst.Name, err)
	}
	// Until the old sandbox goes it is the older, so the VM; a commit that
	// fails leaves it so, and the fork is removed. A fork whose removal
	// fails is labeled yielded, as it may not be fully prepared: it never
	// counts, no election picks it, and the next commit removes it
	// (clearLeftovers), so it never blocks a later commit.
	undo := func(cause error) (machine.Instance, error) {
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if err := d.removeSandbox(undoCtx, id); err != nil {
			if lerr := d.api.setLabels(undoCtx, id, withPhase(sb.Labels, phaseYielded)); lerr != nil {
				return machine.Instance{}, fmt.Errorf("%w (and its fork %s is left: %w; labeling it yielded failed too: %w)", cause, id, err, lerr)
			}
			return machine.Instance{}, fmt.Errorf("%w (and its fork %s is left, labeled yielded: %w)", cause, id, err)
		}
		return machine.Instance{}, cause
	}
	// A candidate, whatever phase the VM's last commit left on the sandbox
	// it forked, one generation past it.
	candidate := withPhase(sb.Labels, phaseCandidate)
	candidate[labelGeneration] = strconv.Itoa(generation(sb) + 1)
	if err := d.api.setLabels(pre, id, candidate); err != nil {
		return undo(fmt.Errorf("daytona: commit %s: label its fork: %w", inst.Name, err))
	}
	if _, err := waitFor(pre, d.api, id, d.poll, statusStopped); err != nil {
		return undo(fmt.Errorf("daytona: commit %s: %w", inst.Name, err))
	}
	if err := d.api.renew(pre, id); err != nil {
		return undo(fmt.Errorf("daytona: commit %s: its fork's lifecycle: %w", inst.Name, err))
	}
	if _, err := d.setFence(pre, id, fence); err != nil {
		return undo(fmt.Errorf("daytona: commit %s: fence its fork: %w", inst.Name, err))
	}
	if err := d.waitListed(pre, inst.Name, id, true); err != nil {
		return undo(fmt.Errorf("daytona: commit %s: %w", inst.Name, err))
	}
	// Two commits of one VM may each fork it. The oldest fork of the old
	// sandbox is the committed VM, for every one of them: a commit whose
	// fork is not gives way to it.
	winner, err := d.commitWinner(pre, inst.Name, sb.ID, id)
	if err != nil {
		return undo(fmt.Errorf("daytona: commit %s: %w", inst.Name, err))
	}
	if winner != id {
		return d.giveWay(ctx, inst.Name, sb.ID, id, winner, candidate, fence)
	}
	// The old sandbox is read while the fork is still a candidate, which no
	// recovery publishes and nothing takes for the VM: with it gone already,
	// another commit holds the VM's disk or the VM was destroyed, and the
	// fork is removed either way.
	switch gone, err := d.sourceGone(pre, sb.ID); {
	case err != nil:
		return undo(fmt.Errorf("daytona: commit %s: read its old sandbox: %w", inst.Name, err))
	case gone:
		return d.bowOut(ctx, inst.Name, sb.ID, id, candidate, fence)
	}
	// From here a commit says where it is, on its fork, read by ID: one
	// publishing reads the old sandbox, and either deletes it and is
	// published, or finds it gone and yields. The others wait while any
	// fork is publishing, so each commit returns the oldest published fork,
	// the VM. Once the old sandbox may be gone, no commit or recovery
	// removes a fork that has said publishing, whatever the others' labels
	// say: only a destroy does.
	if err := d.api.setLabels(pre, id, withPhase(candidate, phasePublishing)); err != nil {
		// The write may have been made all the same: the fork is removed
		// only with the old sandbox read there.
		cause := fmt.Errorf("daytona: commit %s: label its fork publishing: %w", inst.Name, err)
		if gone, gerr := d.sourceGone(ctx, sb.ID); gerr == nil && !gone {
			return undo(cause)
		}
		return machine.Instance{}, d.abandon(ctx, id, candidate, cause)
	}
	commitStep("elected", id)
	// Publishing, the fork is removed only with the old sandbox read
	// there: once that is gone, the fork may be the VM's only disk, and a
	// recovery may have published it (recoverCommit).
	switch gone, err := d.sourceGone(pre, sb.ID); {
	case err != nil:
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: read its old sandbox: %w", inst.Name, err))
	case gone:
		return d.yield(ctx, inst.Name, sb.ID, id, candidate, fence)
	}
	commitStep("read", id)
	// The old sandbox is there, so a fork an earlier commit abandoned or
	// left yielded is not the VM's disk: it goes before the old sandbox
	// does, since once that is gone an abandoned fork counts, and a
	// recovery could take its older disk over this commit's fork. One that
	// can't be removed fails the commit, the old sandbox still the VM.
	//
	// Reading the old sandbox there says nothing of a delete still pending
	// from one of those commits. So from here this commit keeps its fork
	// however it fails: it may be the only one left when that delete lands.
	if err := d.clearLeftovers(pre, inst.Name, sb.ID, id); err != nil {
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: %w", inst.Name, err))
	}
	// The waits above take time, so both are read again: a VM started since
	// is not deleted, even one stopped again, whose writes the fork lacks;
	// nor is the old sandbox once the fork is gone, which a destroy deletes
	// first.
	switch old, err := d.api.sandbox(pre, sb.ID); {
	case err != nil && !isNotFound(err):
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: read its old sandbox: %w", inst.Name, err))
	case err == nil && live(old) && old.Status != statusStopped:
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit needs a stopped VM; %s is %s now", inst.Name, old.Status))
	case err == nil && live(old) && !old.Started.Equal(sb.Started):
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: it was started while it was committed", inst.Name))
	}
	switch fork, err := d.api.sandbox(pre, id); {
	case isNotFound(err) || err == nil && !live(fork):
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: its fork %s was removed while it was committed", inst.Name, id)
	case err != nil:
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: read its fork: %w", inst.Name, err))
	}
	// The fork is the VM's disk now. One another commit deleted first is
	// gone all the same. A delete that fails may have been made, or may yet
	// be, so the fork is kept, abandoned, even with the old sandbox read
	// there: that one is still the VM until it goes, and the next commit
	// removes the abandoned fork.
	if err := d.removeSandbox(pre, sb.ID); err != nil {
		return machine.Instance{}, d.abandon(ctx, id, candidate, fmt.Errorf("daytona: commit %s: delete its old sandbox: %w", inst.Name, err))
	}
	if err := d.publish(ctx, id, candidate); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: label its fork %s published: %w (%w)", inst.Name, id, err, ErrCommitInterrupted)
	}
	if err := d.waitListed(ctx, inst.Name, sb.ID, false); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", inst.Name, err)
	}
	commitStep("published", id)
	vm, err := d.awaitPublished(ctx, inst.Name, sb.ID, id)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", inst.Name, err)
	}
	// Another commit may have deleted the old sandbox too, and its fork be
	// older, so the VM. This one's is left, published: it is a fork certain
	// to hold the disk, which only a destroy removes.
	if vm.ID == id {
		return d.read(ctx, id, inst.Name, fence)
	}
	out := d.instance(inst.Name, vm)
	out.Egress = fence
	return out, nil
}

// sourceGone reads the old sandbox src by ID, trying a few times, and
// reports whether it is gone.
func (d *Driver) sourceGone(ctx context.Context, src string) (bool, error) {
	var err error
	for range 3 {
		var sb sandbox
		sb, err = d.api.sandbox(ctx, src)
		switch {
		case isNotFound(err):
			return true, nil
		case err == nil:
			return !live(sb), nil
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(d.poll):
		}
	}
	return false, err
}

// publish labels a commit's fork published, trying a few times: past the
// old sandbox's delete, a fork not published is a commit interrupted.
func (d *Driver) publish(ctx context.Context, id string, candidate map[string]string) error {
	var err error
	for range 3 {
		if err = d.api.setLabels(ctx, id, withPhase(candidate, phasePublished)); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(d.poll):
		}
	}
	return err
}

// abandon ends a commit that keeps its fork, which may be, or may become,
// the VM's only disk: it could not tell whether the old sandbox is still
// there, or a delete of that one may be pending. The fork is not removed, but its commit is over, so it is labeled
// abandoned (tried a few times). While the old sandbox stands, an
// abandoned fork never counts, no election picks it (commitWinner), and no
// commit waits on it (awaitPublished), so a failed commit never blocks a
// later one; the next commit that reads the old sandbox there removes it
// (clearLeftovers), and Destroy does too. Once the old sandbox is gone it
// counts as a publishing fork does (resolve): it was fully prepared, and a
// recovery may have published it before this label replaced that one, so
// it may be the VM's only disk, and recovery publishes it again. If the
// label write fails as well, the fork is left as it was and the error says
// so.
func (d *Driver) abandon(ctx context.Context, id string, candidate map[string]string, cause error) error {
	ctx = context.WithoutCancel(ctx)
	var err error
	for range 3 {
		if err = d.api.setLabels(ctx, id, withPhase(candidate, phaseAbandoned)); err == nil {
			return fmt.Errorf("%w; its fork %s is kept, labeled abandoned", cause, id)
		}
		time.Sleep(d.poll)
	}
	return fmt.Errorf("%w; its fork %s is kept, and labeling it abandoned failed too: %w", cause, id, err)
}

// commitWindow bounds a commit from its fork to its delete of the old
// sandbox. A healthy one took seconds (Dec 5, 2026).
var commitWindow = 10 * time.Minute

// outlived reports whether fork was made so long before own that its commit
// can no longer delete the old sandbox (commitWindow). Both times are
// Daytona's, so no clock of the host's is compared with them.
func outlived(fork, own sandbox) bool { return own.Created.Sub(fork.Created) > commitWindow }

// clearLeftovers removes the forks of the old sandbox src that earlier
// commits abandoned, left yielded, or died holding (outlived), labeled or
// not. The caller has read src there, so none is the VM's disk: while src
// stands, a fork is yielded only by an undo that could not remove it.
func (d *Driver) clearLeftovers(ctx context.Context, name, src, own string) error {
	mine, err := d.api.sandbox(ctx, own)
	if err != nil {
		return err
	}
	all, err := d.ofVM(ctx, name)
	if err != nil {
		return err
	}
	for _, sb := range all {
		phase := sb.Labels[labelCommit]
		if sb.ForkedFrom != src || sb.ID == own || phase != phaseAbandoned && phase != phaseYielded && !outlived(sb, mine) {
			continue
		}
		if err := d.removeSandbox(ctx, sb.ID); err != nil {
			return fmt.Errorf("remove the fork %s an earlier commit left (phase %q): %w", sb.ID, phase, err)
		}
	}
	return nil
}

// recoverCommit finishes a commit of the VM name that was interrupted
// after it deleted the sandbox it forked (ErrCommitInterrupted): the
// oldest publishing or abandoned fork, one its commit fully prepared and no
// longer removes, is published, as the commit would have, and returned,
// committed. The others are left as they are: any of them may be the fork
// of the commit that deleted the old sandbox. A candidate is never published
// here: its commit may still be preparing it. A commit still running
// alongside settles on the oldest published fork.
func (d *Driver) recoverCommit(ctx context.Context, name string) (machine.Instance, error) {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return machine.Instance{}, err
	}
	_, interrupted := d.resolve(all)
	cut, ok := interrupted[name]
	if !ok {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: recover it: the interrupted commit is no longer there", name)
	}
	vm := cut[0]
	if err := d.publish(ctx, vm.ID, vm.Labels); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: recover it: label %s published: %w (%w)", name, vm.ID, err, ErrCommitInterrupted)
	}
	fence, err := d.fence(ctx, vm.ID)
	if err != nil {
		return machine.Instance{}, err
	}
	return d.read(ctx, vm.ID, name, fence)
}

// The phases of a commit's fork (labelCommit).
const (
	phaseCandidate  = "candidate"
	phasePublishing = "publishing"
	phasePublished  = "published"
	phaseYielded    = "yielded"
	phaseAbandoned  = "abandoned"
)

// withPhase is labels with labelCommit set to phase.
func withPhase(labels map[string]string, phase string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		if k != labelCommit {
			out[k] = v
		}
	}
	out[labelCommit] = phase
	return out
}

// commitStep, in a test, is called as a commit passes a step of its
// publication, with its fork's ID: a test holds a commit there to order it
// against another.
var commitStep = func(_, _ string) {}

// settleLimit bounds a commit's wait for the other forks of the old
// sandbox to finish publishing.
var settleLimit = 2 * time.Minute

// errNonePublished is an old sandbox gone with no fork of it published or
// being published.
var errNonePublished = errors.New("no commit's fork of it is published")

// awaitPublished waits until no fork of the old sandbox src but own is
// publishing, and returns the oldest published one, the VM: one publishing
// may yet delete src, and an older one may yet be published. A fork that
// has not started publishing by then never will, as src is gone. Each fork
// is read by ID (listed). None published is errNonePublished: src went
// otherwise.
func (d *Driver) awaitPublished(ctx context.Context, name, src, own string) (sandbox, error) {
	waitCtx, cancel := context.WithTimeout(ctx, settleLimit)
	defer cancel()
	for {
		all, err := d.listed(waitCtx, d.poolLabels(name))
		if err == nil {
			pending := false
			var vm *sandbox
			for i, sb := range all {
				if sb.ForkedFrom != src {
					continue
				}
				switch sb.Labels[labelCommit] {
				case phasePublishing:
					pending = pending || sb.ID != own
				case phasePublished:
					if vm == nil || older(sb, *vm) {
						vm = &all[i]
					}
				}
			}
			switch {
			case !pending && vm != nil:
				return *vm, nil
			case !pending:
				return sandbox{}, fmt.Errorf("its old sandbox %s is gone, and %w", src, errNonePublished)
			}
		}
		select {
		case <-waitCtx.Done():
			if err == nil {
				err = waitCtx.Err()
			}
			return sandbox{}, fmt.Errorf("waiting for the other commits of the old sandbox %s: %w", src, err)
		case <-time.After(d.poll):
		}
	}
}

// leaveFor returns vm, the VM, and removes the commit's own fork, a
// candidate, marked yielded first so one whose removal fails is removed by
// the next commit or a destroy.
func (d *Driver) leaveFor(ctx context.Context, name, own string, ownLabels map[string]string, vm sandbox, fence *machine.Egress) (machine.Instance, error) {
	if err := d.api.setLabels(ctx, own, withPhase(ownLabels, phaseYielded)); err == nil {
		_ = d.removeSandbox(ctx, own)
	}
	inst := d.instance(name, vm)
	inst.Egress = fence
	return inst, nil
}

// commitWinner is the ID of the oldest live fork of the sandbox src labeled
// as the VM: the committed VM, whichever commit made it. A fork an earlier
// commit abandoned or left yielded, or one outlived by own, is not in the
// running: its commit is over, or its process died.
func (d *Driver) commitWinner(ctx context.Context, name, src, own string) (string, error) {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(all, func(sb sandbox) bool { return sb.ID == own })
	if i < 0 {
		return "", fmt.Errorf("daytona lists no fork %s of sandbox %s", own, src)
	}
	mine, winner := all[i], all[i]
	for _, sb := range all {
		if phase := sb.Labels[labelCommit]; sb.ForkedFrom == src && phase != phaseAbandoned && phase != phaseYielded && !outlived(sb, mine) && older(sb, winner) {
			winner = sb
		}
	}
	return winner.ID, nil
}

// giveWay ends a commit whose fork lost the election to another's while the
// old sandbox src was still there: its own fork is removed, and once src
// is gone it returns the VM, the oldest published fork, so every commit of
// the VM returns the one committed VM. A winner that fails, and so never
// deletes src, fails this commit too. A losing fork is never the VM's
// disk: one whose removal fails is labeled yielded, so no election picks
// it, and the next commit removes it (clearLeftovers).
func (d *Driver) giveWay(ctx context.Context, name, src, own, winner string, candidate map[string]string, fence *machine.Egress) (machine.Instance, error) {
	commitStep("losing", own)
	if err := d.removeSandbox(ctx, own); err != nil {
		cause := fmt.Errorf("daytona: commit %s: remove its fork %s, which lost to %s: %w", name, own, winner, err)
		if lerr := d.api.setLabels(context.WithoutCancel(ctx), own, withPhase(candidate, phaseYielded)); lerr != nil {
			return machine.Instance{}, fmt.Errorf("%w; labeling it yielded failed too: %w", cause, lerr)
		}
		return machine.Instance{}, fmt.Errorf("%w; it is left, labeled yielded", cause)
	}
	if err := d.waitListed(ctx, name, own, false); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", name, err)
	}
	if err := d.waitListed(ctx, name, src, false); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: another commit's fork %s won, and the old sandbox is still there (if that commit's process died, commit again %s after it began): %w", name, winner, commitWindow, err)
	}
	vm, err := d.awaitPublished(ctx, name, src, own)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w", name, err)
	}
	inst := d.instance(name, vm)
	inst.Egress = fence
	return inst, nil
}

// bowOut ends a commit that found the old sandbox src deleted while its fork
// was still a candidate, and so never the VM's disk: the fork is removed,
// and the commit returns the VM, the oldest published fork. With no fork
// published, being published, or abandoned, no commit deleted src: the VM
// was destroyed, and a destroy may not have listed this fork.
func (d *Driver) bowOut(ctx context.Context, name, src, own string, candidate map[string]string, fence *machine.Egress) (machine.Instance, error) {
	vm, err := d.awaitPublished(ctx, name, src, own)
	if err == nil {
		return d.leaveFor(ctx, name, own, candidate, vm, fence)
	}
	cause := fmt.Errorf("daytona: commit %s: %w", name, err)
	if errors.Is(err, errNonePublished) {
		all, lerr := d.listed(ctx, d.poolLabels(name))
		if lerr == nil && !slices.ContainsFunc(all, func(sb sandbox) bool {
			return sb.ForkedFrom == src && sb.ID != own && sb.Labels[labelCommit] == phaseAbandoned
		}) {
			cause = fmt.Errorf("daytona: commit %s: it was removed while it was committed: %w", name, machine.ErrNotFound)
		}
	}
	if rerr := d.removeSandbox(context.WithoutCancel(ctx), own); rerr != nil {
		return machine.Instance{}, fmt.Errorf("%w (and its fork %s is left, a candidate: %w)", cause, own, rerr)
	}
	return machine.Instance{}, cause
}

// yield ends a commit whose fork is publishing and which then found the old
// sandbox src already deleted: its fork is marked yielded, so it is not
// taken for the VM and no commit waits on it, and the VM, the oldest
// published fork, is returned. The fork is not removed: a recovery may have
// published it before the yielded label replaced that one. If no VM is
// known, it is labeled publishing again, so recovery can publish it
// (recoverCommit). A destroy removes it, as it was listed before it was
// publishing.
func (d *Driver) yield(ctx context.Context, name, src, own string, candidate map[string]string, fence *machine.Egress) (machine.Instance, error) {
	if err := d.api.setLabels(ctx, own, withPhase(candidate, phaseYielded)); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: label its fork yielded: %w", name, err)
	}
	commitStep("yielded", own)
	vm, err := d.awaitPublished(ctx, name, src, own)
	if err != nil {
		if lerr := d.api.setLabels(context.WithoutCancel(ctx), own, withPhase(candidate, phasePublishing)); lerr != nil {
			return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w (and its fork %s is left yielded: %w)", name, err, own, lerr)
		}
		return machine.Instance{}, fmt.Errorf("daytona: commit %s: %w; its fork %s is kept", name, err, own)
	}
	inst := d.instance(name, vm)
	inst.Egress = fence
	return inst, nil
}

// Upgrade is refused: the driver lists no data volume to keep across one.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: an upgrade needs a data volume: %w", machine.ErrUnsupported)
}

// View is unsupported: the driver opens no window on a guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error {
	return fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
}

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error {
	return fmt.Errorf("daytona: a window: %w", machine.ErrUnsupported)
}

// Caches lists none: no cache volume.
func (*Driver) Caches(context.Context) ([]machine.Cache, error) { return nil, nil }

func (*Driver) SaveCache(context.Context, machine.Instance, machine.CacheSave) (machine.Cache, error) {
	return machine.Cache{}, fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
}

func (*Driver) DeleteCache(context.Context, string) error {
	return fmt.Errorf("daytona: a cache volume: %w", machine.ErrUnsupported)
}

// IssueKey can't: Daytona v2 makes a project API key only for a signed-in
// person's session, and refuses an API key that asks (401; "Management
// routes that act on behalf of a person ... reject API keys", its API keys
// page, read Dec 5, 2026).
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("daytona: Daytona makes keys only for a signed-in person: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("daytona: it issues no keys: %w", machine.ErrCannotIssue)
}
