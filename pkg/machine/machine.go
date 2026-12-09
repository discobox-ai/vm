// Package machine is the seam between disco-vm and a hypervisor.
//
// A Driver is the only code in disco-vm that knows which hypervisor it talks
// to. Everything above it — the engine, the CLI, and a discobox provider —
// speaks only the types in this package, so one program runs on
// Windows (hcs) and macOS (vz) with nothing but the driver differing.
//
// A driver is also the only place anything is kept (ADR 26-10-23-417). The
// engine holds no state: every VM, committed or not (ADR 26-11-03-606), is
// read from the driver, which reads it from its provider every time, and
// keeps what it knows about each on the provider's own resources, in the
// provider's way: labels on Docker's images and containers, the names of
// boxd's snapshots and machines, and files beside each disk in the directory
// of a driver whose provider is this host's disk (hcs, vz, fake; package
// local).
//
// The contract is the intersection of what the hypervisors can do honestly.
// Where they differ — host directory sharing, a display, and macOS guests
// capped at two per host — the difference is reported through Capabilities
// rather than faked. A caller that needs a capability checks for it; a driver
// that lacks one returns ErrUnsupported instead of emulating it badly.
package machine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// ErrUnsupported reports that a driver does not offer a capability at all, on
// any host. Callers are expected to have checked Capabilities first.
var ErrUnsupported = errors.New("machine: not supported by this driver")

// ErrNotImplemented reports driver work that is planned but not written yet.
// It is distinct from ErrUnsupported so that "never" and "not yet" read
// differently in an error message and in a test.
var ErrNotImplemented = errors.New("machine: not implemented yet")

// ErrNotFound reports a VM the provider does not have.
var ErrNotFound = errors.New("not found")

// ErrExists reports a VM name the provider already has in the pool,
// committed or not.
var ErrExists = errors.New("already exists")

// ErrInUse reports a VM the driver will not remove or boot because a VM
// created from it still needs its disk as it is (Driver.Destroy, Boot, and
// Start, on a driver whose copies chain below the seam).
var ErrInUse = errors.New("a VM created from it still needs its disk")

// ErrCommitted reports a committed VM where its provider has no machine
// left to run (docker's image, boxd's snapshot). Whether a VM is committed
// is the caller's to record (ADR 26-11-03-606); a driver says so only where
// its provider cannot do what was asked.
var ErrCommitted = errors.New("the VM is committed, and its provider has nothing to run")

// ErrCapacity reports a boot refused because the host already runs as many
// guests of the instance's OS as Capabilities.MaxRunning allows, counting
// every pool and every process (Driver.Boot and Start), or a create refused
// because the provider already has as many VMs as Capabilities.MaxMachines
// allows (Driver.Create). It is the provider's limit, not a policy: one
// stopping, or one destroyed, makes room.
var ErrCapacity = errors.New("machine: the provider already runs, or holds, as many VMs of this OS as it allows")

// ErrNotRunning reports that an instance has no running machine to attach to.
var ErrNotRunning = errors.New("machine: the instance is not running")

// ErrPaused reports that the instance's machine is paused, whoever paused
// it (its provider at a session's limit, someone with the daemon): it is
// held, with its memory, and runs nothing. Driver.Attach and Boot return
// it, and Start resumes the machine: nothing else does. It does not wrap
// ErrNotRunning, which every caller reads as stopped (discobox-ai/vm ADR
// 26-11-21-438 §3).
var ErrPaused = errors.New("machine: the instance is paused; start it to resume it")

// ErrGuestNotRunning reports a guest operation on a machine its provider
// still runs whose guest init is gone, or could not be entered (an archil
// guest whose systemd exited, say), so the operation could not run at all.
// It is not a command's exit status, which a caller's own command could
// return. It does not wrap ErrNotRunning, which every caller reads as
// stopped: the machine runs, and its guest needs a restart, or repair.
var ErrGuestNotRunning = errors.New("machine: the guest's init is not running")

// ErrUnreachable reports a guest operation that failed before its guest
// answered anything, because the guest, or the provider that reaches it,
// could not be reached. What it asked may not have run, or may have run in
// part, so a caller tries again only an operation it can repeat
// (UntilReachable). A driver whose Boot and Start return before its guest
// answers (boxd) returns it until the guest does, and a caller acting
// straight after a start tries again. An operation the guest answered, with
// output or an exit code, is never ErrUnreachable.
var ErrUnreachable = errors.New("machine: the guest is not reachable yet")

// ErrUnavailable reports a call to a remote driver's service that the
// service, or the gateway in front of it, answered as unable to serve for now
// (HTTP 502, 503, or 504). What was asked may not have been done, or may have
// been done in part, so a caller asks again only what it can repeat. A
// failure to reach the service at all is its transport's own error (a
// net.Error), and any other answer is never ErrUnavailable: the service
// answered.
var ErrUnavailable = errors.New("machine: the driver's service is unavailable")

// ErrStale reports a running instance held by a process of another build
// that this one cannot reach its guest through: a shim an older (or newer)
// disco-vm started, which outlived the engine that started it. The instance
// still runs, still stops, and boots again on its own disk; stopping it and
// starting it again replaces the process.
var ErrStale = errors.New("machine: the process that holds the instance is of another disco-vm; stop the instance and start it again to replace it")

// OS is a guest operating system. It uses GOOS spelling, because the guest
// agent is the disco-vm binary built for that GOOS.
type OS string

const (
	Windows OS = "windows"
	Darwin  OS = "darwin"
	Linux   OS = "linux"
)

