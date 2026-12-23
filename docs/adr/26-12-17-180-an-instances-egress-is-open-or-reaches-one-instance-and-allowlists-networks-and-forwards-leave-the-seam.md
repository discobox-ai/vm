# 26-12-17-180 — An instance's egress is open or reaches one instance, and allowlists, networks, and forwards leave the seam

- **Status**: Accepted (supersedes
  26-12-08-374 whole; 26-10-29-129 §2, the egress allowlist, its Deferred
  `SetEgress`, and §1's private URL as a peer's on its networks;
  26-11-14-610 §1's pool audience, §2's pool column, §4, and §6's pool
  socket on hcs; 26-11-17-311 §1's `Networks`, §2, and
  §5's close-dns case; 26-10-31-990 §4's guest-to-host and guest-to-peer
  forwards, and §5's `Egress{}`; 26-11-03-247 §2 and §3's forwards;
  26-11-03-530 §7's `Forwards` and `none` egress rows; 26-11-03-676 §5's
  egress row; 26-12-03-271 §6, the none and allow fence, and §7's pool URL;
  26-12-10-803 §1's pool URL; and 26-10-24-562's item 5, `Networks`.
  26-12-10-512 is Proposed, and its docker pool URL row changes with
  §6 below. §1's nil `Egress` for an open instance is narrowed by
  [26-12-22-165](26-12-22-165-a-list-of-vms-reports-no-egress-fence-and-only-a-lookup-of-one-vm-does.md):
  `Instances` reports no fence;
  §3's rule that a driver reporting no `EgressTo` gives no pool URL
  superseded, for a boxd driver with `accountInGuest`, by
  [26-12-17-886](26-12-17-886-every-machine-is-bare-and-a-boxd-driver-configured-to-gives-its-machines-the-account.md))
- **Date**: 2026-12-17
- **Supersedes**: 26-12-08-374

Accepted by merging #376, 2026-12-22.

## Context

