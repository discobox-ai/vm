// Package local is a machine.Driver whose provider is this host's disk: the
// store and the supervisor that hcs, vz, and the fake driver share. Each of
// them is a Hypervisor, which knows only how to install, copy, boot, and
// freeze a disk in a directory it is given; this package keeps everything
// else, in a directory of its own (machine.Config.Dir), the way a Docker
// daemon keeps /var/lib/docker:
//
//	instances/<id>/machine/          the hypervisor's VM (InstanceSpec.Dir)
//	instances/<id>/instance.json     the VM: pool, name, from, size
//	instances/<id>/installing.json   its record, while an install makes it
//	instances/<id>/shim.json         its shim, while one holds it
//	instances/.names/<pool>/<name> the name's claim, holding the ID
//	cache/<hypervisor>/              media the hypervisor downloads
//
// A committed VM (ADR 26-11-03-606) is its record and its disk, left where
// it is; that it is committed is the caller's to
// record. Nothing is kept anywhere else, and nothing needs a
// lock: a record is replaced by a rename, and a name is claimed by creating
// its file exclusively.
//
// A Virtualization.framework machine dies with the process that booted it,
// and an HCS machine belongs to vmcompute, so Start runs each instance under
// a shim process of its own (ShimMain), which boots it, holds it, and serves
// its guest operations, its agent's and service's ports, and, for a
// fenced instance, the relay to its target (EgressTo),
// on an owner-only Unix socket, and its URL on the host's loopback. Any process of the owner's
// attaches to it there (Attach).
package local

