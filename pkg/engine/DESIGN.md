# pkg/engine

VMs and their lifecycle, above the driver seam, with no state of its own (see the root [DESIGN.md](../../DESIGN.md)). The engine is OS-neutral:
everything it does, it does through `machine.Driver` and `machine.Guest`, and
the fake driver tests all of it on every OS.

## No daemon: a running VM is its driver's

Every call reaches a running instance through its driver (`Driver.Attach`),
with the calling process's own credentials, and nothing of it outlives the
call. `Engine.State` is the driver's `Driver.State`: running, stopped, or
paused, by its provider or by `Engine.Pause` (a driver's machine's `Pause`,
refused before the driver is asked where it does not report
`Capabilities.Pause`; [pkg/machine](../machine/DESIGN.md#a-pause-is-a-capability-asked-of-the-machine-and-start-resumes-it)), which `Start` alone resumes (`Stop` resumes it to
shut it down, and `Guest`, `Dial`, and `GUI` refuse it, naming `start`; a
resume whose service file cannot be written is stopped, as a cold boot's is,
and so is one `Stop` resumed, or the error says it may still be running;
`Remove` with force destroys one that does not resume)
([pkg/machine](../machine/DESIGN.md#a-paused-machine-reads-as-paused-and-start-resumes-it)),
or unknown where the provider could not be asked. Who holds the VM is the
driver's business:

- **boxd and docker:** the service (boxd's API, the Docker daemon) owns the
  VM, whatever process started it, so `Start` is `Boot`. See
  [docs/drivers/boxd.md](../../docs/drivers/boxd.md) and
  [docs/drivers/docker.md](../../docs/drivers/docker.md).
- **hcs, vz, and fake:** a Virtualization.framework VM dies with the process
  that created it, and an HCS VM belongs to vmcompute. A **shim per VM**
  ([pkg/machine/local](../machine/local/DESIGN.md)) makes both look the same. `Start` spawns
  `disco-vm shim <id>` detached (setsid, or DETACHED_PROCESS); the shim boots
  the VM, holds it for its whole life, and exits when the VM stops. It writes
  the instance's `shim.json` (pid, loopback address, bearer token) once its
  machine answers, and serves `/status`, `/stop`, `/kill`, `/paused`, `/pause`, `/resume`, the instance's URL
  and forwards, and `/guest`, which upgrades to the agent protocol and is
  answered from its machine's guest operations (`guest.Relay`). Attach
  reaches the VM there. A crash is contained to one VM.

A program that embeds the engine (discobox) starts its shims as a subcommand of
its own binary: `machine.Config.ShimCommand` names it, and that subcommand
makes the same driver and calls `local.ShimMain`. So an embedder ships one
binary, and its VMs outlive it.

## A stop is in order, and a forced one is bounded

`Engine.Stop` asks the guest to power off (`Booted.Shutdown`), and kills the
machine only if it will not answer or not stop within the timeout, or the
caller's ctx ends first: a hard stop is a dirty unmount, and a VM committed
from one is not trustworthy. The kill, there and where `Start` stops a guest
it could not tell, gets its own budget of a minute, detached from the
caller's ctx so a caller whose ctx just ended still gets one, and bounded so
that whatever a driver's `Kill` waits on, `Stop` returns at most that long
after the earlier of its timeout and its ctx's end. The engine waits for the
kill itself, so the bound holds for a `Kill` that ignores its ctx (vz's and
libkrun's wait for their VM to end), which is left to finish on its own. A
kill that does not finish in it is an error saying the machine may still be
running; a paused instance `Stop` resumed has its state read past the
caller's ctx too, so one forced off after that ctx ended is told so.

## Every instance has one service, at an ingress URL and a pool URL

The driver, not the caller or a committed VM, picks where an instance's one
service listens in the guest (`Driver.Service`, `machine.Service`;
[ADR 0005](../../docs/adr/0005-every-instance-has-one-http-url-and-the-driver-picks-its-port.md)):
`vsock:7302` on vz, libkrun, and hcs (`guest.ServicePort`, listed in every
hcs VM's ServiceTable), `tcp:0.0.0.0:7302` on boxd, docker, and archil, and
a loopback port picked at Create on fake, whose guests share the host's. A
committed VM declares no service.

At every start, before it returns, the engine writes that address with the
guest's CopyTo to its `guest.ServiceFile` (`/var/lib/disco-vm/service`, or
`C:\ProgramData\disco-vm\service`), on disk so it outlives a reboot in the
guest. A program the caller copies in reads it, or calls
`guest.ListenService()`, and listens there.

That write is where a start waits for its guest. A driver's Start may return
once its machine runs, before its guest answers (boxd), so a copy that does
not reach the guest yet (`machine.ErrUnreachable`) is made again, backing
off, until it does or the start's timeout ends. One that reaches the guest
and fails fails the start at once.

A service has a URL for each of two audiences
([ADR 26-11-14-610](../../docs/adr/26-11-14-610-a-services-urls-are-named-by-who-reaches-them-ingress-and-pool-and-a-caller-asks-for-the-one-it-means.md)),
and `Engine.URL(ctx, inst, scope)` and `disco-vm url [--scope ingress|pool]
INSTANCE` give the one asked, never the other's in its place:

- **Ingress** (`Service.IngressURL`, the default): where the caller, the
  controller managing the pool, reaches it. boxd's
  `https://<machine>.<zone>` (the zone is the region's, `boxd.sh` in fra), its default proxy pinned to 7302 at
  Create unless ingress is asked off, and archil's port hostname, reached
  with a port token, both the same across stop and start; Docker's `http://127.0.0.1:N`, a port the
  daemon publishes at each start; fake's `http://127.0.0.1:N`, a loopback
  port its shim binds at each start; and on vz, libkrun, and hcs the
  owner-only socket the shim serves, `unix:///…/service.sock` in the
  instance's directory, or a named pipe only the owner opens on Windows,
  `npipe:////./pipe/…`. A shim splices each connection into the hypervisor
  machine's `Dial(7302)` (`machine.Machine.Dial`); its URL is in the
  instance's `shim.json`, and there is none while the instance is stopped.
  `machine.DialURL` connects to any of them.
- **Pool** (`Service.PoolURL`): where the instance's peers, the other
  instances of its pool, reach it. A direct path to the instance's address,
  where every port the guest listens on is reachable too (boxd's
  `http://<machine>.boxd:7302` on networks, docker's container address on
  its network), the ingress URL where that is how peers reach it (boxd on
  no networks, archil, fake), or on vz, libkrun, and hcs the shim's socket,
  where a guest has no network path to a peer and reaches one only through
  a `Forward` its shim relays over the peer shim's `/dial`, never at a URL.
  Only an `http://` pool URL that is not the ingress URL is a direct path.
  On vz, libkrun, and hcs the pool URL is given whether or not ingress is
  withheld; boxd on no networks has none with ingress off.

`Engine.URL` returns a `machine.Reach` (ADR 26-12-01-532 §3): the URL, the
credential it answers where the driver's URLs answer only one
(`URLs.Credential`, archil; ADR 26-11-17-311 §3), which `Service` mints at
each call, and `TLSTerminated` for an `https` URL, which is always a
provider's front, since a guest's service speaks HTTP. A holder keeps it
until it expires rather than asking per request; `disco-vm url --credential`
prints it as `HEADER: TOKEN` and its expiry, or `(in the URL)` where the
token is part of the URL (ADR 26-12-04-945). Elsewhere no URL takes a
credential, so the service authenticates its callers. Both are refused
while the instance is not running (but on boxd and archil, whose URLs last;
a request to archil's with its credential starts a stopped instance, and one
without is refused at the edge), and an instance with no URL in the scope
asked is `machine.ErrUnsupported`. A start writes the guest's service file
from `Driver.Listen`, never `Service`, so it mints nothing.

**Each URL is asked for, on or off, strictly or not** (`CreateOptions.URLs`,
`disco-vm create --url SCOPE=on|off[,strict]`; ADR 26-11-12-604), one
request for each of ingress and pool. Unset is the driver's default. A
driver honors a request where it can (boxd closes its proxies, and vz,
libkrun, and hcs withhold the socket as ingress, when asked off); without
`strict` the instance gets what the driver gives either way, and with it
the driver gives exactly that or the create is refused
(`machine.ErrUnsupported`). `Capabilities.URLs` says, for each scope,
whether a driver gives that URL never, when asked, or always, and the
engine refuses a strict request that reach cannot meet before the driver is
asked; a driver refuses one that depends on the rest of the spec itself
(boxd: a strict pool URL on no networks, ingress off). A caller that must
not have an ingress URL on the internet asks for it off, strictly: whatever
the guest's root binds to the service's port answers there, so it is an
inbound path that neither an egress fence nor the service's own
authentication holds.

Past the one service, `Engine.Dial` and `disco-vm dial INSTANCE PORT` open a
stream to the agent's port or the service's of a running instance (ADR
26-11-03-247), through the process that holds its machine, on a driver that
lists `Capabilities.Ports` (ADR 26-10-31-990): the shim's owner-only socket
on hcs, vz, libkrun, and fake. It is no
URL and needs the owner's access to the driver's directory; boxd and docker
refuse it. Where a guest has no network path to its peers (vz, libkrun,
hcs), it reaches a peer's port through a `Forward` to that instance instead
([pkg/machine](../machine/DESIGN.md#ports-not-guids)). Forwards are the
embedder's, set on the `Engine` ([below](#a-pool-scopes-everything-and-is-in-every-name)),
and every VM `Create` makes carries them.

## There are only VMs, and a VM is made fresh or from a committed VM

disco-vm has one kind of thing, a VM, named in its pool, unique across
every VM, committed or not ([ADR
26-11-03-606](../../docs/adr/26-11-03-606-disco-vm-has-only-vms-and-a-vm-is-made-fresh-or-from-a-committed-vm.md)).
There are no images, image IDs, tags, or bases a caller names. A create
leaves its VM stopped, or, with `CreateOptions.Start` (`run`), running, its
guest told where its service listens, as `Start` leaves one: the driver
starts it (`InstanceSpec.Start`), so one whose provider runs what it makes
is not stopped only to be started again, and a VM whose start or service
file fails is removed, so `run` leaves a running VM or none (ADR
26-11-23-458). A VM is made three ways:

- **Fresh** (`Engine.Create` with no `From`; `create NAME`, `run NAME`),
  from the driver's base: its configuration (`machine.Config.Base`,
  `$DISCO_VM_BASE` on the command line), never a create's. A driver with no
  base (hcs, docker unconfigured) refuses it with `ErrUnsupported`.
- **From a committed VM** (`CreateOptions.From`; `create NAME --from VM`), a
  copy of its disk, on a driver that reports `Capabilities.Commit`. A
  running VM is refused as a `From`.
- **By installing** (`Engine.Install`, `install NAME`), on a driver that
  lists `Capabilities.Install` (hcs, vz, fake): an OS from media, left
  committed with the agent, this binary, baked in (hcs, fake), or with a
  launch daemon that runs the agent each boot attaches on a drive (vz's
  macOS, ADR 26-11-13-318).

`Engine.Commit` (`commit VM`) freezes a stopped VM under its name: its data
volume and cache clone go, and its disk is what VMs are created from. A
running VM is refused. On a driver that does not report
`Capabilities.Commit` (ADR 26-11-03-868), the engine refuses `Commit`, a
`From`, and an upgrade's `--from` with an error wrapping `machine.ErrUnsupported` that names the
driver, before it asks the driver, as it refuses `Bare`, `Networks`, and `Egress`; so
do `commit`, and `--from` on `create`, `run`, and `upgrade`. A caller there makes every
VM fresh, and `info` reports `"commit": false` up front. To change a committed VM, create a VM from it, change
that, and commit it under a new name; versions are names (`app-v1`,
`app-v2`), and a caller that wants a "current" one keeps its own pointer.

**That a VM is committed is the caller's to record.** Not every provider
can tell: Archil keeps a committed sandbox as a stopped one. So
`machine.Instance` carries no committed mark, `ls` shows a committed VM as
stopped, and the caller never starts one again. A driver refuses only what
its provider cannot do (docker's committed image and boxd's snapshot have no
machine to run: `machine.ErrCommitted`), or what would corrupt a disk (hcs
boots no VM another VM's disk differences over: `machine.ErrInUse`).

What a driver keeps for a committed VM:

- hcs, vz, fake: its record and disk, left where they are
- boxd: a snapshot `dvm-<pool>--<name>`, and the machine deleted
- docker: a Docker image `disco-vm-vm:<pool>--<name>`, and the container
  removed

`rm` removes a committed VM like any. On docker, boxd, vz, and fake a VM
created from it is a disk of its own, and outlives it. On hcs, whose copies
are differencing disks over it, the removal is refused with `ErrInUse` while
a VM created from it exists. Installation media a driver downloads itself
(`--media latest`) is not a VM; a local driver keeps it in `cache/<driver>/`
under its directory, so it is fetched once per host.

## A pool scopes everything, and is in every name

`--pool` (`$DISCO_VM_POOL`, `machine.Config.Pool`; `default` when not
given; ADR 26-11-04-412) names the pool a command works in. A pool is 1 to 32
lowercase letters, digits, and single hyphens. A driver is made for one
pool, and lists and makes only its VMs: a pool's `ls` and names are its own.

The driver puts the pool in the name of everything it makes
(`machine.ResourcePrefix`): boxd's machines and snapshots and docker's
containers are `dvm-<pool>--...`, docker's committed images
`disco-vm-vm:<pool>--...` and readied bases `disco-vm-base:<pool>--...`;
a local driver records it in each `instance.json`. `--` cannot occur
in a pool, so a name belongs to exactly one pool.

A driver whose configuration names a region (boxd's, archil's, and daytona's
`region`)
is also made for one region, and lists and makes only that region's VMs:
the same pool in two regions is two sets of VMs that share a name, and
neither lists the other's. The region a driver lists is the one its
configuration names, never one the provider picks: both are required, since
boxd's default (the org's, in its console) can move, and a default of the
driver's own would move a pool's VMs out of sight the day it changed.

There are no orphans in disco-vm (ADR 26-10-23-417): everything under a
pool's names in a region is that pool's, and is listed by a driver made for
that pool and region. A program that embeds the
engine and owns a set of its own (discobox's control plane) reaps against it,
as its pool agent reaps Docker: list the pool's VMs with a driver configured
as the one that made them, region included, and in every region it has used,
remove what it does not hold, treat a failed listing as no answer, and spare
what is younger than a grace period. A driver's own short-lived resources are listed as
VMs while they run (docker's `base-<random>` readying container), and a
readying takes minutes, so the grace period
is longer than that.

**Only the embedder reaches across pools** (discobox's ADR 26-11-11-963
§§3, 5, 9). The program that embeds the engine sets two fields on each
`Engine` it opens, and no `CreateOptions` or `UpgradeOptions` carries
either, so a request a pool makes sets neither, and every name it gives is
its pool's. A pool's engine on a served driver's client is the pool's own,
so the embedder sets both in the served `Options.Create` hook instead,
which the server refuses to take from the client: on a create, since
served has no upgrade hook yet, and an upgrade there with no `From` is to
the driver's base ([pkg/machine/served](../machine/served/DESIGN.md)):

- `Engine.Forwards`, served on every VM `Create` makes: discobox's one
  forward from a sandbox to its pool machine's service port, whose
  `Forward.Pool` names the provider's scope. The engine takes a peer's
  agent port too, as it does within a pool, and that is exec and copy in
  the peer: a forward from a VM running code its embedder does not trust
  goes to the service port alone, which is the embedder's to hold to.
- `Engine.From`, a committed VM the embedder found with an engine on its
  pool, which may be another: what a VM created with no `From`, or upgraded
  with none, is a copy of, in place of the driver's base; discobox's darwin
  base VM, in a scope of its own.

**A pool with a host** is the embedder's too, set in its driver's
`machine.Config.Host`, never on the engine: every VM of the pool is then a
member, which the driver places, strips, and fences from the host, so a
create names none of that, and `Engine.Reach` is how a member reaches its
host, which the embedder hands to the member's guest. The pool's engine
never sees its host: it lists and names its own pool's VMs alone
([pkg/machine](../machine/DESIGN.md#a-pool-has-one-host-and-its-members-and-the-driver-holds-the-boundary)).
`disco-vm --pool-host POOL/NAME` sets it, and `disco-vm reach INSTANCE`
prints a member's reach.

Another pool needs a driver that lists `Capabilities.AcrossPools`; the
engine refuses it before the driver is asked, with `ErrUnsupported`, as it
refuses a forward on a driver without `Ports` and a `From` on one without
`Commit` ([pkg/machine](../machine/DESIGN.md#a-vm-reaches-another-pool-only-as-its-embedder-says)).

The project-to-pool cutover (ADR 26-11-04-412) removes `--project` and
`DISCO_VM_PROJECT`, along with the old Go names. No state migration is
provided: development resources from before the cutover must be removed
with the old binary. Provider names keep their `dvm-<pool>--<name>` shape;
local records/keys use `pool`, Docker labels use `ai.discobox.vm.pool`, and
Docker volume/cache directories use `pools`. Scope values and driver
lifecycle behavior otherwise stay the same. The engine counts no running
guests: a driver enforces `Capabilities.MaxRunning` across every pool
(`machine.ErrCapacity`).


## An instance's volumes, and a cache saved only on request

`create` and `run` give an instance a data volume (`--data SIZE`) and a
cache volume (`--cache KEY`, `--cache-size SIZE`), at
`machine.VolumePath` (ADR 26-11-02-180;
[pkg/machine](../machine/DESIGN.md#two-volumes-at-fixed-paths-and-a-cache-is-saved-only-on-request)).
`Engine.Create` refuses, with `ErrUnsupported`, a volume the driver does not
list in `Capabilities.Volumes`, and never makes a directory on the root disk
in its place; it refuses a negative size and a key that is not one
(`machine.ValidateCacheKey`), before it finds the `From`.

`Engine.SaveCache` (`cache save INSTANCE [KEY]`) publishes a stopped
instance's cache volume as a new generation of a key, the instance's own by
default, and keeps the instance; one not found stopped is refused, as
`Commit` refuses it. A save to the key the instance started from is
guarded by the generation it was cloned from (`Instance.Cache.Generation`),
so a run that began from an older cache never replaces a newer one; another
key is saved unguarded, and `SaveOptions.Force` (`--force`) drops the guard.
`Engine.Caches` (`cache ls`) and `Engine.DeleteCache` (`cache rm`) are the
driver's. A second guarded save from one instance is refused too, since the
key has moved to its own first save: force it, or save from a new instance.

`Engine.Upgrade` (`upgrade VM [--from COMMITTED]`) gives a stopped VM a new
root, a copy of a committed VM or fresh from the base, and keeps its name,
settings, data volume, and cache clone (ADR 26-11-03-782;
[pkg/machine](../machine/DESIGN.md#a-data-volume-is-its-vms-and-upgrade-gives-it-a-new-root)).
It refuses, before the driver, a VM with no data volume on a driver that
does not list `VolumeData` (one with a data volume is upgraded whatever its
driver lists now, ADR 26-11-28-860 §3), a
`--from` on a driver that does not report `Commit`, a VM
not found stopped, and a `--from` that is the VM itself, another guest OS,
or running. A `--from` it does not find goes to the driver by name, which
finishes an interrupted upgrade without it where it can and refuses it
(`ErrNotFound`) where it cannot. The old root is gone for good: a caller that wants a
way back commits the VM first. This is how a caller rebuilds a VM and keeps
its data; `rm` is the only way the data goes, besides `commit`.

## disco-vm does not converge guests

Deciding what a committed VM holds is a client's, above disco-vm ([ADR
26-10-15-703](../../docs/adr/26-10-15-703-disco-vm-does-not-converge-guests.md)).
disco-vm offers what a client converges with: exec and copy
(`Engine.Guest`), `Engine.Stop`, and `Engine.Commit`. A converged VM is one
that was created, changed through exec and copy, stopped, and committed.