// Capabilities is what a driver can do on this host. It is reported, never
// assumed, so that pools and a discobox provider plan around the real limits
// of each hypervisor.
type Capabilities struct {
	// GuestOS is every guest OS this driver can boot.
	GuestOS []OS `json:"guestOS"`
	// MaxRunning caps concurrently running guests per guest OS. Zero means no
	// cap. Virtualization.framework allows two macOS guests per host. The
	// driver enforces it, across every pool it keeps, and refuses a boot past
	// it with ErrCapacity.
	MaxRunning map[OS]int `json:"maxRunning,omitempty"`
	// MaxMachines caps the VMs of a guest OS that may exist at once, running
	// or stopped, committed VMs aside. Zero means no cap. It is the
	// provider's, so it counts what the provider counts, which may be more
	// than this pool's VMs (boxd's org machine limit counts every member's
	// machines). The provider enforces it: Create past it is refused with
	// ErrCapacity, and a destroy makes room. A driver that reads it from its
	// provider knows it once Check has answered, and reports none before.
	MaxMachines map[OS]int `json:"maxMachines,omitempty"`
	// SharedDirectories reports host directory sharing (virtiofs, Plan9).
	SharedDirectories bool `json:"sharedDirectories"`
	// Display reports a viewable guest framebuffer, which a boot shows in a
	// window when asked (BootOptions.GUI).
	Display bool `json:"display"`
	// View reports that a window opens on a running instance's desktop from
	// any process (Driver.View), and on an install in progress
	// (Driver.ViewInstall), not only from the process that booted it. It
	// implies Display.
	View bool `json:"view"`
	// Ports reports that an instance's guest ports reach past its one
	// service, in three directions, all through the process that holds the
	// machine: a caller dials the agent's port or the service's
	// (Machine.Dial; guest.DialablePort), guest processes connect out to the
	// host (Forwards to a Socket), and to another instance's agent or
	// service port (Forwards to an Instance), of the pool or, with
	// AcrossPools, of another. Every port is known at boot (ADR
	// 26-11-03-247).
	Ports bool `json:"ports"`
	// AcrossPools reports that the driver keeps every pool's VMs where each
	// pool's driver reaches them (one root), so a VM is created from a
	// committed VM of another pool (InstanceSpec.From with a Pool of its
	// own) and forwards to an instance of another pool (Forward.Pool). Only
	// the program that embeds the engine names another pool
	// (engine.Engine.From and Forwards), never a pool's own request, and a
	// driver called with a key it issued refuses it, since that key is one
	// pool's. A driver without it refuses both with ErrUnsupported.
	AcrossPools bool `json:"acrossPools"`
	// Agent reports that the driver puts the disco-vm agent in the guest and
	// reaches the guest's operations through it: Install bakes it in
	// (InstallSpec.Agent) on hcs, a boot hands it to a vz or libkrun guest
	// (a read-only drive on macOS, the initrd on Linux), and docker adds it
	// to its base at Create. boxd reaches them through its own API, and
	// needs none.
	Agent bool `json:"agent"`
	// Copy reports that the driver's Guest.CopyTo and CopyFrom meet
	// Guest's copy contract on their own, through its agent or its
	// provider's API. It is reported, never probed, as Commit is. A driver
	// without it returns ErrUnsupported from both, and the functions CopyTo
	// and CopyFrom copy over Exec instead (ADR 26-12-10-283). Every driver
	// whose guest has the disco-vm agent reports it; a served client reports
	// it where its server allows copies, whatever the served driver's.
	Copy bool `json:"copy"`
	// Install is every guest OS the driver makes a committed VM of from
	// installation media (Install). An OS it boots but does not install
	// comes from its base (Config.Base), or from a VM committed from one.
	// A driver that installs any reports Commit.
	Install []OS `json:"install,omitempty"`
	// Commit reports that the driver commits a stopped VM (Driver.Commit)
	// and creates VMs from a committed one (InstanceSpec.From), which go
	// together (ADR 26-11-03-868). A driver without it refuses both, and
	// Upgrade with a from, with ErrUnsupported and changes nothing, so a
	// caller plans without trying: a pool on such a driver makes every VM
	// fresh. A driver that installs (Install) or has no base reports it,
	// since it makes VMs no other way.
	Commit bool `json:"commit"`
	// Pause reports that the driver pauses a running machine whole when
	// asked (Machine.Pause), and that Start resumes it: its guest runs
	// nothing, its memory is kept, every process in it carries on after
	// the resume, and its wall clock is within five seconds of the host's
	// once Start returns. It is reported, never probed, as Commit is (ADR
	// 26-11-21-438 §1). A driver without it may still find a machine its
	// provider paused (StatePaused), which Start resumes too.
	Pause bool `json:"pause"`
	// Keys is whether the driver issues keys (IssueKey), and the narrowest
	// scope one reaches.
	Keys KeyCapabilities `json:"keys"`
	// Bare is whether a machine holds nothing of the provider's account
	// (InstanceSpec.Bare): never, when asked, or always (ADR 26-11-17-311
	// §1).
	Bare BareReach `json:"bare,omitempty"`
	// Networks reports that the driver places a machine on networks of the
	// caller's (InstanceSpec.Networks).
	Networks bool `json:"networks"`
	// Egress is every fence an instance can be created with
	// (InstanceSpec.Egress), held outside the guest, where its root cannot
	// loosen it: EgressNone, nothing beyond its networks, EgressAllow, a
	// list beyond them, and EgressCloseDNS, either with no resolver
	// answering (Egress.CloseDNS). Empty is none at all.
	Egress []EgressFence `json:"egress,omitempty"`
	// URLs is which of a service's URLs the driver gives an instance: never,
	// when asked (it can give one and withhold one), or always
	// (InstanceSpec.URLs).
	URLs URLCapabilities `json:"urls"`
	// Members is every guest OS the driver holds a pool's boundary for, as
	// a member of a pool with a host (Config.Host; ADR 26-12-01-532 §§2,
	// 4): a member holds nothing of the account, reaches its host and
	// nothing else, DNS included, is reached by its host alone, and reaches
	// no other member; its host is reached only by its members and its
	// maker. Empty is none, and machine.New refuses a Config.Host.
	Members []OS `json:"members,omitempty"`
	// HostAccount reports that a pool's host on the driver holds an in-VM
	// credential of the provider's account (boxd's in-VM CLI and its
	// token), which its members never do.
	HostAccount bool `json:"hostAccount,omitempty"`
}

// HoldsMember reports whether the driver holds a pool's boundary for a
// member of the guest OS os (Capabilities.Members).
func (c Capabilities) HoldsMember(os OS) bool { return slices.Contains(c.Members, os) }

// BareReach is whether a driver's machines hold nothing of its provider's
// account (Capabilities.Bare): no credential of the account, no in-guest
// tool that acts as it, no integration it set up, and no peer on its default
// network.
type BareReach string

const (
	// BareNever is a driver that claims nothing and cannot strip a machine:
	// it refuses InstanceSpec.Bare with ErrUnsupported.
	BareNever BareReach = ""
	// BareStrip is a driver whose machines hold something of the account
	// unless InstanceSpec.Bare asks for one stripped at create (boxd).
	BareStrip BareReach = "strip"
	// BareAlways is a driver that gives a machine nothing of the account,
	// so InstanceSpec.Bare is already met (archil).
	BareAlways BareReach = "always"
)

// Strips reports whether the driver makes a machine bare when asked:
// BareStrip or BareAlways.
func (r BareReach) Strips() bool { return r == BareStrip || r == BareAlways }

// URLReach is whether a driver gives an instance one of its service's URLs
// (Capabilities.URLs).
type URLReach string

const (
	// URLNever is a URL the driver gives no instance.
	URLNever URLReach = ""
	// URLOptional is a URL the driver gives an instance or withholds, as
	// the instance's URLRequest says.
	URLOptional URLReach = "optional"
	// URLAlways is a URL every instance of the driver has.
	URLAlways URLReach = "always"
)

// URLScope names one of a service's URLs by who reaches it (ADR
// 26-11-14-610 §1). Neither scope says how public the network under it is.
type URLScope string

const (
	// URLIngress is where the driver's caller, the controller managing the
	// pool, reaches the instance's service with no credential of the
	// driver's, or with the one the driver gave it beside the URL
	// (Service.Credential, ADR 26-11-17-311 §3): an internet URL, a VLAN
	// address, a loopback port, or an owner-only local socket a shim serves
	// (Service.IngressURL).
	URLIngress URLScope = "ingress"
	// URLPool is where the instance's peers, the other instances of the
	// driver in its pool, reach its service (Service.PoolURL).
	URLPool URLScope = "pool"
)

// URLScopes is every URLScope.
var URLScopes = []URLScope{URLIngress, URLPool}

// ParseURLScope reads a scope's name, refusing any other.
func ParseURLScope(s string) (URLScope, error) {
	if scope := URLScope(s); slices.Contains(URLScopes, scope) {
		return scope, nil
	}
	return "", fmt.Errorf("a URL scope of %q, not ingress or pool", s)
}

// URLCapabilities is a driver's URLReach for each URLScope, and whether its
// URLs answer only a credential it mints.
type URLCapabilities struct {
	Ingress URLReach `json:"ingress,omitempty"`
	Pool    URLReach `json:"pool,omitempty"`
	// Credential reports that every URL the driver gives answers only a
	// request carrying the credential Service mints beside it
	// (Service.Credential). The provider checks it outside the guest, where
	// the guest's root cannot loosen or answer it, and refuses a request
	// without it before the guest sees it.
	Credential bool `json:"credential,omitempty"`
	// Shared reports that the credential is the service's own rather than
	// minted for each caller (Boat's port token; ADR 26-12-08-916): every
	// Service call gives the same token, with no ID (RevokeCredential is
	// ErrUnsupported) and no expiry (Credential.Expires is zero), and only
	// the machine's destroy or commit retires it. Set only with Credential.
	Shared bool `json:"shared,omitempty"`
}