import (
	"context"
	"io"
	"net"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Layer is a committed VM's disk in its own directory. A chaining
// hypervisor may record a parent's path because Prepare or Install made
// that directory final before the child was written.
type Layer struct {
	ID  string
	Dir string
}

// InstallSpec is a machine.InstallSpec and where the hypervisor keeps the
// media it downloads (Media "latest") across installs, so a 20 GB restore
// image is fetched once. CacheDir may not exist yet.
type InstallSpec struct {
	machine.InstallSpec
	CacheDir string
}

// InstanceSpec is one instance as a hypervisor sees it.
type InstanceSpec struct {
	ID string
	// Dir is the hypervisor's for this instance. Prepare creates it.
	Dir     string
	GuestOS machine.OS
	// Chain is the committed VM the instance was created from last, after
	// the committed VMs its disk differences over, for a hypervisor that
	// Chains, which is given it at every call. A hypervisor that does not
	// chain gets that one alone, and only at Prepare: its copy is a disk of
	// its own, which outlives the committed VM. It is empty for a fresh VM,
	// which Prepare makes from the hypervisor's base.
	Chain []Layer
	// CacheDir is where the hypervisor caches what it downloads, which
	// Prepare may fill from its base (vz pulls a Linux guest image there).
	// It may not exist yet.
	CacheDir string
	// Egress is the instance's fence, which its record keeps: nil is open.
	// Set, the hypervisor boots the guest with no network device, at every
	// boot, and, where it names a target (Relays), lets the guest reach the
	// host on guest.TargetPort alone (HostListener).
	Egress *machine.EgressTo
}

// Fenced reports that the instance boots with no network device.
func (s InstanceSpec) Fenced() bool { return s.Egress != nil }

// Relays reports that the instance's shim relays guest.TargetPort to a
// target: it is fenced to one, not to nothing.
func (s InstanceSpec) Relays() bool { return s.Egress != nil && s.Egress.Instance != "" }

// Parent is the committed VM the instance is a copy of. A fresh VM has
// none.
func (s InstanceSpec) Parent() Layer { return s.Chain[len(s.Chain)-1] }

// BootOptions is one boot of a prepared instance.
type BootOptions struct {
	CPUs   int
	Memory uint64
	Shares []machine.Share
	// GUI opens a native window on the guest's display for this boot, in the
	// calling process. A hypervisor without Display refuses it.
	GUI bool
	// Title names the window.
	Title string
	// Console receives the hypervisor's own log of the boot.
	Console io.Writer
}

// Hypervisor is what runs on this host's disk: hcs, vz, libkrun, and fake.
type Hypervisor interface {
	Name() string
	Capabilities() machine.Capabilities
	Check(ctx context.Context) error
	// Chains reports that a VM's disk differences over the disk of the
	// committed VM it was created from (hcs's VHDX), so that one must
	// outlive the other: the driver gives Prepare, Boot, and Destroy the
	// whole chain, and refuses to destroy a committed VM another VM's disk
	// still needs, or to boot one, which would write to it
	// (machine.ErrInUse). A hypervisor whose copies are disks of
	// their own (vz's APFS clones, fake's trees) reports false.
	Chains() bool
	// Base is the guest OS of the hypervisor's base, what Prepare makes a
	// fresh VM from (machine.Config.Base), or false where it has none (hcs,
	// and vz for macOS guests): then a fresh VM is refused.
	Base() (machine.OS, bool)
	// Install lays a committed VM's disk into dst.Dir from installation
	// media, and returns the release it resolved the media to, or nil where
	// it resolves none. dst.Dir is the VM's own directory, final.
	Install(ctx context.Context, spec InstallSpec, dst Layer) (*machine.Release, error)
	// Release is the release the VM in vm.Dir was installed from, as the
	// hypervisor keeps it with the VM's files, or nil where it keeps none.
	// It fills in the record of a VM made before Install returned one, so an
	// existing install, and every VM of it, has its release too.
	Release(vm Layer) *machine.Release
	// Prepare creates the instance's disk in inst.Dir: a copy-on-write copy
	// of its Chain's last committed VM, or, with no Chain, a fresh disk from
	// the hypervisor's base; either boots from power-off with a fresh
	// machine identity.
	Prepare(ctx context.Context, inst InstanceSpec) error
	// Boot starts a prepared instance and returns once its guest operations
	// answer. The returned machine lives until it powers off or is killed; it
	// is not bound to ctx, which only bounds starting it.
	Boot(ctx context.Context, inst InstanceSpec, opts BootOptions) (VM, error)
	// Commit freezes a stopped instance in place: it removes what
	// only a running VM needs and leaves inst.Dir a
	// disk that Prepare copies from (Layer{ID: inst.ID, Dir: inst.Dir}).
	// The caller never boots it again; a boot of it may fail.
	Commit(ctx context.Context, inst InstanceSpec) error
	// Destroy removes everything Prepare and Boot created for the instance.
	Destroy(ctx context.Context, inst InstanceSpec) error
	// View opens a window on running machine m's desktop in this process
	// (machine.Driver's View), titled title, and returns once someone
	// closes it, ctx is done, or m stops. display opens a stream to the
	// guest's display (guest.DisplayPort), which m's Dial refuses to a
	// process that attached it: the shim's /display. The local driver asks
	// only a hypervisor that reports Capabilities.View; one that does not
	// returns machine.ErrUnsupported, or machine.ErrNotImplemented while a
	// window after boot is deferred (vz).
	View(ctx context.Context, m machine.Machine, display func(context.Context) (net.Conn, error), title string) error
	// ViewInstall opens a window on the install Install is making into dst,
	// in another process, and returns once someone closes it, ctx is done,
	// or the install's machine stops. One with no machine running is
	// machine.ErrNotRunning. Progress, such as waiting for a desktop to
	// show, goes to log. The local driver asks only a hypervisor that
	// reports Capabilities.View; one that does not returns
	// machine.ErrUnsupported, or machine.ErrNotImplemented (vz).
	ViewInstall(ctx context.Context, dst Layer, title string, log io.Writer) error
	// Service is where a prepared instance's service listens in its guest
	// (machine.Service.Listen), and the guest port the shim dials it on.
	Service(inst InstanceSpec) (listen string, port uint32, err error)
	// SharesLoopback reports that the hypervisor's guests are processes on
	// the host's own loopback (fake's), so the shim serves an instance's
	// service on a loopback port, its ingress URL and its pool URL. One
	// whose guests reach neither each other nor the host's loopback (vz's,
	// libkrun's, hcs's) reports false, and the shim serves the service on
	// an owner-only local socket instead (Driver.Capabilities). The driver
	// reports the URLs, whatever the hypervisor's Capabilities say.
	SharesLoopback() bool
}

// HostListener is a running machine whose guest processes can connect out to
// the host. A hypervisor that reports Capabilities.EgressTo boots machines
// that implement it.
type HostListener interface {
	// Listen accepts the connections guest processes open to the host on a
	// port: AF_VSOCK to the host (CID 2) on vz and libkrun. A guest dials it
	// with guest.DialHost. It lasts until it is closed or the machine stops.
	Listen(port uint32) (net.Listener, error)
}

// VM is a machine a Hypervisor booted, as the process that booted it (the
// shim) holds it. Its Pause pauses it whole (machine.Machine), and the
// driver reaches all three through the shim from any process: State and
// Attach read Paused, and Start of a paused instance calls Resume (ADR
// 26-11-21-438 §7).
type VM interface {
	machine.Machine
	// Paused reports the machine paused: by its Pause, or as a provider
	// pauses one (fake's test hook). It wakes nothing.
	Paused() bool
	// Resume resumes a paused machine, and returns once it runs and its
	// guest's wall clock is the host's (machine.Capabilities.Pause). One
	// not paused is left running. A hypervisor that never pauses a machine
	// returns machine.ErrUnsupported.
	Resume(ctx context.Context) error
}
