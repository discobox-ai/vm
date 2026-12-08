// Package engine is disco-vm as a library: VMs and their lifecycle over one
// machine.Driver (ADR 26-11-03-606). The CLI is a thin layer over it, and a
// discobox provider embeds it the same way.
//
// The engine keeps no state (ADR 26-10-23-417). Every VM is the driver's,
// which keeps it in its provider, so any process
// with the provider's credentials sees the same ones, and nothing the engine
// knows can disagree with what the provider has. There is no daemon either: a
// running instance is the provider's (boxd's API, the Docker daemon), or a
// shim's that the driver starts (vz, hcs), and every call attaches to it
// through the driver.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// Engine is one pool, over a driver made for it.
//
// Forwards and From are the embedder's: the program that embeds the engine
// sets them on the Engine it opens, and no CreateOptions carries either, so a
// request a pool makes of an engine served to it sets neither (discobox's
// ADR 26-11-11-963 §§3, 5, 9). They are the only way a VM the engine makes
// reaches another pool: each may name a VM of another pool of the driver's,
// on a driver that lists Capabilities.AcrossPools.
type Engine struct {
	Driver machine.Driver
	// Pool is the driver's pool, which every VM the engine reads and
	// makes is in.
	Pool string
	// Forwards are served on every VM Create makes, whenever it runs,
	// each to a host socket or to another instance's agent or service
	// port, of the pool or of another (Forward.Pool); the driver must list
	// Capabilities.Ports.
	Forwards []machine.Forward
	// From, where set, is the committed VM that a VM created with no
	// CreateOptions.From, or upgraded with no UpgradeOptions.From, is a copy
	// of, in place of the driver's base: one the embedder found with an
	// engine on its pool (Instance.Pool), which may be another of the
	// driver's. The driver must report Capabilities.Commit.
	From *Instance
}

// Open is an engine over driver, which was made for pool (an empty
// pool is machine.DefaultPool).
func Open(driver machine.Driver, pool string) (*Engine, error) {
	if pool == "" {
		pool = machine.DefaultPool
	}
	if err := machine.ValidatePool(pool); err != nil {
		return nil, err
	}
	return &Engine{Driver: driver, Pool: pool}, nil
}

// ErrNotFound reports an unknown instance.
var ErrNotFound = errors.New("instance not found")

// State is an instance's power state.
type State string

const (
	Stopped State = State(machine.StateStopped)
	Running State = State(machine.StateRunning)
	// Paused is an instance paused (machine.StatePaused): Start resumes
	// it, and nothing else does; Stop resumes it and shuts it down.
	Paused State = State(machine.StatePaused)
	// Unknown is an instance whose provider could not be asked.
	Unknown State = "unknown"
)

// Instance is one VM, committed or not, as its driver keeps it.
type Instance = machine.Instance

// CreateOptions describes a new VM.
type CreateOptions struct {
	// Name is the VM's name, unique in the pool; empty is a random one.
	Name string
	// From names the committed VM the new one is a copy of; empty is a
	// fresh VM from the driver's base. That it is committed is the caller's
	// to know. The driver must report Capabilities.Commit.
	From   string
	CPUs   int
	Memory uint64
	// Bare asks for an instance that holds nothing of the provider's
	// account (machine.InstanceSpec.Bare); the driver must strip one or
	// give none anything (Capabilities.Bare). Networks places it on
	// networks of the caller's; the driver must report
	// Capabilities.Networks.
	Bare     bool
	Networks []string
	// URLs asks for each of the service's URLs, on or off, strictly or not
	// (machine.InstanceSpec.URLs); the zero value is the driver's default. A
	// strict request the driver cannot meet (Capabilities.URLs) is refused.
	URLs machine.URLRequests
	// Egress fences what the instance reaches beyond its networks, from
	// before Create returns (machine.InstanceSpec); nil is the provider's
	// default. The driver must hold the fence (Capabilities.Fences).
	Egress *machine.Egress
	// Data and Cache are the instance's volumes, mounted at
	// machine.VolumePath; nil is none. The driver must list each in
	// Capabilities.Volumes. Cache.Generation is the driver's to report.
	Data  *machine.DataVolume
	Cache *machine.CacheVolume
	// Start asks for the VM running when Create returns, as Start with
	// these options leaves it, its guest told where its service listens;
	// nil leaves it stopped. Its Timeout bounds the whole create.
	Start *StartOptions
}