// Of is the reach of scope.
func (c URLCapabilities) Of(scope URLScope) URLReach {
	if scope == URLPool {
		return c.Pool
	}
	return c.Ingress
}

// URLMode is what a caller asks of one of a service's URLs.
type URLMode string

const (
	// URLDefault is the driver's default.
	URLDefault URLMode = ""
	// URLOn asks for the URL.
	URLOn URLMode = "on"
	// URLOff asks for none.
	URLOff URLMode = "off"
)

// URLRequest is what a caller asks of one of a service's URLs. The driver
// honors Mode where it can. Without Strict, where it cannot, the instance
// gets what the driver gives, either way; with it, the driver gives exactly
// what Mode asks or refuses the create with ErrUnsupported. Strict needs a
// Mode.
type URLRequest struct {
	Mode   URLMode `json:"mode,omitempty"`
	Strict bool    `json:"strict,omitempty"`
}

// URLRequests is a URLRequest for each URLScope. The zero value is the
// driver's default for every one.
type URLRequests struct {
	Ingress URLRequest `json:"ingress"`
	Pool    URLRequest `json:"pool"`
}

// Of is the request of scope.
func (r URLRequests) Of(scope URLScope) URLRequest {
	if scope == URLPool {
		return r.Pool
	}
	return r.Ingress
}

// Check refuses, with ErrUnsupported, a strict request the capabilities
// cannot meet: a URL the driver never gives asked on, or one it always gives
// asked off. A mode it does not know, or Strict with no mode, is an error.
func (r URLRequests) Check(caps URLCapabilities) error {
	for _, scope := range URLScopes {
		req, reach := r.Of(scope), caps.Of(scope)
		switch req.Mode {
		case URLDefault:
			if req.Strict {
				return fmt.Errorf("a strict %s URL request needs on or off", scope)
			}
		case URLOn:
			if req.Strict && reach == URLNever {
				return fmt.Errorf("the driver gives no instance its %s URL: %w", scope, ErrUnsupported)
			}
		case URLOff:
			if req.Strict && reach == URLAlways {
				return fmt.Errorf("the driver gives every instance its %s URL: %w", scope, ErrUnsupported)
			}
		default:
			return fmt.Errorf("a %s URL request of %q, not on or off", scope, req.Mode)
		}
	}
	return nil
}

// EgressFence is a kind of fence a driver holds (Capabilities.Egress).
type EgressFence string

const (
	// EgressNone is an empty Egress.Allow: nothing beyond the instance's
	// networks. vz holds it as an instance with no network device.
	EgressNone EgressFence = "none"
	// EgressAllow is an Egress.Allow that lists hosts, wildcards,
	// addresses, or ranges.
	EgressAllow EgressFence = "allow"
	// EgressCloseDNS is Egress.CloseDNS: no resolver answers the guest
	// beyond its networks. EgressNone closes DNS already.
	EgressCloseDNS EgressFence = "close-dns"
)

// SupportsOS reports whether the driver can run the given guest OS.
func (c Capabilities) SupportsOS(os OS) bool { return slices.Contains(c.GuestOS, os) }

// Installs reports whether the driver installs the given guest OS from
// media.
func (c Capabilities) Installs(os OS) bool { return slices.Contains(c.Install, os) }

// Fences reports whether the driver holds the fence e asks for: EgressNone
// for an empty Allow, which closes DNS too, and EgressAllow for any other,
// with EgressCloseDNS where it asks for CloseDNS. A nil fence is the
// provider's default, which every driver holds.
func (c Capabilities) Fences(e *Egress) bool {
	switch {
	case e == nil:
		return true
	case len(e.Allow) == 0:
		return slices.Contains(c.Egress, EgressNone)
	case e.CloseDNS && !slices.Contains(c.Egress, EgressCloseDNS):
		return false
	default:
		return slices.Contains(c.Egress, EgressAllow)
	}
}

// Config is what a driver is made with.
type Config struct {
	// Pool scopes every VM the driver lists and makes: it is in the name
	// of each, or on its label. Empty is DefaultPool.
	Pool string
	// Base is what a fresh VM starts from (InstanceSpec.From nil), in the
	// driver's own terms: docker's image reference, vz's Linux guest image
	// (a reference or a directory), boxd's image, fake's name. Empty is the
	// provider's default, where it has one (boxd's default image, vz's
	// DefaultLinuxBase, fake's), or none (docker). It is the driver's
	// configuration, never a create's (ADR 26-11-03-606). A driver with no
	// base (hcs, docker unconfigured) refuses a fresh VM.
	Base string
	// Dir is where a driver whose provider is this host's disk (hcs, vz,
	// fake) keeps its VMs and the media it downloads. Empty is DefaultDir().
	// A driver whose provider is a service (boxd, docker) keeps nothing on
	// the host and ignores it.
	Dir string
	// ShimCommand starts the process that holds a running instance, for a
	// driver whose machine dies with the process that booted it (vz) or
	// belongs to the host (hcs): a program and its leading arguments, to
	// which the shim's own are appended. Empty is this executable's `shim`
	// subcommand. A program that embeds the engine points it at a
	// subcommand of its own that calls local.ShimMain, so it ships no second
	// binary. The command is given its stdin and environment as they are:
	// until the shim is up, its stdin is a pipe from the start that spawned
	// it, which its environment names, and a shim whose start gives up
	// gives its boot up too.
	ShimCommand []string
	// Keys is the key the driver calls its provider with, asked on every
	// call. Nil is none: a driver whose provider needs a key (boxd) fails
	// its calls, and one that keeps its own (fake) acts as its owner. The
	// command line passes KeyFromEnv; nothing else reads the environment
	// for a key.
	Keys KeySource
	// DriverConfig is the driver's own configuration: a JSON object whose
	// fields its Definition describes (DefinitionOf) and its Validator
	// checks, which no other driver shares. Empty is the driver's defaults.
	// New refuses one its driver does not accept. A driver never reads
	// the environment for it: the command line reads each field's
	// ConfigField.Env (ConfigFromEnv). It holds no secret; a key is Keys'.
	DriverConfig json.RawMessage
	// Dial opens every connection the driver makes to its provider's
	// service, and is given the service's own address: boxd's API and
	// token exchange, Archil's API and process API, a Docker daemon at its
	// host (unix or tcp), the registry a local driver pulls its base or
	// runtime from (vz's and libkrun's), and the host vz downloads macOS
	// media from (install's "latest"). Set, the driver reads no proxy
	// variable (HTTPS_PROXY, boxd's ALL_PROXY): an embedder that checks
	// where a driver connects, as it connects, proxies within its dialer if
	// it proxies at all. Nil is the process's own way, proxy variables and
	// all. A shim is never given it, so libkrun's pull of a runtime removed
	// from the cache behind the driver's back, which a boot makes, dials
	// the process's own way. Which macOS media is the latest is
	// Virtualization.framework's own lookup, which no dialer can reach. A
	// name a driver resolves to hand a guest (archil's host address in a
	// member's Reach) is the process's own lookup too: no connection to
	// the provider's service, which is all Dial is given.
	Dial DialFunc
	// RootCAs is what the driver trusts, in place of the system's roots,
	// for every TLS connection it makes to its provider's service: boxd's
	// API (home and region endpoints) and token exchange, Archil's API and
	// process API, the registry vz and libkrun pull a base or runtime
	// from, and the host vz downloads macOS media from. An embedder that
	// routes a driver through a proxy that terminates TLS trusts that
	// proxy's CA for this driver's connections alone, never the process's.
	// Nil is the system's roots. A Docker daemon is reached without TLS,
	// so it has no use for it. A shim is never given it, as it is never
	// given Dial.
	RootCAs *x509.CertPool
	// Host is the pool's host, where the pool has one (ADR 26-12-01-532
	// §1): a Linux VM of another pool of the same driver and provider, made
	// by that pool's engine. Every VM the driver makes for this pool is
	// then a member, which the driver places, strips, and fences so that it
	// reaches its host and nothing else (Capabilities.Members), and Reach
	// says how. The driver looks the host up, read-only, and never lists it
	// or acts on it as one of the pool's VMs. It is the embedder's, never a
	// pool's request. Nil is a pool with no host. New refuses one on a
	// driver that holds no member, and one in the pool's own scope.
	Host *PoolHost
}