discobox runs two kinds of instance (#373):

- **A pool machine** is open, for egress and for ingress.
- **A box** reaches its one pool machine and nothing else.

disco-vm's seam carries more than that. At `9f87be7`:

- **An allowlist fence.** `InstanceSpec.Egress` is a `*Egress{Allow,
  CloseDNS}` of hosts, wildcards, IPv4 addresses, and ranges
  (`pkg/machine/machine.go:714`). `Capabilities.Egress` lists the fences a
  driver holds (`:226`, `:381`), and `Capabilities.Fences` checks a spec
  against them (`:407`). boxd lists none and allow, archil lists all three,
  daytona lists none and allow, vz and libkrun list none, and hcs, fake,
  and docker list nothing (`boxd/boxd.go:135`, `archil/archil.go:94`,
  `daytona/daytona.go:101`, `vz/driver_darwin.go:79`,
  `libkrun/driver.go:84`). boxd cannot close DNS (`boxd/boxd.go:242`).
- **An in-place fence update.** `Driver.SetEgress` (`machine.go:969`)
  rewrites a running instance's fence on boxd, archil, and daytona, and is
  `ErrUnsupported` elsewhere. The served driver carries it as
  `OpSetEgress` on `PUT /v1/vms/{name}/egress` (`served/server.go:72`). ADR
  26-12-08-374 added it for discobox-ai/discobox#2173: a box fenced to its
  pool machine's edge host is stranded when the pool machine is replaced
  and its host changes.
- **Provider networks.** `InstanceSpec.Networks`, `Instance.Networks`, and
  `Capabilities.Networks` (`machine.go:689`, `:753`, `:220`) place a boxd
  machine on the caller's networks. On boxd, a machine that is isolated
  (bare) and on networks peers with exactly the machines on them that are
  not isolated (`docs/drivers/boxd.md:243`). A machine that is not isolated
  also keeps the default network's peers, and the metadata adapter at its
  gateway, which mints a JWT of the machine's owner that reaches every
  machine of the owner (`boxd/DESIGN.md:173-190`).
- **Forwards.** `Forward` (`machine.go:633`) splices a guest's vsock port
  into a host socket, or into another instance's agent or service port.
  `Engine.Forwards` is the embedder's (`pkg/engine/engine.go:49`). The
  local shim looks the peer up by pool and name on every connection
  (`local/shim.go:496`), and libkrun maps each forwarded guest port to a
  socket before boot (`libkrun/boot.go:268-318`). archil, daytona, and
  docker refuse forwards. The served server refuses a client's forward to
  a host socket or to another pool, and serves one to a peer of the same
  pool (`served/server.go:224-234`).
- **A pool URL.** `URLPool` and `Service.PoolURL` (`machine.go:283`,
  `:841`) say where an instance's peers reach its service: boxd's
  `http://<machine>.boxd:7302` on networks, else its ingress URL; archil's
  and daytona's ingress hostname; docker's container address; and on vz,
  libkrun, and hcs the owner-only socket on the host, which no guest
  reaches.
- **Across pools.** `Capabilities.AcrossPools` (`machine.go:183`) lets a
  `Forward.Pool` or an `InstanceSpec.From` name another pool. vz, libkrun,
  hcs, and fake list it. `engine.checkPool` (`engine.go:233`) refuses
  another pool on a driver without it. `local.acrossPools`
  (`local/driver.go:269`) also refuses it to a caller holding a key the
  driver issued.

What discobox does, read from its source at `eba53ee`, pinned to vm at
`affd879b63c3` (`server/go.mod:19`):

- **Boxes and their pool machine are in different pools.** The server
  makes the pool machine in the provider's pool, named for the pool, and
  the pool agent makes the boxes in the pool's own pool, named the same
  (`server/providers/discovm/poolmachine.go:225-239`). So every box is
  fenced to an instance of another pool, and the pool agent, not the
  server, makes the boxes (`pool-agent/sandboxruntime/machine.go:1176`).
- **It fences boxes two ways** (`pool-agent/sandboxruntime/fencing.go`):
  on boxd, a bare box on a network it shares with its pool machine, with
  an empty allowlist (`FencedOnNetwork`); on archil, a box on no network,
  its allowlist the pool machine's hostname, with DNS closed
  (`FencedAtEdge`; `pool-agent/poolhop.go:66-122`). It decides which from
  `Capabilities.Egress`, `Networks`, `Bare`, and `URLs.Credential`, never
  from a driver's name.
- **It reads the pool URL in both directions.** The server gives the pool
  machine's pool URL to the pool agent, which derives each box's fence and
  endpoints from it (`poolmachine.go:862-866`, `poolhop.go:63`). The server
  mints the credential boxes reach the pool machine with from the same
  scope (`server/providers/discovm/pooledge.go:136`). The pool agent
  reaches each box's agent at the box's pool URL, with the box's ingress
  URL asked off, strictly (`machine.go:1166-1176`, `:2036`).
- **It reads a box's fence back** and refuses a box whose fence differs
  from the pool's (`machine.go:1186-1198`).
- **It calls no `SetEgress`, no forward, and names no other pool in a
  `From`.** No non-test file names `machine.Forward`, `Engine.Forwards`,
  `AcrossPools`, or the driver's `SetEgress`. The held-driver way, a box
  with no network device and a peer forward, "is not asked here: no pool
  reaches one yet" (`fencing.go:31-35`). Its `From` names a snapshot of
  the pool's own (`machine.go:1120`).

How each driver could hold "reach one instance" today:

- **vz and libkrun** boot a fenced guest with no network device
  (`vz/machine_darwin.go:133`, `libkrun/boot.go:134`). The shim's relay
  to a peer is its only way out.
- **archil** writes a deny-by-default network policy
  (`archil/edge.go:69`). The pool machine's port-token hostname is the one
  name Archil gives a sandbox (`archil/edge.go:325`). A domain rule has
  Archil terminate the guest's TLS on 443 (`archil/edge.go:28-31`), and
  discobox's boxes tunnel through it already.
- **boxd** holds discobox's network fence above.
- **daytona** has only its network policy, and its service URL is a
  signed preview URL whose hostname changes at every `Service` call (ADR
  26-12-10-803). The owner rejected the header token with the unsigned
  host on vm#300 (803's Context).
- **docker** and **hcs** fence nothing.

## Decision

### 1. An instance's egress is open, or it reaches one instance

`InstanceSpec.Egress` becomes a `*EgressTo`:

```go
// InstanceSpec
Egress *EgressTo // nil: open. Set: the instance reaches Instance and nothing else.

type EgressTo struct {
	Pool     string // empty: the instance's own pool
	Instance string
}
```

- **What it reaches** is the target's service, `guest.ServicePort`. It
  reaches no other instance, no host, and nothing on the internet, and no
  resolver answers it a name beyond what reaching the target takes. A
  driver may let it reach more ports of the target. Only the service port
  is promised.
- **The target may be in any pool** the caller's credential reaches. A
  driver that reports `EgressTo` resolves a target of another pool as
  readily as one of its own, because discobox's boxes and their pool
  machine are in different pools. A caller whose credential does not reach
  the target's pool is refused (§4).
- **The driver resolves the target by name** at Create and at every Start,
  and where its mechanism allows, at every connection (§5).
- **A missing target refuses the Create** with `ErrNotFound`, and makes
  nothing. A target that is missing, stopped, or replaced later fails
  closed: the guest reaches nothing until it reaches the target again.
- **The fence is held outside the guest**, where its root cannot loosen
  it, from before Create returns, across stop and start. It is the spec's,
  never a committed VM's.
- **`Instance.Egress`** reports the target as the driver reads it back, so
  a caller can refuse an instance whose fence is not the one it expects.
  It is nil for an open instance.

### 2. A driver reports the fence with one bit

`Capabilities.Egress []EgressFence` and `Capabilities.Fences` go.
`Capabilities.EgressTo bool` says the driver holds §1, for a target in any
pool its caller reaches. A driver without it refuses a set `Egress` with
`ErrUnsupported`, and the engine refuses it first. discobox reads it once,
when it resolves a provider, in place of choosing between its two ways.

### 3. The pool URL stays, as the path between a fenced instance and its target

`URLPool`, `Service.PoolURL`, `URLCapabilities.Pool`, and
`URLRequests.Pool` stay, with a narrower audience. The pool URL is where
the instances fenced to an instance reach its service, and where the
instance its own fence names reaches it back. Nobody else is promised a
reach.

- **On archil** it is the port-token hostname, with its credential, as
  today (ADR 26-11-17-311 §3).
- **On boxd** it is `http://<machine>.boxd:7302`, the machine's name on
  boxd's internal DNS, reached on the network §5 makes.
- **On vz and libkrun** it is the owner-only socket on the host, as today.
  A guest reaches its target through the relay of §5, whose address in the
  guest is left to implementation (§8).
- **A driver that does not report `EgressTo` gives no pool URL**
  (`URLNever`): no instance there is fenced to another, so the pool URL has
  no audience. That is docker, hcs, daytona, and fake unless fake reports
  `EgressTo` (§8).
- An `http://` pool URL that differs from the ingress URL is still a
  direct path, as 610 §1 has it, because discobox tells its hop's form by
  that (`pool-agent/bootstrap.go:196`).

### 4. Who may name a target

Naming a target grants the fenced instance a reach to it. That reach is
never wider than what the namer's credential already reaches:

- **A key issued for one pool names no other.** A driver whose issued
  keys reach one pool (`Capabilities.Keys.Scope` is `ScopePool`: the
  local store's `keyRecord`, which fake issues) refuses a target in any other pool to a caller
  holding one, with `ErrUnauthorized`. That is `local.acrossPools`'s rule
  today, on this field.
- **A key that reaches the target's pool names it.** boxd's issued key is
  a member key that reaches every machine of its maker in the org
  (`boxd/keys.go:29-34`, `ScopeOrg`), and boxd's in-machine JWT reaches
  every machine of its owner (`boxd/DESIGN.md:173-190`). The account's own
  key reaches every pool. A holder of any of these already execs in every
  machine a fence could name. discobox's pool agent fences its boxes this
  way: on boxd with the member key the server issues it
  (`server/providers/discovm/poolkey.go:388`), and on archil, which issues
  none, with the provider's key through the pool's proxy
  (`pool-agent/machines.go:56-70`).
- **The served server refuses a client's `EgressTo.Pool`** other than the
  client's own, as it refuses a client's `Forward.Pool` today
  (`served/server.go:224-234`). An embedder that serves a pool its driver
  sets a target of another pool in its `Options.Create` hook, which the
  server takes from no client.
- **The pool URL's credential** is minted by whoever calls `Service` on the
  target, under that caller's own access, as today. Nothing mints a
  credential for a target on a call to the fenced instance.

### 5. Each driver holds it below the seam

`Forward`, `Networks`, and the allowlist leave the seam. The machinery
that holds §1 stays in each driver, where no caller names it.

- **vz and libkrun** boot a fenced guest with no network device, and their
  shim relays one guest port to the target's service, resolving the target
  by pool and name on every connection, as its peer dial does today
  (`local/shim.go:470-516`). libkrun's launcher keeps mapping that one port
  outbound before boot (`libkrun/boot.go:268-318`). The port is neither
  the agent's nor the service's: libkrun maps each guest port one way, and
  a relay on the service port would replace the mapping the host reaches
  the service by (`libkrun/boot.go:121-130`). Which port it is, is left to
  implementation. A replaced target is reached at the next connection.
- **archil** writes a deny-by-default policy that allows the target's
  port-token hostname and denies both resolvers, as discobox's edge fence
  does today. Start finds the target's hostname again and rewrites the
  rule when it changed. A replaced target is reached from the box's next
  start. Until then the old rule reaches the old host, which no longer
  answers, or nothing. Archil gives a hostname only with a minted token
  (ADR 26-11-17-311), so finding it mints one. Whether Start revokes that
  token at once is left to implementation. #238 still applies: whether
  the mount hosts Archil adds let a fenced guest reach another account.
- **boxd** creates a fenced box isolated (bare), always, whatever the spec
  says of `Bare` and whatever #374 decides. A box that is not isolated
  keeps the default network's peers and the metadata adapter, so it is
  never fenced. The driver puts the box and its target on a network of its
  own naming, for that target, with the box's allowlist `["none"]`. The
  box then peers with exactly the target. A target that is isolated is
  refused with `ErrUnsupported`, since an isolated box peers with no
  isolated machine. Start puts the target on the network again when it is
  a new machine under the target's name. A replaced target is reached from
  the box's next start.
- **boxd reports `EgressTo` only once a run on boxd proves no resolver
  answers an outside name** to an isolated machine on such a network with
  `["none"]`, and that a name on boxd's internal DNS outside the network
  reaches nothing. boxd leaves DNS open under an allowlist
  (`boxd/boxd.go:242`), and whether that holds with `["none"]` is not
  proven. The same run shows that two isolated boxes fenced to one target
  do not reach each other on its network. If the run shows a resolver
  answering outside names, or one box reaching another, boxd reports
  no `EgressTo` and cannot host boxes, and the owner decides what happens
  to boxd pools.
- **daytona** reports no `EgressTo`. A fence needs a host that lasts as
  long as the target, and its signed preview host changes at every
  `Service` call. The one stable candidate is the unsigned preview host
  with its token in a header, which the owner rejected on vm#300. Reopening
  that choice is the owner's decision, and this ADR does not make it.
- **docker** and **hcs** report no `EgressTo`. hcs loses its peer forwards,
  which no caller uses.

### 6. These go

- `Egress.Allow`, `Egress.CloseDNS`, `EgressFence` and its constants,
  `Capabilities.Egress`, and `Capabilities.Fences`.
- `Driver.SetEgress`, `OpSetEgress` and `PUT /v1/vms/{name}/egress`, and
  each driver's implementation.
- `Forward`, in both forms, `InstanceSpec.Forwards`, `Instance.Forwards`,
  `Engine.Forwards`, `engine.checkForwards`, and the forward half of
  `Capabilities.Ports`. `Machine.Dial` stays.
- `InstanceSpec.Networks`, `Instance.Networks`, `Capabilities.Networks`,
  and the CLI's `--network`.
- `Capabilities.AcrossPools`, `engine.checkPool`, `Instance.FromPool`, and
  the pool on `InstanceSpec.From` and `Engine.From`. A `From` names a
  committed VM of the driver's own pool.
- The CLI's `--egress` list syntax and `--close-dns`. `create` takes a
  target, `[POOL/]INSTANCE`, under a flag whose name is left to
  implementation.

boxd's `Check` that refuses a key while a host-bound secret reaches its
machines stays. boxd admits those hosts past any allowlist, `["none"]`
included (`boxd/DESIGN.md:213`), so a fenced box would reach them.

### 7. Records and machines that exist

- **A local record never boots open by mistake.** `local.Instance` keeps
  `Egress *machine.Egress` and `Forwards` (`local/local.go:70-77`). A
  record whose `Egress` is set, or whose forwards name an instance, boots
  with no network device and no relay: it reaches nothing. It reads back
  as fenced to nothing (`Instance.Egress` with no target), so a caller
  refuses it as not fenced to its target, and makes it again. A record with
  neither boots open, as it did.
- **A provider's machine keeps what the provider holds.** A boxd machine
  with an allowlist or networks, or an archil sandbox with a policy, keeps
  it. A driver reads such a fence back as a target only where it is
  exactly the fence §5 writes. Otherwise it reads back as fenced to
  nothing, never as open, and a caller makes the machine again.

**Amended 2026-12-22, while delivering #373: on boxd, a network alone is not
a fence.** The rule above says that a boxd machine with networks never reads
back as open. That rule cannot hold for a target. §5 puts every target on a
network, and a target has no allowlist and reaches the internet. For boxd,
these rules replace it:

- A machine with an allowlist reads back as its target where it is exactly
  the fence §5 writes. With any other allowlist it reads back as fenced to
  nothing.
- A machine with no allowlist reads back as open, even when it is on a
  network, because it reaches every host. A target is one. So is a machine
  that an older release put on a network without an allowlist.
- The exception is a machine that a create left when it stopped partway: one
  with no allowlist on another target's network, or on the network that a
  commit gives its copies. It reads back as fenced to nothing, and neither
  Start nor Commit boots it.

A copy that stopped partway needs one more step to fall under that exception.
boxd restores a snapshot onto the networks of the machine it was taken of,
and with no allowlist. Commit therefore puts a machine on a network kept for
its copies before it takes the snapshot, so every copy starts on that network.
Create takes the copy off it. The network's name cannot be a target's,
so a copy that stopped after its allowlist was set reads back as fenced to
nothing, and never as fenced to the machine it was copied from.

**Copies of a snapshot that an older release committed are not marked.** If a
create from such a snapshot stops between the restore and the fence, the
machine it leaves reads back as open, and Start boots it with full internet
access. boxd reports nothing that tells it from an open machine. Only the
caller can catch it. A caller that asked for a fence must compare what it
reads back with its target, and make the machine again where they differ.

**A driver's "fenced to nothing" does not say that a machine is closed.** A
local record that reads back so boots with no network device. A machine at a
provider keeps the fence the provider holds, so an older release's allowlist
still lets it reach the hosts on that list. A create that stopped partway can
leave a machine that is running with open egress. The value means that the
driver did not write the fence or did not finish it, and that a caller makes
the machine again.

**Fencing an instance changes its target's networks for good.** boxd takes a
machine that names a network out of its org's default network. The first
create fenced to a target puts the target on the network of §5, and does so
before it makes the fenced machine. From then on the target and the org's
other unfenced machines do not reach each other at `<machine>.boxd`, even if
boxd then refuses the create, and after the fenced machine is removed. The
target's internet access and ingress URL do not change. A commit that fails
also takes the machine it was committing out of the default network.

The rule for an archil sandbox with a policy does not change.

### 8. Left to implementation, not decided here

- The local relay's guest port, and the address a guest program dials it
  at.
- Whether fake reports `EgressTo`. Its guests are host processes on the
  host's loopback, so it cannot keep one from the network. A relay that
  `machinetest` can see would keep the engine, `machinetest`, and
  `internal/e2e` green on every OS, as ADR 26-12-10-512 §3 scoped fake's
  credentialed mode.
- The served wire shape of `EgressTo`, and the CLI flag's name.
- The name of the network boxd makes for a target, and when it removes it.
- Whether delivery is one PR or two. Two would first remove what nothing
  replaces (`SetEgress`, forwards to a host socket, and `AcrossPools`),
  then replace `Allow` and `Networks` with `EgressTo` in every driver, the
  CLI, and the served protocol. `Allow` and `Networks` cannot go first,
  because boxes are fenced with them today.

### 9. Conformance and the proof table

- `machinetest` drops a-fenced-instance's allowlist cases, close-dns,
  a-peer-forward, and across-pools, and gains **egress-to**, run on every
  driver that reports `EgressTo`:
  - an instance fenced to a target in another pool reaches the target's
    service, and the target reaches it at its pool URL;
  - it reaches no other instance of either pool, no host on the internet
    by address or by name, and no resolver that answers an outside name;
  - a Create fenced to a missing target is refused and makes nothing;
  - a target stopped fails closed;
  - a target destroyed and made again under its name, while the fenced
    instance keeps running, is reached when §5 says for that driver, and
    not before by any path but the new target's;
  - a caller holding a key issued for one pool (`ScopePool`), and a
    served client, are refused a target of another pool.
- `DESIGN.md`'s proof table loses its rows for the allowlist, close-dns,
  `SetEgress`, forwards, networks, and across-pools, and gains one row: a
  fenced instance reaches its target and nothing else, proven per driver on
  the provider itself. boxd's cell needs §5's run before boxd reports
  `EgressTo`.

## Alternatives rejected

- **Keep the allowlist and add a target beside it.** discobox needs only
  the target, and it builds its allowlist from one host today. Each list
  feature has its own driver work, proof rows, and pitfalls: archil's
  resolvers, boxd's open DNS, and daytona's 128-entry cap. The owner's
  rule is that disco-vm carries what discobox needs (ADR 26-12-07-520).
- **Remove the pool URL, and give the fenced instance a `Service.Target`.**
  The issue proposes removing the pool URL. discobox reads it for the box
  to reach its pool machine, for the credential it does that with, and for
  the pool to reach each box's agent with the box's ingress URL off. A
  `Service.Target` would carry the first two only. The way back from the
  pool to a box would then be the box's ingress URL, which on boxd answers
  the internet with no credential.
- **No capability, only a refusal at Create.** The issue proposes removing
  `Capabilities.Egress` with nothing in its place. discobox decides from
  what disco-vm reports, never from a driver's name (discobox ADR
  26-11-16-619), so a provider that cannot fence is refused when it is
  resolved, not at the first box.
- **No promise that a driver resolves another pool.** The issue proposes
  it. Every discobox box is fenced to an instance of another pool, so a
  driver that resolved only its own could host no box.
- **Only the embedder names another pool.** The issue proposes it. The
  pool agent, not the embedder, makes discobox's boxes, with boxd's issued
  member key or archil's provider key. A target named by a credential that
  already reaches the target widens nothing, so the rule is the
  credential's reach (§4).
- **Every issued key names no other pool.** That is local's rule today,
  and it would refuse discobox's boxd pool agent every box, because its
  member key is issued. A boxd member key reaches the target's pool
  anyway.
- **Track the target by name and provider ID.** A pool machine replaced
  under its name would strand its boxes, as discobox-ai/discobox#2173
  found, and `SetEgress` would have to stay to rebind them. Name-only
  tracking lets whoever creates a name in the target's pool capture the
  boxes fenced to it, which then reach an open machine. That is the
  embedder, a key issued for the target's pool, or a credential that
  reaches every pool. Each already execs in the target the boxes reach,
  so capture gives none of them a reach it did not have.
- **Keep `SetEgress` to rebind a running box.** Re-resolving at Start, and
  at each connection on vz and libkrun, covers #2173 with no operation that
  rewrites a running guest's fence. A rebind while the box runs is
  deferred.
- **Fence a boxd box with an allowlist of its target's ingress host.** It
  needs the target's ingress open to the internet with no credential, it
  leaves the pool with no private path back to the box, and whether boxd
  filters by name or by address behind its proxy is not known.
- **Leave a boxd box's isolation to #374.** A fenced box that is not
  isolated keeps the default network's peers and a token that reaches
  every machine of its owner. The fence must not depend on another
  decision.
- **Reopen daytona's header token for the fence.** The owner rejected it
  on vm#300, for reasons this ADR does not revisit.
- **A fence that names nothing, beside one that names an instance.** No
  discobox instance reaches nothing. vz and libkrun still boot a fenced
  guest with no network device, as the mechanism of §5.
- **Keep the pool on `From`.** discobox names a snapshot of the pool's own
  in every `From`.

## Consequences

- A breaking change to `machine.InstanceSpec`, `machine.Instance`,
  `machine.Capabilities`, `machine.Driver`, `engine.Engine`, the served
  wire format, and the CLI's flags. A client and server of different
  builds are refused by `Disco-Vm-Version`, so the wire needs no
  compatibility.
- Every driver, fake, `machinetest`, `internal/e2e`, the served protocol,
  the CLI, and the `DESIGN.md` and `REVIEW.md` files that name the removed
  fields change together, with `docs/drivers/*.md`.
- **discobox moves in step** when it moves its pin:
  - `PoolFencing` becomes a read of `Capabilities.EgressTo`, and its two
    ways become one: a box fenced to its pool machine, by the provider's
    pool and the pool machine's name.
  - The pool agent stops building an `Egress` from the pool URL
    (`poolhop.go`) and stops setting `Networks` and `Bare` on a box
    (`machine.go:1176-1182`). It keeps reading the pool URL for its
    endpoints and for each box.
  - The server stops setting `Networks` on the pool machine
    (`poolmachine.go:775`). The pool agent names the box's target with the
    key it holds, as §4 allows on boxd and archil.
  - `fenced` compares `Instance.Egress` with the target.
- discobox cannot host boxes on boxd until §5's run passes, nor on daytona
  until the owner reopens vm#300.
- #339, #340, #342, #344, and #348, which test `SetEgress`, the allowlist,
  and close-dns, become obsolete where they test what §6 removes.
- #374 must keep a target's boxd machine not isolated, because an isolated
  box peers with no isolated machine. Its boxes are isolated already (§5).
- ADR 26-12-07-520 is Proposed. If it lands, its `Capabilities` has
  `EgressTo` in place of `Networks` and `Egress`, and its
  `LocalCapabilities` has no `AcrossPools` and no forward half of `Ports`.

## Deferred

- **Rebinding a running instance's target.** Revisit when a caller cannot
  wait for the fenced instance's next start after its target is replaced.
- **An instance that reaches nothing.** Revisit when a caller needs one.
  vz and libkrun already boot such a guest.
- **A daytona fence.** Revisit when the owner reopens vm#300's choice of
  signed preview URLs, or Daytona gives a sandbox a stable name a policy
  can allow.
