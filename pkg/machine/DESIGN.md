# pkg/machine

The driver seam: `machine.Driver` and the guest's operations,
`machine.Guest`. Each hypervisor is a package below it, selected by build tags
(`drivers`), and `machinetest` is the conformance suite every driver passes.
archil, boxd, daytona, docker, local, and served have their own design notes:
[archil/DESIGN.md](archil/DESIGN.md), [boxd/DESIGN.md](boxd/DESIGN.md), [daytona/DESIGN.md](daytona/DESIGN.md), [docker/DESIGN.md](docker/DESIGN.md),
[local/DESIGN.md](local/DESIGN.md), and [served/DESIGN.md](served/DESIGN.md):
a driver an embedder serves over a stream, whose client reports the served
driver's capabilities narrowed to the embedder's allow-list, and so has no
column below.

## The driver contract is the intersection, and differences are reported

`machine.Driver` is one pool's (`machine.Config.Pool`) VMs, committed
or not (ADR 26-11-03-606): Create, fresh from the driver's base
(`Config.Base`) or a copy of a committed VM (`InstanceSpec.From`), stopped,
or running where `InstanceSpec.Start` asks, as Start leaves it, so a
provider that runs what it makes is never stopped only to be started, and a
create whose start fails leaves nothing (ADR 26-11-23-458); Install,
a committed VM from media, with the release the media resolved to
(`Instance.Release`, which every VM created from it
carries, so an embedder keys a base on what `latest` was: discobox ADR
26-10-09-106 §5); Commit, which freezes a stopped VM under its
name; Instance, Instances, and Destroy, as its provider keeps them ([the root DESIGN.md](../../DESIGN.md#the-engine-keeps-no-state-and-a-driver-keeps-it-in-its-provider)).
That a VM is committed is the caller's to record, since not every provider
can tell (Archil keeps a committed sandbox as a stopped one): a driver
refuses one only where its provider has no machine left to run
(`ErrCommitted`: docker's image, boxd's snapshot), or where a boot would
write to a disk another VM's differences over (`ErrInUse`: hcs). And a VM's
machine: Boot, in this process; Start, outliving it, or resuming it;
State and Attach, from any process; and Listen and Service
([the service URL](../engine/DESIGN.md#every-instance-has-one-service-at-an-ingress-url-and-a-pool-url)).
A machine also dials the agent's port and the service's (`Machine.Dial`)
where the driver lists `Capabilities.Ports` ([below](#ports-not-guids)).
Boot and Start return once the guest answers, or, on boxd, which reaches its
guest through its provider, once the provider says the machine runs: its
guest operations then return `ErrUnreachable` until the guest answers, and a
caller acting straight after a start tries again (`UntilReachable`). A guest
operation on a machine its provider runs but whose guest init is gone (an
archil guest whose systemd exited) returns `ErrGuestNotRunning`, from Wait
where the process had started, never an exit status a command could have
returned; it does not wrap `ErrNotRunning`, and served carries it as
`guest-not-running`. Why is in the instance's report
([below](#a-driver-reports-an-instance-as-typed-components)). A Boot or
Start that fails because the guest has no service that runs its
init returns `ErrGuestInitMissing` (`guest-init-missing`). The provider
lost the root disk and booted a blank one, something in the guest deleted the
service, or Create was cut short before it registered the service. Another
start does not help. The error does not say that the root's data is gone, so a
caller keeps the root for repair and does not discard it. Only archil returns it,
since only archil registers such a service. A running `Machine` is the
guest's operations (`machine.Guest`: Exec with stdio,
a user, environment, and directory; CopyTo and CopyFrom, as tar; Info;
Shutdown), and Kill and Done. And keys: IssueKey, IssuedKeys, and RevokeKey
([below](#a-driver-is-given-its-key-and-issues-keys-that-cannot-issue)).
hcs, vz, libkrun, and fake are `local.Hypervisor`s under
one driver that keeps their state and runs their shims
([local/DESIGN.md](local/DESIGN.md)). Anything only one hypervisor can do is
a `Capabilities` field, never a faked method:

| capability | hcs | vz | boxd | docker | libkrun | fake | archil | daytona |
|---|---|---|---|---|---|---|---|---|
| guest OS | windows | darwin, and linux (ADR 26-10-31-990) | linux | linux | linux (ADR 26-11-03-530) | host's | linux, amd64 | linux |
| max running | none | **2 macOS guests** (framework limit); Linux guests do not count | none | none | none | none | none (the plan's quota) | none |
| max machines (`MaxMachines`: VMs at once, stopped ones counted, committed ones not) | none | none | **the org's machine limit** (`GetOrgMachineLimit`'s `max_vms`, every member's machines counted), read at `Check`; boxd refuses a create past it | none | none | none | none | none: Daytona caps an organization's CPU, memory, and disk, not its machines |
| shared dirs | (Plan9, later) | virtiofs | no | no (needs an idmapped mount) | virtiofs | no | no | no |
| display | the guest's Remote Desktop in mstsc, or the agent's stream on 7301 in a window (ADR 26-11-02-274) | framework view in a native window, at boot only | no | no | no | no | no | no |
| view (`View`: a window from any process, on a running VM or an install) | yes (ADR 26-11-11-746) | no | no | no | no | no | no | no |
| ports (`Ports`: `Machine.Dial`) | hvsocket, through the shim | vsock, through the shim | no | no | vsock, through the shim: the agent's and service's ports, mapped at boot; the host's half-close is not passed on | loopback, through the shim | no | no |
| agent (`disco-vm guest` in the guest) | yes, from Install | yes: handed it at every boot, macOS on a read-only drive its launch daemon copies it off (the configured `macosAgent`, the CLI's own executable), Linux in the initrd (the configured `agent`, the linux disco-vm the CLI carries) | **no**: boxd's Exec | yes, from Create of a base | yes: the configured `agent`, the CLI's own executable (or `$DISCO_VM_AGENT`), handed it in the initrd at every boot | yes | **no**: Archil's process API | **no**: Daytona's toolbox processes, each entering the guest's systemd, which the driver runs (ADR 26-12-03-271) |
| install (`Install`: the OSes made from media) | windows: a retail ISO | darwin: an IPSW, or `latest` | **none** | **none** | **none** | the host's | **none** | **none** |
| base (`Config.Base`: what a fresh VM starts from) | **none** | Linux: a guest image, `DefaultLinuxBase` by default | an image, boxd's default by default | an image; **none** unless configured | Linux: a guest image's libkrun kernel and root, `DefaultBase` by default | a name, `scratch` by default | an OCI image; Archil's default by default | an OCI image, pulled into the project once; Daytona's default image unless configured |
| commit (`Commit`: `Driver.Commit` and `InstanceSpec.From`) | yes | yes | yes | yes | yes | yes, unless made with `NoCommit` (a test option) | yes | yes |
| sizes (`Definition.Sizes`: applies `InstanceSpec.CPUs` and `Memory`) | yes: the compute system's processors and memory, at every boot | yes: the configuration's CPU count and memory, at every boot | yes: `VmConfig` at create, and a boot resizes a machine of another size | yes: `docker update` (`NanoCpus`, `Memory`, no swap) before every start | yes: libkrun's vCPUs and memory, at every boot | yes: recorded at every boot (`fake.Size`) | yes: `vcpu_count` and `mem_size_mib` at create, and from a committed VM | yes: `cpu` and `cores_max`, `memory_mib` and `memory_max_mib`, at create; a copy keeps its source's |
| a committed VM (`Commit`) | its record and disk, left in place | its record and bundle, left in place | a snapshot `dvm-<pool>--<name>`; the machine deleted | an image `disco-vm-vm:<pool>--<name>`; the container removed | its record and bundle, left in place | its record and tree, left in place | the stopped sandbox `dvm-<pool>--<name>`, nothing marks it committed | a fork of the stopped sandbox, labeled as the VM, the sandbox itself deleted (Daytona revokes no token, so old ones reach nothing) |
| disks chain below the seam (`local.Hypervisor.Chains`) | yes: a copy is a differencing VHDX over the committed VM's | no | no | no | no: a reflink, else a sparse copy | no | yes: a copy forks the committed VM's sandbox, which Archil keeps while it has forks (`ErrInUse`) | no: a copy is a fork of the committed VM's disk, which stands on its own |
| keys (`Capabilities.Keys`) | none (`ErrNoKey`) | none (`ErrNoKey`) | **issue**, scope `org`, from a `boxd login` session only; `ErrCannotIssue` from an API key; none (`ErrCannotIssue`) once the key is known to be an org key | none (`ErrNoKey`) | none (`ErrNoKey`) | issue, scope `pool` | none (`ErrCannotIssue`: an Archil token never expires) | none (`ErrCannotIssue`): v2 makes a key only for a signed-in person's session |
| in-machine (`InMachine`: a machine the driver makes can run the driver on its own token) | no | no | with `accountInGuest` and a member key | no | no | no | no | no |
| `AccountInGuest` on an instance: it may hold the provider's account | never | never | only a machine that is not isolated, as `accountInGuest` makes | never | never | never | never | always, until a run on Daytona clears it |
| egress to one instance (`EgressTo`: `InstanceSpec.Egress`) | no | yes: no network device, and the shim relays 7303 to the target's service | yes: `isolated`, no host allowed, on a network of the target's, which takes the target off the org's default network ([boxd](boxd/DESIGN.md)) | no | yes: as vz (else a NIC on passt) | yes: the shim's relay alone, since its guests share the host's network | yes: `network.egress` denies by default, allows the target's port hostname, and denies 8.8.8.8 and 1.1.1.1 | no: Daytona gives a VM no host that lasts as long as it does |
| ingress URL (`Service.IngressURL`) | the shim's owner-only named pipe, `npipe:////./pipe/disco-vm-…` | the shim's owner-only `unix:///…/service.sock` | the default proxy, `https://<machine>.<zone>`, the domain `ListProxies` reports (the zone is the region's: `boxd.sh` in fra, `nyc.boxd.sh` in nyc) | the port the daemon publishes, `http://127.0.0.1:N`; none for a daemon on another host | the shim's owner-only `unix:///…/service.sock` | the shim's loopback port, `http://127.0.0.1:N` (with `noLoopback`, its `service.sock`) | 7302's hostname, `https://…archil.app`, unexposed, with a port token (`Service.Credential`) | a signed preview URL of 7302, `https://7302-<token>.<domain>`, new at each call, unless asked off |
| credential (`URLs.Credential`: a URL answers only one the driver mints) | no | no | no | no | no | no | **yes**: a port token per `Service`, a day long, in `X-Archil-Token` | **yes**: a signed preview URL of 7302 per `Service`, an hour long, its token in the hostname |
| pool URL (`Service.PoolURL`) | none | the ingress URL's socket | `http://<machine>.boxd:7302` | none | the ingress URL's socket | the ingress URL (a shared loopback) | the ingress URL | none |
| URLs (`URLs`: given never, when asked, or always) | ingress when asked (its default), pool never | ingress when asked (its default), pool always | ingress when asked (the default proxy, its default), pool always | ingress always (never for a daemon on another host), pool never | ingress when asked (its default), pool always | both always (with `noLoopback`, as vz) | ingress when asked (its default), pool always | ingress when asked (its default), pool never |
| paused (`State`: `paused`, which Start resumes) | by `Pause` | by `Pause` | `suspended`, `standby`, or `hibernated`, by `Pause` or someone else's `SuspendVm` (the driver turns boxd's idle timers off) | a container `Pause` or someone `docker pause`d | never | by `Pause`, or at its test hook, `fake.Pause` | at a sandbox's 24-hour session limit, or at Archil's pause, `Pause`'s too (`paused`, `pausing`) | `paused` or `pausing`, by `Pause` or Daytona's own at the 24 h lifecycle timeout, which Start resumes |
| pause (`Capabilities.Pause`: `Machine.Pause`, which Start resumes) | yes: `HcsPauseComputeSystem`, through the shim; the clock stepped at resume | yes: the framework's pause, through the shim; the clock stepped at resume | yes: `SuspendVm`, waited out to `suspended` | yes: `docker pause` | no: libkrun has no pause | yes: a mark its guest runs on under (unless `noPause`) | yes: Archil's caller pause, waited out to `paused` | yes: Daytona's pause, which keeps memory and processes; the clock within a second at resume |
| kill limit (`KillLimit`: how long the engine waits for `Machine.Kill`) | the engine's minute | the engine's minute | 6 min: `Kill` asks boxd's `StopVm` and waits for it within `killLimit` (5 min), and the engine waits a minute longer | the engine's minute | the engine's minute | the engine's minute | 11 min: `Kill` asks Archil's stop and waits for it within `waitLimit` (10 min), and the engine waits a minute longer (vm#385) | 11 min, as archil |

A driver enforces `MaxRunning` across every pool it keeps, and refuses a
boot past it with `ErrCapacity`; `local` does for hcs, vz, libkrun, and fake
([pkg/machine/local](local/DESIGN.md#a-boot-is-admitted-across-every-pool)).
`MaxMachines` is a provider's cap on the VMs that exist, which the provider
enforces: a create past it is `ErrCapacity`, and it may count VMs the pool
does not see (boxd's counts the org's). A driver that reads a cap from its
provider reads it at `Check`, so `Capabilities` does no I/O and reports none
before (ADR 26-11-15-274). The engine counts nothing. Every driver clones the same way: cold
([below](#every-copy-is-cold-and-a-vm-is-made-fast-by-what-is-in-it)).

Whether a driver sizes a machine is no capability but a fact of its
registration (`Definition.Sizes`), so an embedder reads it with no driver
and refuses a size for one that would ignore it. It is one bool: every
driver applies CPUs and memory together (`TestSizes` holds the list). The
suite reads the declaration itself and holds a declaring driver to it in
its `sized` case: the provider's size of a running instance, read back
through `machinetest.Config.Size`, is the size it was created with. A
declaring driver's run that passes no `Size` fails, unless `SkipSize` says
why (vz and hcs: nothing outside the framework reads it back yet).

## A paused machine reads as paused, and Start resumes it

`Driver.State` is a VM's power state as its provider has it now: `running`,
`stopped`, or `paused`, a machine its provider paused with its memory kept
(Archil at a sandbox's session limit; discobox ADR 26-11-16-619 §5). It is
required of every driver, and one whose provider pauses nothing reads only
running and stopped. Reading it wakes nothing, so a listing of every VM
(`Engine.State`, `ps`) leaves a paused one paused. `Start` resumes a paused
machine, booting nothing, and nothing else does: no guest operation, no
attach, no listing (discobox-ai/vm ADR 26-11-21-438 §5). `Attach` and `Boot`
of a paused VM return `ErrPaused`, which does not wrap `ErrNotRunning`,
since every caller reads that as stopped; served carries it as `paused`.
A resume fails closed: `Engine.Start` writes the service file after it as at
every start, and a resumed VM whose file cannot be written is stopped, as a
cold boot's is, its memory lost, with an error saying it resumed, was
stopped, and that a start again retries (owner, 2026-11-21); docker's
`Start` does the same for a container it unpaused whose agent does not
answer.
`Engine.Stop` resumes a paused VM and shuts it down in order, so its guest
writes out what it holds, and fails closed as the resume does: it ends
stopped, forced off if need be, or the error says plainly it was resumed
and may still be running. `Engine.Remove` with force destroys a VM still
paused once that stop failed (one that did not resume) as it is, and
refuses one left running. `Engine.Guest`, `Dial`, and `GUI` refuse a
paused VM, naming `start`; `Destroy` removes one as it is. The fake driver pauses a
running VM at its test hook (`fake.Pause`), so a caller tests its resume
with no account, and `machinetest` checks a paused VM read, refused an
attach and a boot, resumed, and destroyed on every driver given a way to
pause one (`Config.Pause`): fake, served over fake, docker (`docker
pause`), and archil (Archil's own pause, which its stand-in answers too). Reporting a provider's change of a
machine's state as it happens, rather than at a read, is not done yet.

## A pause is a capability, asked of the machine, and Start resumes it

`Capabilities.Pause` reports that a driver pauses a running machine whole
when asked (ADR 26-11-21-438): `Machine.Pause` freezes the guest, keeps its
memory, and returns once the provider says it is paused, and `Start`
resumes it, every process in it carrying on under its PID, its wall clock
within five seconds of the host's when `Start` returns. It is reported,
never probed, as `Commit` is. `Pause` is required of every machine: one
whose driver does not report the capability returns `ErrUnsupported` and
runs on, a paused machine is left so (a pause still under way, Archil's
`pausing`, is waited out), a failed one leaves the machine running, and a
paused machine has not stopped (`Done` stays open). A guest that keeps its
own clock falls behind while paused, and its driver steps it at resume
through the guest (`machine.StepClock`: vz and hcs); a container shares its
host's (docker), and boxd and Archil restore one current. `Engine.Pause`
(`disco-vm pause`) refuses a driver without the capability before asking it,
leaves a paused VM paused, refuses a stopped one, and attaches and pauses a
running one. A paused VM holds its `MaxRunning` slot. served carries it as
`OpPause`, reporting the capability only where the list allows it.
`machinetest` pauses a running machine on every driver that reports it: it
reads paused, refuses an attach, pauses again as nothing, and, held paused
(`Config.PauseHold`, 30 s), resumes by `Start` with a process it started
under the same PID and the clock current; paused again, it is stopped by a
resume and a shutdown and boots again, and destroyed whole; and under
`MaxRunning` it holds its slot. On a driver without it, `Pause` is
`ErrUnsupported` and the machine runs on (fake with `noPause`).

## Commit is a capability, and a driver without it makes every VM fresh

`Capabilities.Commit` reports `Driver.Commit` and `InstanceSpec.From`
together, since neither is any use without the other (ADR 26-11-03-868). It
is reported, never probed: a pool that would provision a VM to commit it
reads it first, since finding out by trying costs a whole provisioning. A
driver without it keeps `Commit` on its interface and returns
`ErrUnsupported`, leaving the VM as it was, running or stopped, with its
volumes; it refuses `Create` with a `From`, and makes nothing; and no VM
it lists has a `From`. `Destroy` is the same on every driver, and returns only
once the provider no longer has the VM. A driver that installs, or has no
base, makes VMs only by copying, so reports `Commit`; `machinetest` asserts
both. Every driver reports it today; fake's `NoCommit` is the one without,
so the refusals, and the suite's paths that skip a commit, run on every OS.

## Every driver copies with its own methods

A caller copies with `Guest.CopyTo` and `CopyFrom`, on every driver: any
directory, made, results the guest administrator's, the stream's modes and
links, a directory already there keeping its mode, and no size a workspace
would hit (ADR 26-12-16-612). hcs, vz, libkrun, docker, and fake copy through
the agent. archil, boxd, and daytona have no copy of their provider's that
meets this, so their methods call `internal/execcopy` over their own `Exec`.
A new driver does one or the other.

`execcopy` runs as root in a Linux guest. A copy in reads the caller's tar
once and writes nothing on the host: it sends the directories as a list that
`CopyInScript` makes before `tar -x` sees the rest (ADR 26-12-03-849), and
writes 512 KiB at a time (`CopyChunk`). The list and the tar are each held up
to 8 MiB (`CopyPart`). A copy whose two together fit is one process. A larger
one is staged as it is read, because a stdin write that fails can't be sent
again: nothing says whether the guest got it. So each full part is written by
a process of its own to a new file in a stage in `/var/tmp`, its SHA-256 read
back, and a part whose process fails with `ErrUnavailable` is written again by
a new process to another file, up to four tries with a growing wait, as are
the stage, the unpack of the tries read back right, and a failed copy's clean.
The unpack takes the list's parts before the tar's, so no `tar -x` runs until
the caller's stream has ended. The unpack and the clean claim the stage by
`mv`, since a call answered 502 may still run; a killed unpack's claimed stage
is the clean's to remove, unless an earlier try was lost and may still read
it. After one, a retry that ran no unpack (`CopyStageClaimed`) keeps
`ErrUnavailable`. It needs `find`, `sha256sum`, `mv`, and room for the copy in
`/var/tmp` (ADR 26-12-11-517).

A copy out runs `CopyOutScript`, which tars the path into an unlinked file in
`/var/tmp` and answers each count the host asks for with a chunk of at most
that much, the host stopping at a short one, so no provider is sent output
nobody asked for. Both directions ask for `ExactOutput`, so a provider that
drops output fails them at once rather than leave the host waiting. Both
scripts first check for their tools and exit `CopyMissingTools`, which is
`ErrUnsupported` naming them. A copy out is bound to its context until its tar
is read, and a reader that closes it early kills the process, unless the guest
has sent its last chunk. An exec that fails with `ErrUnreachable` fails the
copy with it, so the engine's start retries the service file.

`internal` keeps `execcopy` from discobox and any other caller.
`internal/copyin.Play` plays every script under a fake guest's root, for the
fakes of the drivers with no agent.

## A driver's configuration is its own

What differs between providers is not abstracted (ADR 26-11-11-215): each
driver takes `Config.DriverConfig`, a JSON object of fields no other driver
shares. `machine.Register` takes its factory, its `Definition` (a
description, its base, a `ConfigField` per field, in the shape of
discobox's `sandbox.ProviderDefinition`, plus `Default`, `Env`,
`Privileged`, `AgentOS`, `Format`, and `Retired`, and its secret), and
its `Validator`, all required. `Config.Base` stays common, described per driver by
`Definition.Base`, nil where the driver takes none (hcs; ADR 26-11-12-461).
A base that names an OCI image says so (`Format: machine.OCIImage`; archil
and docker; ADR 26-11-20-547): an embedder holding a public image of that
format, pulled with no credential, sets every such driver's base to it
unless its own configuration names another, so the driver's default is the
command line's alone. A base only the driver knows
the form of (a guest image, boxd's image name, fake's name) has no format.

- **A driver decodes its own type** (`machine.DecodeConfig[T]`, refusing a
  key T lacks) in one `decode` that applies its defaults and checks its
  values for its factory and validator alike; an error names a field.
- **`New` normalizes before it constructs** (`machine.Normalize`): a key the
  definition does not list, a missing required field, a retired key beside
  its replacement are refused. A removed storage key is refused with its
  provider’s migration guidance (ADR 26-12-09-169), but archil's `dataDisk`,
  which is retired (ADR 26-12-10-516). A retired key is decoded into its
  replacement, or dropped, for good; then the driver's validator.
- **A driver reads no environment for its configuration**; the command line
  does (`ConfigFromEnv`, `ConfigFromValues`), as for a key. What a boot
  reads (an agent) its hypervisor holds, and a local driver's `Start`
  writes the configuration owner-only to the VM's directory; the shim reads
  it there, and one whose driver has another is refused.
- **A configuration is trusted as the key is.** A field that names a host
  resource, or where the key or a guest's data goes, is `Privileged`
  (`TestPrivileged` holds the list); a URL the key goes to is `https`, or
  `http` to loopback (`CheckKeyURL`); an agent is a regular file at an
  absolute path, checked before it is read (`CheckFile`), and an executable
  for the guest's platform (`agent.Check`: a linux ELF, or a Mach-O for a
  macOS guest), which `agent.Pull` also requires of the published agent it
  pulls by digest.

## A driver is given its key, and issues keys that cannot issue

A driver calls its provider with the key `Config.Keys` answers, asked on
every call, so one process runs engines with different keys and a key
replaced where its source reads it is used from the next call (ADR
26-10-24-562). A driver given no source has no key and never reads the
environment for one: the command line passes `machine.KeyFromEnv`, which
reads the variables its secret names (`SecretField.Env`: archil's
`ARCHIL_API_KEY`, boxd's `BOXD_API_KEY`, `BOXD_TOKEN`; fake's
`DISCO_VM_FAKE_KEY`). A `Key`'s `Secret` is opaque: it prints, formats, and
logs without it.

A driver declares its secret in its definition (`Definition.Secrets`,
type `secret`; ADR 26-11-12-461), at most one, since `Config.Keys` carries
one: its variables, and every place it is sent (`SecretSend`: the
privileged field naming the host, or the hosts; the protocol, method, and
path; the header or JSON body field), one send per form it takes (boxd's
`bxd_` API key goes only to the token exchange's body, a token is every
gRPC call's bearer). `machine.SecretSends` resolves them for a
configuration, for a proxy that swaps a stand-in for the real key. A secret
is written, never read back: it is no field of a configuration, which
refuses its key by name, and no definition, `info`, help, error, or file
carries its value. Each driver's test drives its real client and checks
the key arrived where `SecretSends` says and nowhere else.

A driver that can authenticate as the machine it runs on, with no key,
declares it (`Definition.InMachine`): the privileged boolean field that turns
it on, off by default, and every endpoint a process on the machine reaches
for the credential (`MachineEndpoint`: the machine's default gateway, or a
host or CIDR, and a port). boxd's is `inMachine` and `<gateway>:9002`, its
metadata adapter. The endpoints are the provider's and answer any process on
its machine, whether the driver uses them or not, so an embedder that runs
other processes on such a machine (sandboxes, a proxy, a builder) keeps them
from every endpoint listed, whatever the configuration, and reads the field
only to learn whether the driver authenticates that way. Every other driver
declares none (`TestInMachineAuth` holds the list).

The definition does not say whether that works on a machine this driver makes.
`Capabilities.InMachine` does. An embedder that runs the driver on such a
machine reads it after `Check`. When it is false, the embedder gives that driver
another credential.

`Config.Tokens` keeps the token a driver exchanges its key for (ADR
26-12-21-618). boxd is the only driver that makes an exchange. The driver
decides what an entry holds, when it is renewed, and how long a call waits.
The `TokenCache` decides where entries are kept, and gives one caller at a time
the entry's lock. `Load` and `Update` never wait and never fail: a cache that
can't use its place keeps entries in memory. The key is never given to the
cache, and a `SavedToken` prints, formats, and logs without its token. Nil is
`NewMemoryTokens`, so an embedder writes no token to disk unless it asks to.
The command line passes `internal/tokenfile`, a directory of files. Each file
is checked when it is opened, not by its path: this user must own it, and no
other user may be able to open it. A directory or file that fails the check
ends the use of files for that command, with one warning.

`Config.Dial` dials every connection a driver makes to its service (boxd's
gRPC and token exchange, archil's API and process API, a Docker daemon, the
registry vz and libkrun pull a base or runtime from, the host vz downloads
macOS media from), at the service's own
address: set, a driver reads no proxy variable, so an embedder checks where
it connects as it connects, and proxies within its dialer if at all. Nil is
the process's own way, proxy variables and all. A driver takes it as
`Config.Dialer()` and `Config.HTTPTransport()`, and hands the transport to
`linuximage.Pull`. A shim is never given it, so libkrun's boot re-pulling a
runtime removed from the cache dials the process's own way. Which macOS
media is the latest (install's `latest`) is Virtualization.framework's own
lookup, out of any dialer's reach; vz downloads what it names itself, through
the transport.

`Config.RootCAs` is what a driver trusts, in place of the system's roots, for
the TLS of those same connections, so an embedder whose proxy terminates TLS
trusts its CA for one engine's driver, never for its whole process. Nil is
the system's roots. A driver takes it through `Config.HTTPTransport()` (its
`TLSClientConfig`) and `Config.TLSConfig()` (boxd's gRPC credentials), never
a `tls.Config` of its own. A Docker daemon is reached without TLS, and a shim
is never given it, as with `Dial`.

`IssueKey` makes the narrowest key the driver can for another host to run the
pool's machines. An issued key expires (a TTL is required) and cannot
itself issue keys; a driver that cannot promise both returns `ErrNoKey` (it
has no credential to hand on) or `ErrCannotIssue` (its provider cannot make
one), never the caller's own key. Issued keys are named for the pool, so
`IssuedKeys` finds them by name, and `RevokeKey` refuses one the driver did
not issue for the pool; `disco-vm key revoke` refuses an ID it does not
list, so a typo never reads as revoked. A provider's refusal of a key is
`ErrUnauthorized`. A call that the provider's service, or the gateway in
front of it, answers as unable to serve for now (HTTP 502, 503, or 504) is
`ErrUnavailable`, as is a guest operation cut off before the provider said
how it ended (archil), so a caller waits it out as a network fault and
never takes it for a refusal (archil, daytona, and boxd's API-key exchange,
its one HTTP call; boxd's gRPC calls say so in their own code, `Unavailable`,
which its guest also answers while it is not reachable yet).
`State` and `Attach` also return `ErrUnavailable` for a machine that its
provider still reports as starting or resuming when the driver stops waiting
for it (archil). The machine may yet run, so a caller never takes the error to
mean that it is stopped.

An instance holds nothing of its provider's account: no credential of the
account, no tool in the guest that acts as it, no integration it set up, and
no peer on a default network of the account's (`Driver.Create`; ADR
26-12-17-886). Outside that on boxd: an isolated machine still mounts the
account's coding-agent logins, not yet read with an agent connected (vm#418),
and a restore keeps a token a guest saved to disk. Also excepted is any
instance that reports `AccountInGuest`: a boxd machine that is not isolated,
as `accountInGuest` or an older release made, and every Daytona VM, until a
run on Daytona shows that its guest holds no credential.

A new driver sets it on every instance until a run shows otherwise. No request
in `InstanceSpec` turns it on or off. A committed VM on boxd reports it false,
because boxd's snapshot does not say how its machine was made. A driver that
may make such an instance reports no `EgressTo`, so no caller has to check the
field before it trusts a fence (`machinetest`).

`Egress` at create says what an instance reaches (ADR 26-12-17-180). Unset,
the instance is open: it reaches what the provider lets it. Set, it names one
instance (`EgressTo`, a pool and a name), and the instance reaches that
target's service and nothing else: no other instance, no host, and no
resolver that answers an outside name. There is no list of hosts, and nothing
changes an instance's egress after Create.

- **The fence is held outside the guest**, where the guest's root cannot
  loosen it. It is in place before Create returns and lasts across stop and
  start. A driver whose provider holds the fence reads it back, and a VM that
  is not fenced as asked is removed and its Create fails. The fence is the
  spec's, never a committed VM's.
- **The target is found by name**: at Create, where a missing one is
  `ErrNotFound` and nothing is made; at every Start; and on vz, libkrun, and
  fake at every connection. A target that is stopped or gone leaves the
  instance reaching nothing. One made again under its name is reached from the
  next of those moments.
- **The target may be another pool's**, where the caller's credential reaches
  that pool. A driver called with a key issued for one pool (`ScopePool`)
  refuses a target of another with `ErrUnauthorized`. This is the only thing
  of another pool an instance can name: a `From` of one is `ErrUnsupported`.
- **The target reaches the instance back**, at the instance's pool URL. A
  driver therefore gives a pool URL where it reports
  `Capabilities.EgressTo`. boxd with `accountInGuest` gives one too, though it
  reports no `EgressTo`, because its VMs are the ones another boxd driver
  fences VMs to.
- **`Instance.Egress` is what the driver reads back.** A fence that is not
  exactly one the driver writes, such as an earlier release's allowlist, reads
  as an `EgressTo` that names no instance, which these documents call fenced to
  nothing. It is never read as open, but it does not say that the VM is closed.
  A local driver boots such a VM with no network device. A VM at a provider
  keeps the fence the provider holds, so it still reaches the hosts an older
  allowlist names. One whose create was cut short may be running with open
  egress. The caller makes the VM again.
- **A list reports no fence** (ADR 26-12-22-165). `Instances` leaves `Egress`
  nil on every VM, on every driver, and makes no request to read one, so a
  provider that reads fences one VM at a time cannot fail or hang the list on
  one of them. A nil from a list does not say that the VM is open. `Instance`
  reports the fence or fails. If the provider answers 404 for the policy of a
  VM it has just listed, the VM was deleted, and `Instance` returns
  `ErrNotFound`. `Engine.Get` reads a VM it found in a list again with
  `Instance`, but for an interrupted install, whose name may be another VM's.
  A driver method that takes an `Instance` reads the fence from its provider
  or record, never from the field.

A driver that cannot do all of this does not report `Capabilities.EgressTo`,
and refuses a set `Egress` with `ErrUnsupported`.

`URLs` at create asks for each of the service's URLs, by who reaches it,
ingress (the driver's caller) and pool (the instances fenced to it, and the
one it is fenced to), on or off,
strictly or not; unset is the driver's default (ADR 26-11-12-604; the
scopes are ADR 26-11-14-610's). `Capabilities.URLs` is each scope's reach
(`URLNever`, `URLOptional`, `URLAlways`). A driver honors a request where
it can; a strict one it cannot meet, a URL it never gives asked on or one it
always gives asked off, it refuses (`URLRequests.Check`, in every driver's
Create and the engine's). A reach that depends on the rest of the spec is
reported as the common case, and the driver's Create refuses what it cannot
meet. Neither scope
says how public the network under it is: an ingress URL may be on the
internet, a VLAN, the host's loopback, or a socket only the owner opens. A
URL is `http`, `https`, `unix`, or `npipe`, and `DialURL` connects to any
of them. The provider reports no request on `Instance`: `Service` says
which URLs an instance has. Where a driver reports `URLs.Credential`, every
URL answers only the credential `Service` mints beside it
(`Service.Credential`: a header, a token, an expiry), checked at the
provider's edge, outside the guest (ADR 26-11-17-311 §§3-4). With no
header, the token is part of every URL (a signed URL, ADR 26-12-04-945): a
request carries nothing more, and the URL is the secret.
`Credential.Check` refuses one a request can't carry, including a token in
the URL that some URL doesn't hold. `Service` mints
one at each call and the driver keeps none, so only a caller that means to
reach the service calls it, and keeps the credential until it expires; where
the guest listens is `Listen`, which mints nothing, so a start never does.
A driver revokes a machine's credentials when it destroys or commits it, and when it forks one, so none outlives its machine. Each
credential also carries `Credential.ID`, a non-secret handle, and
`RevokeCredential(id)` revokes that one alone (ADR 26-12-08-286): it needs no
instance, so it works after the VM is committed or gone; a repeat is not an
error, an ID of another pool is refused, and a driver that mints none is
`ErrUnsupported`. daytona is the exception: Daytona revokes no single signed
URL and the driver revokes none at a commit, so its credentials carry no ID,
`RevokeCredential` is `ErrUnsupported`, and a commit gives the VM a new
sandbox, which an old URL does not name. Token life stays fixed.

## The VM root holds its workspace

Every driver creates VMs and copies without separate data and cache disks
(ADR 26-12-09-169). No operation replaces a VM's root (ADR 26-12-17-654).
A caller rebuilds on the existing root, or destroys the VM and creates
another. An archil VM made with a data disk keeps its workspace on that
disk, not on its root. It keeps working with the disk until `Destroy`
deletes both (ADRs 26-12-09-454 and 26-12-17-654). Other legacy disk-backed VMs must
be exported and migrated before automated lifecycle changes. A disk of a
reused name is neither attached nor removed by fresh create.

## Ports, not GUIDs

Where there is an agent, it listens on **port 7300**. On vz that is AF_VSOCK.
On hcs it is the hvsocket service ID `00001C84-FACB-11E6-BD58-64006A7986D3`,
which is the vsock template GUID with the port in its first field
(`winio.VsockServiceID`). The hcs driver must list that ID in the VM's HvSocket
ServiceTable. On docker it listens on a root-only unix socket, which
`disco-vm pipe` reaches through docker exec. boxd has no socket from the host
into the guest and no agent: its guest operations are command lines over
boxd's authenticated Exec stream ([boxd/DESIGN.md](boxd/DESIGN.md)). 7301 is a Windows
guest's display stream (`guest.ServeDisplay`).

A driver that lists `Capabilities.Ports` (hcs, vz, libkrun, fake) reaches
guest ports through the process that holds the machine (ADR 26-10-31-990,
which brings back the raw guest port ADR 0001 §3 took off the seam). Every
port is known at boot, since libkrun maps a guest port only before its VM
starts (ADR 26-11-03-247):

- **Caller to guest:** `Machine.Dial(port)` of the agent's port (7300) or the
  service's (7302) alone (`guest.DialablePort`), through the shim's `/dial`
  for an attached machine, which dials the service where the hypervisor
  serves it (fake's loopback port); `Engine.Dial` and
  `disco-vm dial INSTANCE PORT`. Any other port is `ErrUnsupported` on every
  driver. The service stays one port, at its ingress and pool URLs (ADR
  0005, ADR 26-11-14-610). boxd and docker
  return `ErrUnsupported`.
- **A fenced guest to its target:** the shim of an instance with an `Egress`
  accepts the guest's connections to the host's port 7303
  (`guest.TargetPort`, `local.HostListener`) and splices each into the
  target's service port, through the target's shim, found by pool and name at
  every connection. The port is neither the agent's nor the service's, since
  libkrun maps each guest port one way. The guest connects out with
  `guest.DialHost(guest.TargetPort)` (vsock to CID 2 on vz and libkrun), or
  `disco-vm dial-host 7303` from a shell. Half-closes pass through, but
  libkrun keeps the host's: it resets a stream the host half-closes, so the
  relay closes the stream instead. While the target is stopped each connection
  is closed at once: the shim has already accepted it, so the guest connects
  and reads EOF. The target sees the connection come from the host. The relay
  outlives the caller's process, as the shims do. No other guest port reaches
  the host.

## A window shows a guest's desktop, and closing it leaves the VM running

A window is never the VM's owner: it closes when the VM stops, and closing it
leaves the VM running. Two kinds open one:

- **A boot.** `run --gui`, `start --gui`, and `install --gui` ask for a window
  on that boot: the engine passes `BootOptions.GUI` (and `InstallSpec.GUI`
  for an install's boots), and the driver opens it in the process that
  called `Boot`, which owns the VM: the shim (`shim --gui`) for `run` and
  `start`, the CLI for an install. A driver without `Capabilities.Display`
  refuses GUI with `ErrUnsupported` rather than ignoring it.
- **Any process, later** (`Capabilities.View`, ADR 26-11-11-746).
  `disco-vm gui INSTANCE` (`Engine.GUI`, `Driver.View`) opens a window on a
  running instance, and `disco-vm gui --install [NAME]`
  (`Engine.GUIInstall`, `Driver.ViewInstall`) one on an install another
  process runs, named by the VM it makes, or the only one. Every driver has
  both methods; one without `View` returns `ErrUnsupported`, and the engine
  refuses before calling it. hcs reports it; vz's window needs the VM object
  the shim holds, so it opens only at boot.

The local driver gives `View` through the shim to the hypervisor's
`Hypervisor.View`, with a function that opens the guest's display stream:
the shim's `/display`, a route of its own that takes no port, since an
attached machine's `Dial` reaches the agent's and the service's ports alone.
It marks an install's VM directory with `installing.json` (its record and the
installing process) while it runs, skips one whose process is gone, and
hands its machine directory to `Hypervisor.ViewInstall`, which finds the
install's machine itself: hcs by a record its install writes beside the
disk.

A native window on macOS must run on the process's main thread, which only
`main` can give away. So `main` locks its goroutine to the main thread and runs
the program through `machine.Main`. A driver that shows windows installs a
`machine.MainLoop` there; vz brings AppKit up on the main thread only when the
first window is asked for, so no other command (and not the guest agent) ever
touches it.

## A driver reports an instance as typed components

`Driver.Report` (ADR 26-12-10-732) is what a driver can find out about an
instance beyond its `State`: `Component`s, each a `Kind`, a `Name`, a
`Health` (`ok`, `degraded`, `down`, `unknown`), a one-line `Summary`, a
`Reason` where a caller can act on the cause, and
`Detail`s a person reads to see why, each its `Source`, a `MediaType`, its
last `ReportDetailLimit` bytes from a whole line, and an `Error` when it
could not be read. A
kind the seam names (`ComponentGuestInit`) means the same on every driver,
so a caller acts on it without knowing the driver; a driver's own is
`<driver>.<kind>`. A driver with nothing to say reports nothing, never
`ErrUnsupported`; a component it could not read is `unknown`, never the
call's error; a component that needs a running machine is left out of a
stopped one's report. archil reports its systemd's service as a
`guest-init`, and daytona the toolbox process that runs its systemd;
served carries none. The one `Reason` is `ReasonInitMissing`
(`init-missing`): a `guest-init` is `down` because the guest has no service
to run its init when the report is read. The reason can be temporary on a
healthy instance, while it is being created or started. Only
`ErrGuestInitMissing` from a Boot or Start called after Create has succeeded
is a settled answer.

## Every copy is cold, and a VM is made fast by what is in it

Create makes one kind of copy (ADR 26-10-15-851): a copy-on-write copy of
the committed VM's disk, with a machine identity of its own, which Boot
starts from power-off. There are no clone modes, no staged VMs, and no
`warm` command. Work that every VM needs goes into a committed VM, by
shaping a guest and committing it, so a VM created from it starts with it
done.

What warming left behind is upgraded, not used:

- **`warm/` under a root** is no longer read, and nothing stops a warm shim
  any more. On hcs, first `stop` the running fork clones of the template: a
  running clone may live on the template's memory, while a stopped one boots
  from its own disk. Then end the `disco-vm
  shim --warm <layer>` process (Task Manager, `Stop-Process`), which ends the
  template system with its last handle, and delete `warm/` by hand.
- **A boxd stage's own snapshot** is no longer anything disco-vm lists. Delete
  it with `boxd snap rm`; a machine resumed from it outlives it.
- **An instance cloned fast** that has booted once is a cold instance on its
  own disk: a vz resume clone gets an identity of its own at its next boot,
  and an hcs fork clone's disk differences over the template disk in its own
  directory, which is why hcs still refuses to commit one. An instance
  prepared fast and never booted (vz's `resume.pending`, an hcs fork ticket)
  is refused at start: remove it and create it again.

Fast clones may come back once every driver's snapshots are proven
(the ADR's Deferred section), with a design of their own.

## Sentinels on the wire

`ErrorCode` and `ErrorSentinel` own the stable code mapping for machine
sentinels. Both served's JSON errors and guest's error response headers use
it, so `errors.Is` survives either transport. Transport-specific errors stay
with their transport; an unknown code has no machine sentinel.