// PoolHost names a pool's host (Config.Host): a VM, by its name, in the
// pool it is in.
type PoolHost struct {
	Pool string `json:"pool"`
	Name string `json:"name"`
}

// String is POOL/NAME.
func (h PoolHost) String() string { return h.Pool + "/" + h.Name }

// ParsePoolHost reads POOL/NAME, checking both.
func ParsePoolHost(s string) (PoolHost, error) {
	pool, name, ok := strings.Cut(s, "/")
	if !ok {
		return PoolHost{}, fmt.Errorf("machine: a pool's host %q is not POOL/NAME", s)
	}
	h := PoolHost{Pool: pool, Name: name}
	return h, h.Validate()
}

// Validate checks the host's pool and name.
func (h PoolHost) Validate() error {
	if err := ValidatePool(h.Pool); err != nil {
		return err
	}
	return ValidateName(h.Name)
}

// DialFunc opens a connection, as net.Dialer.DialContext does.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Dialer is c.Dial, or a net.Dialer's where it is nil: what a driver
// dials a service with that has no proxy of its own (a Docker daemon).
func (c Config) Dialer() DialFunc {
	if c.Dial != nil {
		return c.Dial
	}
	var d net.Dialer
	return d.DialContext
}

// HTTPTransport is the transport a driver calls an HTTP service with: one
// that dials the service through c.Dial and reads no proxy variable, or,
// where Dial is nil, http.DefaultTransport's own, which takes HTTPS_PROXY;
// and that trusts c.TLSConfig's roots.
func (c Config) HTTPTransport() *http.Transport {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		t = def.Clone()
	}
	if c.Dial != nil {
		t.Proxy = nil
		t.DialContext = c.Dial
	}
	t.TLSClientConfig = c.TLSConfig()
	return t
}

// TLSConfig is the TLS a driver speaks to its service with, a new one each
// call: TLS 1.2 or later, trusting c.RootCAs, or the system's roots where
// it is nil. A driver hands it to a client that is no HTTPTransport (boxd's
// gRPC).
func (c Config) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: c.RootCAs}
}

// DirEnv overrides DefaultDir.
const DirEnv = "DISCO_VM_ROOT"

// DefaultDir is where a driver whose provider is this host's disk keeps its
// state: $DISCO_VM_ROOT, or %LOCALAPPDATA%\disco-vm on Windows,
// ~/Library/Application Support/disco-vm on macOS, and
// $XDG_DATA_HOME/disco-vm elsewhere.
func DefaultDir() string {
	if dir := os.Getenv(DirEnv); dir != "" {
		return dir
	}
	switch runtime.GOOS {
	case "windows":
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, "disco-vm")
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", "disco-vm")
		}
	default:
		if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
			return filepath.Join(dir, "disco-vm")
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", "disco-vm")
		}
	}
	return filepath.Join(os.TempDir(), "disco-vm")
}

// DefaultPool is the pool of everything made without one named.
const DefaultPool = "default"

// ValidatePool checks a pool name: 1 to 32 lowercase letters, digits,
// and single hyphens, starting and ending with a letter or digit. That fits
// in a DNS label beside the rest of a resource's name, as a boxd machine's
// name must, and a driver can end it with "--" and split it back off.
func ValidatePool(pool string) error {
	if !label(pool, 32) || strings.Contains(pool, "--") {
		return fmt.Errorf("machine: pool %q is not 1 to 32 lowercase letters, digits, and single hyphens, starting and ending with a letter or digit", pool)
	}
	return nil
}

// ValidateName checks a VM's name: 1 to 63 lowercase letters, digits, and
// single hyphens, starting and ending with a letter or digit. It is unique in
// the pool across every VM, committed or not, and in the name of what the
// driver makes for the VM (a boxd machine or snapshot, a container or a
// Docker image), which must be a DNS label in a proxy's domain, so a driver
// may refuse a name that is valid here but too long beside its pool.
func ValidateName(name string) error {
	if !label(name, 63) || strings.Contains(name, "--") {
		return fmt.Errorf("machine: VM name %q is not 1 to 63 lowercase letters, digits, and single hyphens, starting and ending with a letter or digit", name)
	}
	return nil
}