// Create makes a VM: a copy of the committed VM opts.From, of the pool, or
// else of the embedder's From, or else a fresh one from the driver's base. It
// carries the embedder's Forwards. With opts.Start the driver makes it
// running (machine.InstanceSpec.Start, ADR 26-11-23-458), and its guest is
// told where its service listens, as Start tells it; a VM whose guest
// cannot be told is removed, so a create asked to start leaves a running VM
// or none.
func (e *Engine) Create(ctx context.Context, opts CreateOptions) (Instance, error) {
	if err := e.checkForwards(e.Forwards); err != nil {
		return Instance{}, err
	}
	if opts.Start != nil {
		if err := e.CheckGUI(opts.Start.GUI); err != nil {
			return Instance{}, err
		}
	}
	if opts.Bare && !e.Driver.Capabilities().Bare.Strips() {
		return Instance{}, fmt.Errorf("driver %s cannot make an instance that holds nothing of its provider's account: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if len(opts.Networks) > 0 && !e.Driver.Capabilities().Networks {
		return Instance{}, fmt.Errorf("driver %s cannot place an instance on networks: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if err := opts.URLs.Check(e.Driver.Capabilities().URLs); err != nil {
		return Instance{}, fmt.Errorf("driver %s: %w", e.Driver.Name(), err)
	}
	if !e.Driver.Capabilities().Fences(opts.Egress) {
		switch {
		case len(opts.Egress.Allow) == 0:
			return Instance{}, fmt.Errorf("driver %s cannot fence an instance to nothing beyond its networks: %w", e.Driver.Name(), machine.ErrUnsupported)
		case opts.Egress.CloseDNS && slices.Contains(e.Driver.Capabilities().Egress, machine.EgressAllow):
			return Instance{}, fmt.Errorf("driver %s cannot close DNS in an instance's fence: %w", e.Driver.Name(), machine.ErrUnsupported)
		}
		return Instance{}, fmt.Errorf("driver %s cannot fence an instance's egress to a list: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if err := e.checkVolumes(opts.Data, opts.Cache); err != nil {
		return Instance{}, err
	}
	spec := machine.InstanceSpec{
		Name: opts.Name, CPUs: opts.CPUs, Memory: opts.Memory, Forwards: e.Forwards,
		Bare: opts.Bare, Networks: opts.Networks, URLs: opts.URLs, Egress: opts.Egress,
	}
	if opts.Data != nil {
		spec.Data = &machine.DataVolume{Bytes: opts.Data.Bytes}
	}
	if opts.Cache != nil {
		spec.Cache = &machine.CacheVolume{Key: opts.Cache.Key, Bytes: opts.Cache.Bytes}
	}
	if opts.From != "" {
		if !e.Driver.Capabilities().Commit {
			return Instance{}, fmt.Errorf("driver %s cannot create a VM from a committed one: %w", e.Driver.Name(), machine.ErrUnsupported)
		}
		from, err := e.Get(ctx, opts.From)
		if err != nil {
			return Instance{}, err
		}
		if state := e.State(ctx, from); state != Stopped {
			return Instance{}, fmt.Errorf("instance %s is %s; stop and commit it to create from it", from.Name, state)
		}
		spec.From = &from
	} else if e.From != nil {
		from, err := e.embedderFrom()
		if err != nil {
			return Instance{}, err
		}
		spec.From = from
	}
	if spec.Name == "" {
		spec.Name = fsutil.RandomHex(6)
	}
	for _, f := range e.Forwards {
		if f.Peer() && f.Instance == spec.Name && !machine.OtherPool(f.Pool, e.Pool) {
			return Instance{}, fmt.Errorf("port %d forwards to instance %s itself", f.Port, f.Instance)
		}
	}
	if opts.Start == nil {
		return e.Driver.Create(ctx, spec)
	}
	timeout := opts.Start.Timeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	spec.Start = &machine.BootOptions{GUI: opts.Start.GUI, Title: "disco-vm: " + spec.Name}
	inst, err := e.Driver.Create(ctx, spec)
	if err != nil {
		return Instance{}, err
	}
	m, err := e.Driver.Attach(ctx, inst)
	if err != nil {
		err = fmt.Errorf("instance %s was created started, but it could not be attached: %w", inst.Name, err)
	} else {
		err = e.announceService(ctx, inst, m)
	}
	if err != nil {
		if destroyErr := e.Driver.Destroy(context.WithoutCancel(ctx), inst); destroyErr != nil {
			return Instance{}, fmt.Errorf("instance %s was created started, but its guest could not be told where its service listens, and removing it failed, so it may still be there; remove it: %w", inst.Name, errors.Join(err, destroyErr))
		}
		return Instance{}, fmt.Errorf("instance %s was created started, but its guest could not be told where its service listens, so it was removed: %w", inst.Name, err)
	}
	return inst, nil
}

// embedderFrom is the embedder's From, refused where the driver cannot copy
// it. Whether it runs is the driver's to refuse: it may be another pool's,
// which this engine's driver does not attach to.
func (e *Engine) embedderFrom() (*Instance, error) {
	caps := e.Driver.Capabilities()
	if !caps.Commit {
		return nil, fmt.Errorf("driver %s cannot create a VM from a committed one: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if err := e.checkPool(e.From.Pool); err != nil {
		return nil, fmt.Errorf("the committed VM %s: %w", e.From.Name, err)
	}
	from := *e.From
	if from.Pool == "" {
		from.Pool = e.Pool
	}
	return &from, nil
}

// checkPool refuses a pool, a From's or a Forward's, that is another than
// the engine's on a driver that reaches no other.
func (e *Engine) checkPool(pool string) error {
	if !machine.OtherPool(pool, e.Pool) {
		return nil
	}
	if err := machine.ValidatePool(pool); err != nil {
		return err
	}
	if !e.Driver.Capabilities().AcrossPools {
		return fmt.Errorf("pool %s is another pool's, and driver %s reaches no other pool's VMs: %w", pool, e.Driver.Name(), machine.ErrUnsupported)
	}
	return nil
}

// Get finds an instance by name, or by its provider's ID or a unique prefix
// of one.
func (e *Engine) Get(ctx context.Context, ref string) (Instance, error) {
	inst, err := e.Driver.Instance(ctx, ref)
	if err == nil {
		return inst, nil
	}
	if !errors.Is(err, machine.ErrNotFound) {
		return Instance{}, err
	}
	all, err := e.Driver.Instances(ctx)
	if err != nil {
		return Instance{}, err
	}
	var match []Instance
	for _, candidate := range all {
		if candidate.ID == ref {
			return candidate, nil
		}
		if strings.HasPrefix(candidate.ID, ref) {
			match = append(match, candidate)
		}
	}
	switch len(match) {
	case 1:
		return match[0], nil
	case 0:
		return Instance{}, fmt.Errorf("%q: %w", ref, ErrNotFound)
	default:
		return Instance{}, fmt.Errorf("%q matches %d instances", ref, len(match))
	}
}

// List returns the pool's instances.
func (e *Engine) List(ctx context.Context) ([]Instance, error) {
	return e.Driver.Instances(ctx)
}

// State reports whether an instance is running, paused, or stopped, as its
// driver finds it (Driver.State), waking nothing.
func (e *Engine) State(ctx context.Context, inst Instance) State {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	state, err := e.Driver.State(ctx, inst)
	if err != nil {
		return Unknown
	}
	return State(state)
}

// StartOptions bounds a start.
type StartOptions struct {
	// Timeout covers boot and the guest answering.
	Timeout time.Duration
	// GUI opens a window on the guest's display for this boot, in the
	// process that holds the machine.
	GUI bool
}

// checkForwards refuses forwards the driver cannot serve or that make no
// sense: each goes to exactly one of an absolute host socket, or an instance
// and a port, of the pool or of another the driver reaches.
func (e *Engine) checkForwards(forwards []machine.Forward) error {
	if len(forwards) == 0 {
		return nil
	}
	if !e.Driver.Capabilities().Ports {
		return fmt.Errorf("driver %s cannot forward a guest's connections: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	ports := map[uint32]bool{}
	for _, f := range forwards {
		switch {
		case f.Port == 0:
			return errors.New("a forward needs a port")
		case f.Socket != "" && f.Peer():
			return fmt.Errorf("port %d forwards to both a socket and instance %s", f.Port, f.Instance)
		case f.Peer() && machine.ValidateName(f.Instance) != nil:
			return fmt.Errorf("port %d forwards to %q, which is not an instance name", f.Port, f.Instance)
		case f.Peer() && f.InstancePort == 0:
			return fmt.Errorf("port %d forwards to instance %s with no port", f.Port, f.Instance)
		case f.Peer() && !guest.DialablePort(f.InstancePort):
			return fmt.Errorf("port %d forwards to port %d of instance %s, and a peer is reached at its agent's port (%d) or its service's (%d) alone: %w", f.Port, f.InstancePort, f.Instance, guest.AgentPort, guest.ServicePort, machine.ErrUnsupported)
		case !f.Peer() && f.InstancePort != 0:
			return fmt.Errorf("port %d names a port of no instance", f.Port)
		case !f.Peer() && f.Pool != "":
			return fmt.Errorf("port %d names the pool of no instance", f.Port)
		case !f.Peer() && !filepath.IsAbs(f.Socket):
			return fmt.Errorf("port %d forwards to %q, which is not an absolute path", f.Port, f.Socket)
		case ports[f.Port]:
			return fmt.Errorf("port %d is forwarded twice", f.Port)
		}
		if f.Peer() {
			if err := e.checkPool(f.Pool); err != nil {
				return fmt.Errorf("port %d forwards to instance %s: %w", f.Port, f.Instance, err)
			}
		}
		ports[f.Port] = true
	}
	return nil
}

// CheckGUI refuses a window from a driver that has no display to show.
func (e *Engine) CheckGUI(gui bool) error {
	if gui && !e.Driver.Capabilities().Display {
		return fmt.Errorf("driver %s has no display to show: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	return nil
}

// Start boots an instance so that it outlives this process, and tells the
// guest where its service listens, trying again while the guest is not
// reachable yet (machine.ErrUnreachable): a driver's Start may return once
// the machine runs, before its guest answers. A paused instance is resumed,
// which is the one way to undo a pause, and told as at every start. A guest
// that cannot be told is stopped (Kill, within the budget Shutdown's kill
// has), so no instance runs whose service does not know where to listen: a
// cold boot's, and a resumed one's too, though it then loses the memory it
// kept while paused. A resumed one's
// error says it resumed, was stopped, and that a start again retries, or,
// where the stop failed too, that it may still be running.
func (e *Engine) Start(ctx context.Context, inst Instance, opts StartOptions) error {
	state := e.State(ctx, inst)
	if state == Running {
		return fmt.Errorf("instance %s is already running", inst.Name)
	}
	if err := e.CheckGUI(opts.GUI); err != nil {
		return err
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	m, err := e.Driver.Start(ctx, inst, machine.BootOptions{GUI: opts.GUI, Title: "disco-vm: " + inst.Name})
	if err != nil {
		return fmt.Errorf("instance %s failed to start: %w", inst.Name, err)
	}
	if err := e.announceService(ctx, inst, m); err != nil {
		killErr := forceOff(ctx, m)
		switch {
		case state != Paused:
			return err
		case killErr != nil:
			return fmt.Errorf("instance %s resumed, but its service file could not be written, and stopping it failed, so it may still be running; stop it: %w", inst.Name, errors.Join(err, killErr))
		}
		return fmt.Errorf("instance %s resumed, but its service file could not be written, so it was stopped; start it again to retry: %w", inst.Name, err)
	}
	return nil
}

// Stop shuts an instance down in order, forcing it off after timeout. A
// paused one is resumed first (Driver.Start), so that its guest writes out
// what it holds, as a running one's does; one that does not resume stays
// paused, and its error is returned. A resumed one fails closed, as Start's
// resume does (vm ADR 26-11-21-438 §5): it ends stopped, in order or
// forced off, or the error says plainly it was resumed and may still be
// running.
func (e *Engine) Stop(ctx context.Context, inst Instance, timeout time.Duration) error {
	m, err := e.Driver.Attach(ctx, inst)
	if errors.Is(err, machine.ErrPaused) {
		// Bounded as Start's default is, since the shutdown's timeout
		// starts only once it has resumed.
		resumeCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		m, err = e.Driver.Start(resumeCtx, inst, machine.BootOptions{})
		cancel()
		if err != nil {
			return fmt.Errorf("instance %s is paused, and did not resume to stop: %w", inst.Name, err)
		}
		err = (&Booted{Machine: m}).Shutdown(ctx, timeout)
		// Read on a ctx detached from the caller's, as the kill is: one
		// whose ctx ended was forced off, and is told so, not that it may
		// still be running.
		if err != nil && e.State(context.WithoutCancel(ctx), inst) != Stopped {
			return fmt.Errorf("instance %s was resumed to stop it, but it could not be stopped, so it may still be running; stop it again: %w", inst.Name, err)
		}
		return err
	}
	if errors.Is(err, machine.ErrNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	return (&Booted{Machine: m}).Shutdown(ctx, timeout)
}

// Pause freezes a running instance whole, so that Start resumes it (ADR
// 26-11-21-438 §4). A driver that does not report Capabilities.Pause is
// refused before it is asked. A paused instance is left so; a stopped one
// is refused as not running.
func (e *Engine) Pause(ctx context.Context, inst Instance) error {
	if !e.Driver.Capabilities().Pause {
		return fmt.Errorf("driver %s cannot pause a VM: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	state, err := e.Driver.State(ctx, inst)
	if err != nil {
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	switch state {
	case machine.StatePaused:
		return nil
	case machine.StateStopped:
		return fmt.Errorf("instance %s is not running", inst.Name)
	}
	m, err := e.Driver.Attach(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrPaused):
		return nil // paused in between
	case errors.Is(err, machine.ErrNotRunning):
		return fmt.Errorf("instance %s is not running", inst.Name)
	case err != nil:
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	if err := m.Pause(ctx); err != nil {
		return fmt.Errorf("instance %s: pause: %w", inst.Name, err)
	}
	return nil
}

// Remove deletes an instance. A running or paused one is refused unless
// force, which stops it first. One still paused once that stop has failed
// (it did not resume) is destroyed as it is, which Driver.Destroy does to a
// paused machine (vm ADR 26-11-21-438 §6): what it had not written is lost,
// and removing it is what was asked for.
func (e *Engine) Remove(ctx context.Context, inst Instance, force bool) error {
	if state := e.State(ctx, inst); state != Stopped {
		if !force {
			return fmt.Errorf("instance %s is %s; stop it or remove it with --force", inst.Name, state)
		}
		// A guest forced off after the timeout is still off, and removing it
		// is what was asked for.
		if err := e.Stop(ctx, inst, 30*time.Second); err != nil {
			if e.State(ctx, inst) == Running {
				return err
			}
		}
	}
	return e.Driver.Destroy(ctx, inst)
}

// Guest is a running instance's guest operations, attached with this
// process's credentials.
func (e *Engine) Guest(ctx context.Context, inst Instance) (machine.Guest, error) {
	m, err := e.Driver.Attach(ctx, inst)
	if err != nil {
		if errors.Is(err, machine.ErrNotRunning) {
			return nil, fmt.Errorf("instance %s is not running", inst.Name)
		}
		return nil, fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	return m, nil
}

// GUI opens a window on a running instance's desktop in this process, and
// returns once it is closed.
func (e *Engine) GUI(ctx context.Context, inst Instance) error {
	if err := e.CheckGUI(true); err != nil {
		return err
	}
	if !e.Driver.Capabilities().View {
		return fmt.Errorf("driver %s opens no window on a running instance: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	switch e.State(ctx, inst) {
	case Running:
	case Paused:
		return fmt.Errorf("instance %s: %w", inst.Name, machine.ErrPaused)
	default:
		return fmt.Errorf("instance %s is not running", inst.Name)
	}
	if err := e.Driver.View(ctx, inst, "disco-vm: "+inst.Name); err != nil {
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	return nil
}

// GUIInstall opens a window in this process on an install in progress in
// another (Install), from its guest's first logon on: the one of the VM
// name, or the only one when name is empty. It returns once the window is
// closed or the install's guest stops. Waiting for a desktop is reported to
// log.
func (e *Engine) GUIInstall(ctx context.Context, name string, log io.Writer) error {
	if err := e.CheckGUI(true); err != nil {
		return err
	}
	if !e.Driver.Capabilities().View {
		return fmt.Errorf("driver %s opens no window on an install: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	return e.Driver.ViewInstall(ctx, name, "disco-vm: install", log)
}

// Dial opens a stream to a guest port of a running instance, through the
// process that holds its machine, on a driver that lists
// Capabilities.Ports. The stream is the guest's: whatever listens on the port
// authenticates its callers.
func (e *Engine) Dial(ctx context.Context, inst Instance, port uint32) (net.Conn, error) {
	if !e.Driver.Capabilities().Ports {
		return nil, fmt.Errorf("driver %s reaches no guest port: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if !guest.DialablePort(port) {
		return nil, fmt.Errorf("dial: guest port %d: a caller reaches the agent's port (%d) and the service's (%d) alone: %w", port, guest.AgentPort, guest.ServicePort, machine.ErrUnsupported)
	}
	m, err := e.Driver.Attach(ctx, inst)
	if err != nil {
		if errors.Is(err, machine.ErrNotRunning) {
			return nil, fmt.Errorf("instance %s is not running", inst.Name)
		}
		return nil, fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	conn, err := m.Dial(ctx, port)
	if err != nil {
		return nil, fmt.Errorf("instance %s port %d: %w", inst.Name, port, err)
	}
	return conn, nil
}

// URL is where scope's audience reaches an instance's one service over
// HTTP (machine.Service.URL, ADR 26-11-14-610), with the credential it
// answers where the driver's URLs answer only one (ADR 26-11-17-311 §3):
// for ingress, the caller, at boxd's HTTPS URL, archil's port hostname, a
// loopback port the Docker daemon publishes or fake's shim serves, or the
// owner-only local socket a held VM's shim serves (machine.DialURL); for
// pool, the instance's peers. Where it has no credential, the service
// authenticates its callers. Each call on a driver whose URLs need a
// credential mints a new one, so a holder keeps it until it expires rather
// than asking per request. It is refused while the instance is not running,
// and with machine.ErrUnsupported where the instance has no URL in scope:
// one asked off, or a driver that gives none. One scope's request is never
// answered with the other's URL. It is a machine.Reach (ADR 26-12-01-532
// §3), as a member's reach to its host is: a guest's service speaks HTTP,
// so an https URL is a front's, which terminates TLS (TLSTerminated).
func (e *Engine) URL(ctx context.Context, inst Instance, scope machine.URLScope) (machine.Reach, error) {
	if _, err := machine.ParseURLScope(string(scope)); err != nil {
		return machine.Reach{}, err
	}
	service, err := e.Driver.Service(ctx, inst)
	if errors.Is(err, machine.ErrNotRunning) {
		return machine.Reach{}, fmt.Errorf("instance %s is not running", inst.Name)
	}
	if err != nil {
		return machine.Reach{}, err
	}
	if url := service.URL(scope); url != "" {
		return machine.Reach{URL: url, Credential: service.Credential, TLSTerminated: strings.HasPrefix(url, "https://")}, nil
	}
	switch e.Driver.Capabilities().URLs.Of(scope) {
	case machine.URLNever:
		return machine.Reach{}, fmt.Errorf("instance %s has no %s URL: the %s driver gives none: %w", inst.Name, scope, e.Driver.Name(), machine.ErrUnsupported)
	case machine.URLOptional:
		return machine.Reach{}, fmt.Errorf("instance %s has no %s URL: the %s driver gives none to an instance whose %s URL is asked off: %w", inst.Name, scope, e.Driver.Name(), scope, machine.ErrUnsupported)
	}
	return machine.Reach{}, fmt.Errorf("instance %s: the %s driver gave its service no %s URL", inst.Name, e.Driver.Name(), scope)
}

// Reach is how inst, a member of a pool with a host
// (machine.Config.Host), reaches its host (machine.Driver.Reach): the
// embedder hands it to the member's guest. A driver whose host's front
// checks a credential mints one at each call. A pool with no host, and a
// driver that holds no member, are machine.ErrUnsupported.
func (e *Engine) Reach(ctx context.Context, inst Instance) (machine.Reach, error) {
	reach, err := e.Driver.Reach(ctx, inst)
	if err != nil {
		return machine.Reach{}, fmt.Errorf("instance %s's reach to its host: %w", inst.Name, err)
	}
	return reach, nil
}

// RevokeCredential revokes the credential that URL or Reach returned with
// this id (machine.Credential.ID), alone: the instance it was minted for
// may be committed or gone, and its other credentials stay. One already
// revoked is not an error. A driver that mints no credential is
// machine.ErrUnsupported.
func (e *Engine) RevokeCredential(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("revoke a credential: no id")
	}
	return e.Driver.RevokeCredential(ctx, id)
}

// announceService tells a started guest where its service listens
// (Driver.Listen, which mints nothing), in its guest.ServiceFile, before the
// start returns. A write that does not reach the guest yet is made again
// until it does, or ctx ends; one that reaches it and fails is an error.
func (e *Engine) announceService(ctx context.Context, inst Instance, g machine.Guest) error {
	listen, err := e.Driver.Listen(ctx, inst)
	if err != nil {
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	err = machine.UntilReachable(ctx, func() error {
		return guest.SetService(ctx, g, string(inst.GuestOS), listen)
	})
	if err != nil {
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	return nil
}

// Booted is a machine running in this process, or one attached to for as long
// as one call holds it.
type Booted struct {
	Machine machine.Machine
}

// BootOptions is one boot in this process.
type BootOptions struct {
	// Console receives the driver's log of the boot.
	Console io.Writer
	// GUI opens a window on the guest's display, in this process.
	GUI bool
	// Title names the window; it defaults to the instance's name.
	Title string
}

// Boot starts an instance in this process, and returns once its guest
// answers, or once its machine runs, on a driver whose guest operations
// return machine.ErrUnreachable until the guest answers (boxd): a caller
// tries those again (machine.UntilReachable).
func (e *Engine) Boot(ctx context.Context, inst Instance, opts BootOptions) (*Booted, error) {
	if err := e.CheckGUI(opts.GUI); err != nil {
		return nil, err
	}
	title := opts.Title
	if title == "" {
		title = "disco-vm: " + inst.Name
	}
	m, err := e.Driver.Boot(ctx, inst, machine.BootOptions{Console: opts.Console, GUI: opts.GUI, Title: title})
	if err != nil {
		return nil, err
	}
	return &Booted{Machine: m}, nil
}

// Shutdown powers a booted machine off in order: the guest is asked, and the
// machine is killed only if it will not answer or will not stop in time. A
// hard stop is a dirty unmount of the guest's disk, and a VM committed from one
// is not trustworthy, so every stop comes through here. timeout
// bounds the request and the stop together: a driver may do real work before
// its guest accepts (boxd flushes the guest's disks, then asks StopVm). The
// kill gets its own budget (killBudget), past ctx's end, so Shutdown returns
// at most that long after the earlier of timeout and ctx's end; a kill that
// does not finish in it is an error saying the machine may still be running.
func (b *Booted) Shutdown(ctx context.Context, timeout time.Duration) error {
	select {
	case <-b.Machine.Done():
		return b.Machine.Err()
	default:
	}
	deadline := time.Now().Add(timeout)
	askCtx, cancel := context.WithDeadline(ctx, deadline)
	err := b.Machine.Shutdown(askCtx, false)
	cancel()
	if err == nil {
		select {
		case <-b.Machine.Done():
			return b.Machine.Err()
		case <-time.After(time.Until(deadline)):
			err = fmt.Errorf("guest did not power off within %s", timeout)
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if killErr := forceOff(ctx, b.Machine); killErr != nil {
		return fmt.Errorf("not stopped in order (%w), nor forced off, so it may still be running: %w", err, killErr)
	}
	return fmt.Errorf("forced off: %w", err)
}

// killBudget bounds a forced stop. A kill is the fallback once an orderly
// stop has failed or its caller's ctx has ended, so it is detached from that
// ctx's cancellation, or a caller whose ctx just expired would get no kill at
// all; and it is bounded, so that whatever a driver's Kill waits on, a caller
// is held at most this long past the point it gave up.
var killBudget = time.Minute

// forceOff kills m, with the ctx's values but not its cancellation, and
// waits at most killBudget for it: the wait does not rely on the driver's
// Kill returning when its ctx ends (vz's and libkrun's wait for their VM to
// end), so a Kill that never returns is left to finish on its own.
func forceOff(ctx context.Context, m machine.Machine) error {
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killBudget)
	defer cancel() // only once Kill returned, or killCtx is past its deadline
	killed := make(chan error, 1)
	go func() { killed <- m.Kill(killCtx) }()
	var err error
	select {
	case err = <-killed:
	case <-killCtx.Done():
		select {
		case err = <-killed:
		default:
			err = killCtx.Err()
		}
	}
	if err != nil && killCtx.Err() != nil {
		return fmt.Errorf("not forced off within %s: %w", killBudget, err)
	}
	return err
}

// InstallOptions is a VM installed from installation media.
type InstallOptions struct {
	// GuestOS is the OS to install; empty is the driver's only one.
	GuestOS machine.OS
	// Media is a Windows ISO or a macOS IPSW, or "latest" where the driver
	// can fetch one itself. A relative path is the working directory's.
	Media string
	// Edition selects an image inside multi-image media (install.wim).
	Edition   string
	DiskBytes int64
	CPUs      int
	Memory    uint64
	// Options are the driver's own, passed through untouched.
	Options map[string]string
	// GUI shows every boot of the install in a native window.
	GUI bool
	// Log receives the driver's progress.
	Log io.Writer
}

// Install makes the VM name from installation media, committed, on a driver
// that lists the guest OS in Capabilities.Install: VMs are created from it,
// and the caller never starts it. Where the driver puts the agent in the
// guest, it is this binary, so the guest's OS must be this host's.
func (e *Engine) Install(ctx context.Context, name string, opts InstallOptions) (Instance, error) {
	caps := e.Driver.Capabilities()
	if len(caps.Install) == 0 {
		return Instance{}, fmt.Errorf("driver %s installs nothing from media; create a fresh VM of its base instead: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if opts.GuestOS == "" && len(caps.Install) == 1 {
		opts.GuestOS = caps.Install[0]
	}
	if !caps.Installs(opts.GuestOS) {
		return Instance{}, fmt.Errorf("driver %s cannot install %q guests from media (it installs %v): %w", e.Driver.Name(), opts.GuestOS, caps.Install, machine.ErrUnsupported)
	}
	if err := machine.ValidateName(name); err != nil {
		return Instance{}, err
	}
	if err := e.CheckGUI(opts.GUI); err != nil {
		return Instance{}, err
	}
	agent := ""
	if caps.Agent {
		if opts.GuestOS != machine.OS(runtime.GOOS) {
			return Instance{}, fmt.Errorf("a %s guest's agent is disco-vm built for %s, and this one is built for %s", opts.GuestOS, opts.GuestOS, runtime.GOOS)
		}
		exe, err := os.Executable()
		if err != nil {
			return Instance{}, err
		}
		agent = exe
	}
	media := opts.Media
	if media == "" {
		media = "latest"
	}
	if media != "latest" {
		abs, err := filepath.Abs(media)
		if err != nil {
			return Instance{}, err
		}
		media = abs
	}
	inst, err := e.Driver.Install(ctx, machine.InstallSpec{
		GuestOS: opts.GuestOS, Media: media, Edition: opts.Edition,
		DiskBytes: opts.DiskBytes, CPUs: opts.CPUs, Memory: opts.Memory,
		Agent: agent, Options: opts.Options, GUI: opts.GUI, Log: opts.Log,
	}, name)
	if err != nil {
		return Instance{}, fmt.Errorf("install %s: %w", opts.GuestOS, err)
	}
	return inst, nil
}

// Commit freezes a stopped VM under its name, so VMs are created from it
// (ADR 26-11-03-606): its data volume and cache clone are removed. The
// caller records that it is committed, and never starts it again; to
// change it, create a VM from it, change that, and commit it under a new
// name. A driver that does not report Capabilities.Commit is refused with
// ErrUnsupported before it is asked, and the VM is left as it was (ADR
// 26-11-03-868).
func (e *Engine) Commit(ctx context.Context, inst Instance) (Instance, error) {
	if !e.Driver.Capabilities().Commit {
		return Instance{}, fmt.Errorf("driver %s cannot commit a VM: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	if state := e.State(ctx, inst); state != Stopped {
		return Instance{}, fmt.Errorf("instance %s is %s; stop it first", inst.Name, state)
	}
	committed, err := e.Driver.Commit(ctx, inst)
	if err != nil {
		return Instance{}, fmt.Errorf("commit %s: %w", inst.Name, err)
	}
	return committed, nil
}

// UpgradeOptions names the root an upgrade gives a VM.
type UpgradeOptions struct {
	// From names the committed VM of the pool the new root is a copy of;
	// empty is a copy of the embedder's Engine.From where it is set, and
	// else a fresh root from the driver's base. That it is committed is the
	// caller's to know.
	From string
}

// Upgrade gives the stopped VM name a new root, and keeps its name, its
// settings, its data volume, and its cache clone (ADR 26-11-03-782): its old
// root is removed for good. A caller that wants to go back commits the VM
// first and upgrades to that. An upgrade that was interrupted is finished by
// upgrading again with the same From. The VM must have a data volume, or
// the driver list machine.VolumeData (ADR 26-11-28-860 §3: a VM made with
// one keeps it when its driver no longer gives new VMs one), and the driver
// report Capabilities.Commit for a From.
func (e *Engine) Upgrade(ctx context.Context, name string, opts UpgradeOptions) (Instance, error) {
	if opts.From != "" && !e.Driver.Capabilities().Commit {
		return Instance{}, fmt.Errorf("driver %s cannot give a VM the root of a committed one; upgrade it to a fresh root instead: %w", e.Driver.Name(), machine.ErrUnsupported)
	}
	var from *Instance
	if opts.From == "" && e.From != nil {
		var err error
		if from, err = e.embedderFrom(); err != nil {
			return Instance{}, err
		}
	}
	inst, err := e.Get(ctx, name)
	if err != nil {
		return Instance{}, err
	}
	if inst.Data == nil && !e.Driver.Capabilities().Attaches(machine.VolumeData) {
		return Instance{}, fmt.Errorf("driver %s attaches no data volume, and instance %s has none, which an upgrade keeps; rebuild the VM in place instead: %w", e.Driver.Name(), inst.Name, machine.ErrUnsupported)
	}
	if state := e.State(ctx, inst); state != Stopped {
		return Instance{}, fmt.Errorf("instance %s is %s; stop it to upgrade it", inst.Name, state)
	}
	if from != nil && from.GuestOS != inst.GuestOS {
		return Instance{}, fmt.Errorf("instance %s is a %s guest, and %s a %s one: a data volume is read by its guest's OS", inst.Name, inst.GuestOS, from.Name, from.GuestOS)
	}
	if opts.From != "" {
		src, err := e.Get(ctx, opts.From)
		switch {
		case errors.Is(err, ErrNotFound):
			// An upgrade caught between its roots once its new root was
			// made finishes without the committed VM it is from, which may
			// be gone: the driver says whether it still needs it.
			src = Instance{Name: opts.From, GuestOS: inst.GuestOS}
		case err != nil:
			return Instance{}, err
		}
		if src.Name == inst.Name {
			return Instance{}, fmt.Errorf("instance %s cannot be upgraded from itself", inst.Name)
		}
		if src.GuestOS != inst.GuestOS {
			return Instance{}, fmt.Errorf("instance %s is a %s guest, and %s a %s one: a data volume is read by its guest's OS", inst.Name, inst.GuestOS, src.Name, src.GuestOS)
		}
		// One not found has no state, and is the driver's to refuse.
		if src.ID != "" {
			if state := e.State(ctx, src); state != Stopped {
				return Instance{}, fmt.Errorf("instance %s is %s; stop and commit it to upgrade from it", src.Name, state)
			}
		}
		from = &src
	}
	upgraded, err := e.Driver.Upgrade(ctx, inst, from)
	if err != nil {
		return Instance{}, fmt.Errorf("upgrade %s: %w", inst.Name, err)
	}
	return upgraded, nil
}