// label reports whether s is 1 to n lowercase letters, digits, and hyphens,
// starting and ending with a letter or digit.
func label(s string, n int) bool {
	if len(s) < 1 || len(s) > n || strings.HasPrefix(s, "-") || strings.HasSuffix(s, "-") {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// ResourcePrefix is how a driver starts the name of everything it makes for
// a pool, after its own prefix (boxd's "dvm-"): the pool and "--". The
// default pool's names before pools had no pool in them, so
// ResourcePool reads such a name as the default pool's.
// An empty pool is the default.
func ResourcePrefix(prefix, pool string) string {
	if pool == "" {
		pool = DefaultPool
	}
	return prefix + pool + "--"
}

// ResourcePool is the pool a name made with ResourcePrefix belongs to:
// the default pool for a name under prefix with no "--" in it, and "" for
// a name that is not under prefix at all.
func ResourcePool(prefix, name string) string {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return ""
	}
	pool, _, ok := strings.Cut(rest, "--")
	if !ok {
		return DefaultPool
	}
	return pool
}

// Forward sends the connections a guest process opens to the host on a port
// (guest.DialHost: vsock to the host on vz, hvsocket on HCS) to a Unix socket
// on the host, which something there serves, or to a guest port of another
// instance, of the pool or, on a driver that lists Capabilities.AcrossPools,
// of another pool. It is how a guest reaches a host service, or a peer,
// without a TCP listener or a network device, as libkrun maps a vsock port
// to a Unix socket. Exactly one of Socket and Instance is set.
type Forward struct {
	Port   uint32 `json:"port"`
	Socket string `json:"socket,omitempty"`
	// Instance names another instance, whose guest port InstancePort each
	// connection is spliced into while both run. While the target is not
	// running each connection is closed at once, so the guest connects and
	// reads EOF. The target sees the connection come from the host, not
	// from this instance.
	Instance     string `json:"instance,omitempty"`
	InstancePort uint32 `json:"instancePort,omitempty"`
	// Pool is the pool Instance is in; empty is the forwarding instance's
	// own. Another pool needs Capabilities.AcrossPools, and only the
	// program that embeds the engine sets one (engine.Engine.Forwards).
	Pool string `json:"pool,omitempty"`
}

// Peer reports whether the forward goes to another instance, not to a host
// socket.
func (f Forward) Peer() bool { return f.Instance != "" }

// OtherPool reports whether pool, a Forward's or an Instance's, names a pool
// other than own: an empty pool is own.
func OtherPool(pool, own string) bool { return pool != "" && pool != own }

// InstanceSpec is a new VM (ADR 26-11-03-606).
type InstanceSpec struct {
	// Name is unique in the pool, across every VM, committed or not
	// (ValidateName).
	Name string
	// From is the committed VM the new one is a copy of, as the driver
	// found it; its guest OS is the new VM's. Its Pool is the driver's, or,
	// on a driver that lists Capabilities.AcrossPools, another pool's,
	// found by a driver made for that pool; an empty Pool is the driver's. That it was committed is the
	// caller's to know: a driver whose provider cannot tell (Archil) copies
	// any stopped VM. A driver that does not report Capabilities.Commit
	// refuses it with ErrUnsupported. Nil is a fresh VM, from the
	// driver's base (Config.Base), whose guest OS is the base's; a driver
	// with no base refuses it with ErrUnsupported.
	From *Instance
	// CPUs and Memory size every boot; zero is the driver's default.
	CPUs   int
	Memory uint64
	// Forwards are served whenever the instance runs, by a driver that lists
	// Capabilities.Ports.
	Forwards []Forward
	// Bare asks for a machine that holds nothing of the provider's account
	// (Capabilities.Bare). A BareStrip driver strips it at create (boxd:
	// the in-VM CLI and its token, the git credential helper and
	// integrations, and the default network's peers), for good: a VM
	// committed from it, and a VM created from that, stay bare. A
	// BareAlways driver has met it already, and a BareNever driver refuses
	// it with ErrUnsupported.
	Bare bool
	// Networks are the provider's networks the machine peers on, in place
	// of its default one. A driver that does not report
	// Capabilities.Networks refuses them.
	Networks []string
	// URLs asks for each of the service's URLs, or for none; the zero value
	// is the driver's default for each. An ingress URL on the internet is an
	// inbound path to the guest that its egress fence never sees, answered
	// by whatever the guest's root binds to the service's port, so a caller
	// that must not have one asks for it off, strictly (ADR 26-11-12-604,
	// ADR 26-11-14-610).
	URLs URLRequests
	// Egress fences what the machine reaches beyond its networks, in place
	// before Create returns and across stop and start; nil is the
	// provider's default. It is the spec's, never a committed VM's. A driver that
	// does not hold the fence asked for (Capabilities.Fences) refuses it.
	Egress *Egress
	// Start asks Create to return the VM running, as Start with these
	// options would, so a provider that runs what it makes is never
	// stopped only to be started (ADR 26-11-23-458); nil returns it
	// stopped. It is the create's, never the VM's: nothing records it. Its
	// options are refused as Start refuses them, before anything is made,
	// and a create whose start fails removes what it made and returns the
	// start's error.
	Start *BootOptions
}

// CheckMember refuses, with ErrUnsupported, a member's create (a pool with
// a Config.Host) of a guest OS the driver holds no member of (caps.Members),
// and one that sets what the driver sets for every member: networks,
// forwards, a fence, a strip, its ingress URL asked on, or its pool URL,
// where its host reaches it, asked off (ADR 26-12-01-532 §1).
func (s InstanceSpec) CheckMember(caps Capabilities, os OS) error {
	var set string
	switch {
	case !caps.HoldsMember(os):
		return fmt.Errorf("a pool's member of %s, which the driver holds no pool for: %w", os, ErrUnsupported)
	case len(s.Networks) > 0:
		set = "networks"
	case len(s.Forwards) > 0:
		set = "forwards"
	case s.Egress != nil:
		set = "a fence"
	case s.Bare:
		set = "a strip"
	case s.URLs.Ingress.Mode == URLOn:
		set = "an ingress URL"
	case s.URLs.Pool.Mode == URLOff:
		set = "no pool URL"
	default:
		return nil
	}
	return fmt.Errorf("a pool's member is given %s by its driver, from its host, and its create names none: %w", set, ErrUnsupported)
}

// Egress is an instance's fence: what it may reach beyond its networks,
// which are never fenced by it.
type Egress struct {
	// Allow is the hostnames, wildcards (*.example.com), IPv4 addresses,
	// and IPv4 ranges the instance may reach. Empty is nothing.
	Allow []string `json:"allow,omitempty"`
	// CloseDNS asks that no resolver answer the guest beyond its networks:
	// no name is resolved through the fence, so no query carries anything
	// out. Hosts in Allow are still reached by name at whatever address the
	// guest dials, where the provider connects by name. A driver that does
	// not list EgressCloseDNS refuses it with a non-empty Allow; an empty
	// Allow closes DNS already.
	CloseDNS bool `json:"closeDNS,omitempty"`
}

// Instance is one VM, as its provider has it, committed or not: which it is
// is the caller's to record, since not every provider can tell (ADR
// 26-11-03-606).
type Instance struct {
	// ID is the provider's own: a container's or a Docker image's ID, a boxd
	// machine's or snapshot's, the directory of a local driver's VM.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Pool is the pool it is in: the pool of the driver that found it.
	Pool string `json:"pool"`
	// From is the name of the committed VM this one was created from, where
	// the provider says; empty for a fresh VM, an install, where it does
	// not, and always on a driver that does not report Capabilities.Commit.
	From string `json:"from,omitempty"`
	// FromPool is the pool From is in, where it is not this VM's own
	// (Capabilities.AcrossPools).
	FromPool string    `json:"fromPool,omitempty"`
	GuestOS  OS        `json:"guestOS"`
	CPUs     int       `json:"cpus,omitempty"`
	Memory   uint64    `json:"memory,omitempty"`
	Created  time.Time `json:"created,omitzero"`
	// Forwards are served whenever it runs.
	Forwards []Forward `json:"forwards,omitempty"`
	// Bare and Networks are as InstanceSpec's, as the provider reports
	// them: Bare is set on a BareAlways driver's every VM.
	Bare     bool     `json:"bare,omitempty"`
	Networks []string `json:"networks,omitempty"`
	// Egress is the fence the provider holds, as InstanceSpec's: nil is
	// none.
	Egress *Egress `json:"egress,omitempty"`
	// Release is the guest OS release an install resolved its media to,
	// carried by every VM created from it or upgraded to it, so an embedder
	// can key a base on it (discobox ADR 26-10-09-106 §5): what `latest`
	// was when it was installed. Nil where the driver resolved none, and
	// for a fresh VM.
	Release *Release `json:"release,omitempty"`
	// Interrupted is an install whose process ended before it finished: a
	// disk that is no committed VM, listed so it can be removed, and
	// refused a boot, a commit, an upgrade, and a VM created from it. A
	// driver that installs nothing never sets it.
	Interrupted bool `json:"interrupted,omitempty"`
}

// Release is a guest OS release: macOS's product version and build, as an
// IPSW's restore image reports them ("27.0.0", "26A428"). Version is always
// set; Build, where the media names one, tells two releases of one version
// apart, so a key made from a Release uses both (String).
type Release struct {
	Version string `json:"version"`
	Build   string `json:"build,omitempty"`
}

// String is the version, then the build in parentheses where there is one:
// "27.0.0 (26A428)".
func (r Release) String() string {
	if r.Build == "" {
		return r.Version
	}
	return r.Version + " (" + r.Build + ")"
}

// InstallSpec makes a committed VM from installation media.
type InstallSpec struct {
	GuestOS OS
	// Media is the installer: a Windows ISO, a macOS IPSW, or "latest" where
	// the driver can fetch one itself.
	Media string
	// Edition selects an image inside multi-image media (install.wim).
	Edition   string
	DiskBytes int64
	CPUs      int
	Memory    uint64
	// Agent is the disco-vm binary built for GuestOS, given to a driver that
	// lists Capabilities.Agent. hcs puts it on the install medium, and Windows
	// Setup's specialize pass installs it as a SYSTEM service that runs
	// `disco-vm guest` at boot (ADR 26-11-14-816). vz does not
	// read it: a macOS guest runs the agent each boot attaches on a drive,
	// its configured macOS agent (ADR 26-11-13-318).
	Agent string
	// Options carries driver-specific settings the spec passes through
	// untouched, such as a product key or a locale.
	Options map[string]string
	// GUI opens a window on the guest's display for every boot the install
	// makes. Drivers without Display ignore it.
	GUI bool
	// Log receives human-readable install progress.
	Log io.Writer
}

// Service is where an instance's one service is reached: by its caller and
// by its peers, with the credential the driver minted for them where its URLs
// need one. Where a program in the guest listens is Driver.Listen's. The
// driver picks both, never the caller or a committed VM.
type Service struct {
	// IngressURL is where the driver's caller reaches the service over HTTP
	// (URLIngress), with Credential where there is one: boxd's
	// https://<machine>.<zone>, archil's port hostname, a port the Docker
	// daemon publishes on its host's loopback, a loopback port fake's shim
	// serves, or the owner-only local socket a held VM's shim serves
	// (unix:///PATH, or npipe:////./pipe/NAME on Windows; DialURL). It is
	// empty for an instance whose ingress URL was asked off, on a driver that
	// can withhold it.
	IngressURL string
	// PoolURL is where the instance's peers reach the service (URLPool): a
	// direct path, http://<address>:<port>, at an address where every port
	// the guest listens on is reachable too; the ingress URL, where the
	// driver gives instances no path to each other but its ingress reaches
	// them (boxd on no networks, archil, fake); the owner-only socket of
	// a VM held on the host (vz, libkrun, hcs), whose guests reach a peer
	// only through the forwards their shims relay, never at a URL; or empty,
	// where none is. Only an http:// PoolURL that is not the ingress URL is
	// a direct path. On vz, libkrun, and hcs it is set whether or not
	// IngressURL is withheld; on boxd on no networks it is the ingress URL,
	// so none with that withheld.
	PoolURL string
	// Credential is what every URL above answers, on a driver that reports
	// URLCapabilities.Credential, and nil on any other. Each call to
	// Service mints a new one, which the driver neither keeps nor puts in
	// the guest (ADR 26-11-17-311 §§3-4); on a driver that reports
	// URLCapabilities.Shared it is the service's own, the same at each call.
	Credential *Credential `json:"credential,omitempty"`
}

// URL is the service's URL in scope, empty where it has none.
func (s Service) URL(scope URLScope) string {
	if scope == URLPool {
		return s.PoolURL
	}
	return s.IngressURL
}

// Credential is what a request to a service's URL carries, on a driver
// whose URLs answer only one (URLCapabilities.Credential): Token, in the
// header Header names, or, where Header is empty, in the URL itself (a
// signed URL), so a request carries nothing more (ADR 26-12-04-945). A
// holder keeps it until Expires, and asks Service for a new one before
// then, rather than one per request; one with no Expires, while the machine
// lasts.
type Credential struct {
	// ID is the credential's handle: what RevokeCredential takes to revoke
	// this credential alone, where the driver can. It is no secret, so a
	// caller may log it and keep it past a restart, and it means nothing
	// but to the driver that minted it. Empty where the driver cannot
	// revoke a credential on its own.
	ID string `json:"id,omitempty"`
	// Header is the HTTP header that carries Token (X-Archil-Token on
	// archil). A caller sends it under this name and hard-codes none.
	// Empty, Token is part of every URL it came with: the caller sends no
	// header, and holds each URL as the secret it is (it reaches the
	// provider's DNS and the TLS SNI in the clear where it is in the
	// hostname, and its logs where it is in the query).
	Header string `json:"header"`
	// Token is the secret, as it is written in the URL where Header is
	// empty. It reaches one service of one machine, never the driver's
	// API.
	Token string `json:"token"`
	// Expires is when Token stops opening connections. A connection
	// already open is not cut. Zero is a token that does not expire, the
	// service's own on a driver that reports URLCapabilities.Shared.
	Expires time.Time `json:"expires"`
}

// InURL reports that the token is part of the URL: a request sends no
// header.
func (c Credential) InURL() bool { return c.Header == "" }

// Check refuses a credential a request can't carry to urls, the URLs it came
// with: one with no token, a token that is no single header value where it
// goes in a header, a header that is no header's name, or a token in the
// URL that some URL of urls does not hold, or that comes with no URL. Header
// empty by mistake is caught here, since its token is then in no URL. Its
// errors never hold the token, nor a URL that may.
func (c Credential) Check(urls ...string) error {
	switch {
	case c.Token == "":
		return errors.New("machine: a credential with no token")
	case c.InURL():
		held := false
		for i, u := range urls {
			if u == "" {
				continue
			}
			if !strings.Contains(u, c.Token) {
				return fmt.Errorf("machine: a credential with no header, whose token is not in URL %d of %d it came with", i+1, len(urls))
			}
			held = true
		}
		if !held {
			return errors.New("machine: a credential with no header, and no URL to hold its token")
		}
	case !httpguts.ValidHeaderFieldName(c.Header):
		return fmt.Errorf("machine: a credential in header %q, which is no header's name", c.Header)
	case !httpguts.ValidHeaderFieldValue(c.Token):
		return fmt.Errorf("machine: a credential in header %s whose token is no single header value", c.Header)
	}
	return nil
}

// Reach is how one machine reaches another's service (ADR 26-12-01-532
// §3): how a member reaches its pool's host (Driver.Reach), and how a
// caller reaches an instance's service at one of its URLs (engine's URL).
// Exactly one of URL and Port is set.
type Reach struct {
	// URL is a TCP URL, http(s)://HOST:PORT, or a URL DialURL dials (a
	// shim's owner-only socket).
	URL string `json:"url,omitempty"`
	// Port is a guest vsock port the reaching guest dials to the host
	// (guest.DialHost), which the driver forwards.
	Port uint32 `json:"port,omitempty"`
	// Address is the IP to dial for URL's host, where the reaching machine
	// resolves no names; empty where it resolves URL's host itself.
	Address string `json:"address,omitempty"`
	// Credential is what the far side's front checks, where it checks one
	// (URLCapabilities.Credential); a request without it is refused.
	Credential *Credential `json:"credential,omitempty"`
	// TLSTerminated reports that something on the path between the two
	// terminates TLS: the provider's front, or its egress proxy, sees the
	// request in the clear.
	TLSTerminated bool `json:"tlsTerminated,omitempty"`
}

// State is an instance's power state, as its provider has it
// (Driver.State).
type State string

const (
	StateStopped State = "stopped"
	StateRunning State = "running"
	// StatePaused is a machine paused, with its memory kept: it is held,
	// attaches to nothing (ErrPaused), and resumes at Start.
	StatePaused State = "paused"
)

// Share is a host directory exported to the guest.
type Share struct {
	Tag      string
	HostPath string
	ReadOnly bool
}

// BootOptions is one boot of an instance.
type BootOptions struct {
	// GUI opens a native window on the guest's display for this boot, in the
	// process that holds the machine. Drivers without Display refuse it.
	GUI bool
	// Title names the window.
	Title string
	// Console receives the driver's own log of the boot, not guest output.
	Console io.Writer
}

// Driver is one hypervisor, and the provider that keeps everything disco-vm
// knows: the VMs of the pool it was made for (Config.Pool), committed
// or not (ADR 26-11-03-606). Every listing and lookup reads the provider;
// nothing is cached between calls.
type Driver interface {
	// SetEgress replaces the fence of an existing instance and returns the
	// policy read back from the provider. It preserves identity, storage,
	// power state, and unrelated network settings. An empty allowlist denies
	// all external egress. A provider may require the instance to be running.
	// Unsupported fences or drivers return ErrUnsupported.
	SetEgress(ctx context.Context, inst Instance, egress Egress) (Egress, error)

	Name() string
	Capabilities() Capabilities
	// Check reports whether this host can run the driver: the hypervisor
	// feature, privileges, an entitlement, a credential. It should name the
	// fix.
	Check(ctx context.Context) error

	// Install makes the VM name from installation media, committed (the
	// caller records it), and returns it as the provider keeps it. A name the pool already has is
	// ErrExists. A driver that does not list Capabilities.Install returns
	// ErrUnsupported.
	Install(ctx context.Context, spec InstallSpec, name string) (Instance, error)

	// Create makes a VM: a copy-on-write copy of the committed VM
	// spec.From, or a fresh one from the driver's base, that boots from
	// power-off with a machine identity of its own. It is stopped when
	// Create returns, or, with spec.Start, running as Start leaves it,
	// attached by Attach (ADR 26-11-23-458), and holding to Start's
	// promise below; a create whose start fails leaves nothing. A name the pool
	// already has, committed or not, is ErrExists; a From the provider no
	// longer has is ErrNotFound, and a running one is refused; a From on a
	// driver that does not report Capabilities.Commit, a From or a Forward
	// of another pool on a driver that does not list AcrossPools, and a
	// fresh VM on a driver with no base, are ErrUnsupported, and make
	// nothing. Its workspace is on its root.
	Create(ctx context.Context, spec InstanceSpec) (Instance, error)
	// Instance is the pool's VM of a name, committed or not, or
	// ErrNotFound.
	Instance(ctx context.Context, name string) (Instance, error)
	// Instances lists the pool's VMs, committed or not.
	Instances(ctx context.Context) ([]Instance, error)
	// Destroy removes the VM, stopping it first if it runs. One already
	// gone is not an error. A driver whose copies chain refuses a VM a
	// copy still needs with ErrInUse. Legacy disks require migration.
	Destroy(ctx context.Context, inst Instance) error

	// Boot starts a stopped VM in this process and returns once its guest
	// operations answer, or, on a driver that reaches its guest through its
	// provider (boxd), once the provider says the machine runs: its guest
	// operations then return ErrUnreachable until the guest answers. A committed VM whose provider has no machine left
	// is ErrCommitted, and one whose disk a VM created from it differences
	// over is ErrInUse, as they are to Start; a paused one is ErrPaused,
	// held as a running one is, which Start resumes. The machine is this process's: it lives
	// until it powers off or is killed, and a driver whose machines die
	// with their process (vz) ends it when this process ends. It is not
	// bound to ctx, which only bounds starting it.
	Boot(ctx context.Context, inst Instance, opts BootOptions) (Machine, error)
	// Start starts a stopped instance, or resumes a paused one (State,
	// ErrPaused), booting nothing, that outlives this process, and
	// returns once its guest operations answer, or once the machine runs as
	// Boot does: under a shim of its own
	// where the machine would die with its process, or as its service
	// owns it. The machine returned is attached, as Attach's is.
	//
	// Once Start, or a Create asked to start, returns, the instance is
	// running for every caller: State reads StateRunning and Attach
	// attaches, from this process or any other, until something stops or
	// pauses it, and its guest operations answer (or, on a driver that
	// reaches its guest through its provider, return ErrUnreachable until
	// they do, as Boot says). A provider that schedules a machine before it
	// boots it, or whose reads lag its own start, is waited out by the
	// driver, on the provider's state and never a fixed sleep: a read that
	// answers a machine just started as still starting is running, not
	// stopped (Daytona, Dec 8, 2026). machinetest reads each instance a few
	// times after its start to check it.
	Start(ctx context.Context, inst Instance, opts BootOptions) (Machine, error)
	// State is the instance's power state, as its provider has it now:
	// StateRunning where Attach finds a machine its provider runs,
	// StatePaused where Attach is ErrPaused (Archil at a session's limit, a
	// container someone paused), and StateStopped where Attach is
	// ErrNotRunning. Reading it wakes nothing, and a paused machine stays
	// paused. Start is the one way to undo a pause: no guest operation, no
	// attach, and no listing resumes one. A provider that cannot be asked is
	// an error.
	State(ctx context.Context, inst Instance) (State, error)
	// Attach returns the running machine of an instance, ErrNotRunning, or
	// ErrPaused for a paused one, which it leaves paused.
	// Any process may call it, any number of times, with its own
	// credentials. A guest that shut itself down while nothing watched reads
	// as not running. The machine watches for its own stop only once Done,
	// Err, or Kill is called, so attaching to run a command costs nothing
	// that outlives the call. A machine held by a process this build cannot
	// use is attached all the same, so it reads as running and stops as any
	// other does (Shutdown without reboot, Kill, Done); its other guest
	// operations and Dial return ErrStale.
	Attach(ctx context.Context, inst Instance) (Machine, error)
	// Commit freezes a stopped VM under its name so its root can be copied.
	// A driver without Capabilities.Commit refuses with ErrUnsupported.
	// The caller records the commit and never starts that VM again.
	Commit(ctx context.Context, inst Instance) (Instance, error)
	// Upgrade refuses a root replacement that would discard the workspace.
	Upgrade(ctx context.Context, inst Instance, from *Instance) (Instance, error)
	// View opens a window in this process on running inst's desktop,
	// titled title, and returns once someone closes it, ctx is done, or the
	// instance stops: from any process, not only the one that booted it
	// with BootOptions.GUI. A driver that does not report Capabilities.View
	// returns ErrUnsupported.
	View(ctx context.Context, inst Instance, title string) error
	// ViewInstall opens a window in this process on an install in progress
	// in another (Install), from its first logon on: the install of the VM
	// name, or, when name is empty, the only one. It returns once someone
	// closes it, ctx is done, or the install stops booting its guest. None
	// in progress is ErrNotFound; one not booted yet, or done booting, is
	// ErrNotRunning. Waiting for a desktop to show is reported to log. A
	// driver that does not report Capabilities.View returns ErrUnsupported.
	ViewInstall(ctx context.Context, name, title string, log io.Writer) error
	// Listen is the address a program in the instance's guest listens on
	// for its service, in guest.Listen's form: vsock:PORT (AF_VSOCK on vz,
	// the hvsocket service ID of the port on hcs), tcp:ADDR. It is the same
	// for every boot of a VM, and the engine writes it to the guest's
	// guest.ServiceFile at every start. It mints nothing, so a start never
	// does.
	Listen(ctx context.Context, inst Instance) (string, error)
	// Service is where the instance's service is reached. A URL that
	// exists only while the instance runs (a port the daemon publishes, a
	// shim's) is asked for while it is stopped: then the driver returns
	// ErrNotRunning. A URL that outlives a stop (boxd's, archil's) is the
	// same across stop and start. A driver that reports
	// URLCapabilities.Credential mints a credential at each call, so only a
	// caller that means to reach the service calls it; one that also
	// reports URLCapabilities.Shared gives the service's own instead.
	Service(ctx context.Context, inst Instance) (Service, error)
	// IssueKey makes the narrowest key the driver can for another host to
	// run this pool's machines with. An issued key expires, and cannot
	// itself issue keys: a key that could would let its holder make one
	// that outlives every revocation. A driver with no key to hand on
	// returns ErrNoKey; one whose provider cannot make such a key returns
	// ErrCannotIssue (Capabilities.Keys says which up front). It never
	// returns the caller's own key: handing that on is the caller's choice.
	IssueKey(ctx context.Context, req IssueRequest) (Key, error)
	// IssuedKeys lists the keys the driver issued for this pool under a
	// name, or under every name when name is empty, without their secrets.
	IssuedKeys(ctx context.Context, name string) ([]Key, error)
	// RevokeKey revokes a key the driver issued for this pool (by its
	// ID), so it works no more. One already gone is not an error; one the
	// driver did not issue for this pool is refused. A driver with no
	// keys returns ErrNoKey.
	RevokeKey(ctx context.Context, key Key) error

	// Reach is how a member of the pool reaches its host (Config.Host; ADR
	// 26-12-01-532 §3), read from the provider and the host, never kept: it
	// changes nothing but the credential it mints, where the host's front
	// checks one, at each call, as Service does, so only a caller that means
	// to hand it to the member calls it. A failure after the mint revokes
	// it. A member that reaches its host no more (archil: fenced to a host
	// since made again) is refused, ErrUnsupported, and is made again. A pool with no host, and a driver that holds no
	// member (Capabilities.Members), are ErrUnsupported; a host the
	// provider no longer has is ErrNotFound.
	Reach(ctx context.Context, member Instance) (Reach, error)

	// RevokeCredential revokes the credential whose Credential.ID is id, one
	// this pool's Service or Reach minted (ADR 26-12-08-286), so it opens no
	// more connections; one already open is not cut. It takes the handle
	// alone, so it works after the instance the credential was minted for is
	// committed or gone, and for a member's credential, which the host's
	// front checks. One already revoked, expired, or whose machine is gone is
	// not an error; an id of another pool's machine (or of one that is not a
	// credential's) is refused. Within the pool and its host the handle is
	// the authority: who may call it is the embedder's, as the served
	// allow-list's.
	// A driver that mints no credential (Capabilities.URLs.Credential unset),
	// or whose provider revokes none alone, so that its credentials carry no
	// ID and only expire (daytona), returns ErrUnsupported.
	RevokeCredential(ctx context.Context, id string) error

	// Report is what the driver can find out about inst beyond its State,
	// as it is now, as typed components (ADR 26-12-10-732). A driver with
	// nothing to say returns an empty report without asking its provider,
	// never ErrUnsupported. A driver that asks reports an instance the
	// provider no longer has as ErrNotFound, and a provider that cannot be
	// asked as an error; a component the driver could not
	// read is reported HealthUnknown with the error in its details, so one
	// failure costs no other component. A component that needs a running
	// machine is left out of a stopped or paused instance's report.
	Report(ctx context.Context, inst Instance) (Report, error)
}

// Report is what a driver can find out about an instance beyond its
// State (Driver.Report): its components, in the driver's order.
type Report struct {
	Components []Component `json:"components,omitempty"`
}

// Component is one part of an instance a driver reports on.
type Component struct {
	// Kind is what the component is: one the seam names (ComponentGuestInit)
	// means the same on every driver, and a driver's own is prefixed with
	// its name and a dot ("<driver>.<kind>").
	Kind string `json:"kind"`
	// Name says which one, as the provider names it (archil's
	// disco-vm-systemd).
	Name string `json:"name,omitempty"`
	// Health is the component's health as the driver reads it.
	Health Health `json:"health"`
	// Summary is one line for a person.
	Summary string `json:"summary,omitempty"`
	// Details are what a person needs to see why.
	Details []Detail `json:"details,omitempty"`
}

// ComponentGuestInit is the service that runs the guest's init (archil's
// disco-vm-systemd, which Archil's supervisor runs; daytona's, which its
// toolbox runs as a process): down when every guest operation is
// ErrGuestNotRunning.
const ComponentGuestInit = "guest-init"

// Health is a component's health.
type Health string

const (
	// HealthOK is a component working as it should.
	HealthOK Health = "ok"
	// HealthDegraded is a component working, but not as it should: starting,
	// restarting.
	HealthDegraded Health = "degraded"
	// HealthDown is a component not working.
	HealthDown Health = "down"
	// HealthUnknown is a component the driver could not read.
	HealthUnknown Health = "unknown"
)

// Known reports whether h is one of the four healths.
func (h Health) Known() bool {
	switch h {
	case HealthOK, HealthDegraded, HealthDown, HealthUnknown:
		return true
	}
	return false
}

// ReportDetailLimit is the most of a detail's text a Detail holds: its last
// bytes.
const ReportDetailLimit = 64 << 10

// Detail is one thing a driver read of a component.
type Detail struct {
	// Name is what it is (state, events, logs).
	Name string `json:"name"`
	// Source is where it was read from: a command line, an API path.
	Source string `json:"source,omitempty"`
	// MediaType is what Text is, so a viewer can render it:
	// application/json, application/x-ndjson, text/plain. A structured
	// type only when Text is that.
	MediaType string `json:"mediaType,omitempty"`
	// Text is what was read, its last ReportDetailLimit bytes; text cut
	// there starts at its first whole line, and is valid UTF-8.
	Text string `json:"text,omitempty"`
	// Error, when not empty, is why it could not be read, or that what read
	// it failed; Text then holds whatever was read, such as a command's own
	// words for its failure.
	Error string `json:"error,omitempty"`
}

// HostListener is a running machine whose guest processes can connect out to
// the host. A driver that lists Capabilities.Ports returns machines that
// implement it.
type HostListener interface {
	// Listen accepts the connections guest processes open to the host on a
	// port: AF_VSOCK to the host (CID 2) on vz, hvsocket to the parent
	// partition on HCS. A guest dials it with guest.DialHost. It lasts until
	// it is closed or the machine stops.
	Listen(port uint32) (net.Listener, error)
}

// Machine is a running guest. Boot and Start return one whose guest
// operations answer. Attach returns one that is running, which may still be
// starting (a boxd machine starting, a guest that rebooted), so its
// operations can fail until it has.
type Machine interface {
	Guest
	// Kill powers the guest off immediately. An orderly shutdown goes through
	// Shutdown instead; Kill is the fallback.
	Kill(ctx context.Context) error
	// Pause freezes the running guest whole, and returns once its provider
	// says it is paused: the driver's State then reads StatePaused, Attach
	// is ErrPaused, and Start alone resumes it (ADR 26-11-21-438 §2). A
	// driver that does not report Capabilities.Pause returns ErrUnsupported,
	// and the machine runs on. A pause that fails leaves the machine
	// running, or says why it cannot tell. Pausing a paused machine does
	// nothing, and a pause its provider still has under way is waited out.
	// A paused machine has not stopped: Done stays open, and Err nil.
	Pause(ctx context.Context) error
	// Done is closed once the guest has stopped, or once the driver can no
	// longer tell: a remote driver whose API stops answering gives the
	// machine up rather than hold its caller forever. Err is non-nil then,
	// and the guest may still be running.
	Done() <-chan struct{}
	// Err is why the guest stopped, once Done is closed; nil for a power-off.
	// It is non-nil when the driver gave the machine up without seeing it stop.
	Err() error
	// Dial opens a stream to a guest port, the agent's or the service's
	// (guest.DialablePort): vsock on vz and libkrun, hvsocket on HCS with
	// the service ID derived from the port by the vsock template, the host's
	// loopback on fake. An attached machine's goes through the process that
	// holds it. A driver that does not list Capabilities.Ports returns
	// ErrUnsupported.
	Dial(ctx context.Context, port uint32) (net.Conn, error)
}
