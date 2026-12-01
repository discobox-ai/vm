# 26-12-01-532 — A pool has one host and its members, and the driver holds the boundary between them

- **Status**: Proposed
- **Date**: 2026-12-01
- **Issue**: #232 (for discobox-ai/discobox's ADR 26-11-24-077, discobox-ai/discobox#1522)
- **Supersedes in part** (both shipped, so superseded, not amended):
  - [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
    §3's `machine.Endpoint{URL, Credential}`, which `Engine.URL` returned:
    it becomes `machine.Reach` (§3 below). The credential, its minting and
    its life stand.
- **Relates to**: 26-10-23-417 (the driver keeps no state), 26-11-11-215
  and 26-11-12-461 (a driver's configuration is the embedder's),
  26-11-14-610 (ingress and pool URLs), 26-11-03-247 and 26-10-31-990
  (forwards over vsock), 26-11-14-454 (boxd's closed proxy).

## Context

discobox runs each pool as one Linux machine, the pool's **host** (its pool
agent), and the pool's sandboxes. Today discobox builds the boundary between
them from disco-vm's parts (discobox ADR 26-11-17-311): `Bare`, `Networks`,
`Egress` with `CloseDNS`, a strict ingress-off, and `URLs.Credential`. It
then chooses each sandbox's network, strip and fence itself, per driver.
Every new driver therefore changes discobox too (discobox-ai/discobox#1057,
discobox-ai/discobox#1518). discobox's ADR 26-11-24-077 moves that choice
into disco-vm, and leaves to disco-vm the names, how a pool's engine knows
its host without acting on it, and three questions of fact.

Today, at `963d16f`:

- **A pool is a name and nothing else.** `Config.Pool`
  (`pkg/machine/machine.go:419`) scopes what a driver lists and makes.
  Nothing in `pkg/machine` names a pool's host, says how a sandbox reaches
  it, or reports what a driver can hold.
- **The parts exist, per driver.** boxd strips a machine (`isolated`), places
  it on networks, and fences its egress to `none`
  (`pkg/machine/boxd/boxd.go:241-345`). boxd documents that an isolated
  machine on a network peers with exactly the non-isolated machines on it
  (`docs/drivers/boxd.md`, "A bare machine, and networks"), and was seen
  (2026-10-29) to resolve such a peer's `<machine>.boxd` name and no
  internet name under `none`. archil fences egress with DNS closed, turns
  service ingress off, and answers a port hostname only with a port token
  minted per `Service` call (`pkg/machine/archil/edge.go`). A domain rule
  in an Archil fence has Archil terminate the guest's TLS on 443
  (`edge.go`, `ingressOff`).
- **The local drivers relay over vsock.** hcs, vz and libkrun forward a
  guest port to another instance's agent or service port, of another pool
  where the driver lists `AcrossPools` (`machine.Forward`, ADR
  26-10-31-990). vz and libkrun boot a Linux guest with no network device
  (`EgressNone`).
- **One shape for "where to reach it".** `machine.Endpoint{URL,
  Credential}` (`machine.go`) is only what `Engine.URL` returns
  (`pkg/engine/engine.go:585`) and what `disco-vm url` prints.
- **A pool's engine may be served.** discobox serves the pool's driver to
  the pool agent (`pkg/machine/served`). The serving side's driver is the
  embedder's, made with the embedder's `Config` and its account key.
  Archil issues no narrower key (`Capabilities.Keys`: `ErrCannotIssue`).

## Decision

### 1. Roles: a pool's host is named in its driver's configuration, and every VM of that pool is a member

- **`Config.Host *machine.PoolHost`**, with **`PoolHost{Pool, Name
  string}`**: the pool's host, a VM of another pool of the same driver and
  provider (the provider's scope, where discobox's engine makes it). It is
  the embedder's, as `Config` is (ADR 26-11-12-461). No request of the pool
  sets it, and the served protocol carries it nowhere: the serving side's
  driver has it, the client never names it.
- **A pool with a host is a pool of members.** Every VM its driver makes is
  a member. A member's create names no network, no forward, no fence, and no
  strip: the driver sets them from the host (§4) and refuses a create that
  sets any of `Networks`, `Forwards`, `Egress`, `Bare`, or an ingress URL
  asked on, with `ErrUnsupported`.
- **The pool's engine cannot act on its host.** A driver finds the host only
  by a read-only lookup in the host's pool, for a member's create and for
  `Reach`. `Instance`, `Instances`, and every call that names a VM stay
  scoped to `Config.Pool`, so an engine on the pool (and a served client of
  it) cannot exec on, stop, or destroy the host. The host's own engine is
  the provider's, as today.
- **A host is any Linux VM of the host pool.** Nothing marks it at its
  create, so an existing machine is adopted by being named: discobox's boxd
  pool machine (the provider's scope, named after the pool) becomes the
  host without being remade. A member create refuses a host that is not
  Linux, not found (`ErrNotFound`), or, on boxd, bare (§4).
- **`machine.New` refuses `Config.Host`** on a driver that holds no
  member (`Capabilities.Members` empty), with `ErrUnsupported`, and a host
  in the pool's own scope. So a pool on such a driver fails when it is
  opened, not at its first create.

### 2. The capability: which member OSes a driver holds, and whether its host holds the account

- **`Capabilities.Members []OS`**: the guest OSes a driver holds the
  boundary for, as a member (§4). Empty is none. A member create of an OS
  not listed is refused, `ErrUnsupported`, before anything is made.
- **`Capabilities.HostAccount bool`**: a host of the driver holds an in-VM
  credential of the account (discobox's `MachineToken`). boxd: yes, the
  host is not isolated, so it carries boxd's in-VM CLI and its token.
  archil: no, nothing of the account is in a sandbox.
- The served client reports both as the serving driver's, since they are
  facts of the provider, not requests (as `BareAlways` is reported).

### 3. The reach: `machine.Reach`, one shape for every "where to reach it"

`machine.Endpoint` becomes **`machine.Reach`**:

```go
type Reach struct {
	URL        string      // a TCP URL: http(s)://HOST:PORT; empty with Port
	Port       uint32      // a guest vsock port (guest.DialHost); 0 with URL
	Address    string      // the IP to dial for URL's host, where the dialer has no DNS
	Credential *Credential // what the far side checks, where it checks one
	TLSTerminated bool     // something on the path terminates TLS
}
```

- **`Driver.Reach(ctx, member Instance) (Reach, error)`**, required of every
  driver: how a member reaches its host. It is a lookup of an existing
  member, read from the provider and from the host, never kept. It mints
  the credential where the host's front checks one, as `Service` does, so
  only a caller that means to hand it to the member calls it; it changes
  nothing else, and revokes what it minted where it fails after the mint. A driver that
  holds no member, and a VM of a pool with no host, are `ErrUnsupported`.
- **`Engine.Reach(ctx, inst)`** is `Driver.Reach`. A member's create is
  followed by it: the embedder hands the reach to the member's guest.
- **`Engine.URL` returns a `Reach`**: how the host's engine reaches each
  member's service (`URL`, `Credential`, `TLSTerminated`), and how the
  host's maker reaches the host, by the same call on the provider's engine.
  A member with no URL is reached by `Engine.Dial`.
- **`OpReach`** in the served protocol is `Driver.Reach`. As with
  `OpService`, the allow-list that grants it decides who gets a credential.

### 4. How each driver holds the boundary

The guarantee, held outside the member's guest: a member holds nothing of
the account; it reaches its host and nothing else, DNS included; only its
host reaches it; it reaches no other member and no machine of another pool;
the host is reached only by its members and its maker.

- **boxd** (`Members: [linux]`, `HostAccount: true`):
  - The pool's network is `dvm-<pool>--host`, named for the member pool.
    A member is created isolated (`Bare`), on that network alone, fenced
    to `none`, with its default proxy closed (port 0, ADR 26-11-14-454):
    no ingress URL, its pool URL its `.boxd` name.
  - Once the create's refusals are behind it, and before the member is
    made, the host is put on the pool's network, beside its own networks
    (`SetVmNetworks`, the full set), where it is not on it already, and the
    set is read back, failing the create unless every network written is
    there. boxd has no compare-and-set, so a network the host's maker sets
    between that read and write is lost: the maker changes a host's
    networks while none of its members is being made. A host on boxd's
    default network leaves it, since naming any network opts a machine out
    of it. That is the one change a member's create makes to its host.
  - An isolated machine peers only with non-isolated machines on its
    networks, and the only non-isolated machine named onto the pool's
    network is its host. So members do not reach each other, and nothing
    else on the network is a peer. A bare host would peer with no member,
    so it is refused.
  - `Reach`: `http://<host machine>.boxd:7302`, the host's pool URL. No
    address (boxd's resolver answers the host's name), no credential, no
    TLS. A VM of the pool the boundary does not hold, not bare on the
    pool's network alone and fenced to none (one made before the pool had
    its host), is refused.
- **archil** (`Members: [linux]`, `HostAccount: false`):
  - A member is fenced to the host's port hostname alone, with DNS closed
    (the resolvers denied), service ingress off, no port exposed, and its
    ingress URL off. Archil gives an unexposed port's hostname only with a
    minted token, so the create, once its refusals are behind it, mints one
    for the host's 7302 for a minute, reads the hostname, and revokes it at
    once, failing if the revoke does. It is the one token the driver mints
    outside `Service`, and no one holds it.
  - A member has no data volume: Archil allows its own mount hosts to a
    sandbox with a mount, which the member would reach beside its host. A
    driver with a host lists no volume, however it is configured.
  - A host upgraded or made again is a new sandbox at a new hostname,
    which its members' fences do not name. `Reach` stays a read: it
    refuses such a member (`ErrUnsupported`, revoking the token it
    minted), and the embedder makes the member again. It refuses, before
    minting, a VM with its ingress URL on or a data volume, which its fence
    is read without (one made before the pool had its host).
  - `Reach`: the host's `Service`: `https://<hostname>`, a port token for
    the host's 7302 minted for the member with the driver's token life,
    `TLSTerminated` (Archil terminates the front and the guest's TLS by
    name), and `Address`, the hostname's address as the driver resolves
    it with the process's own resolver (a lookup is no connection to the
    provider's service, which is all `Config.Dial` is given), since the
    member has no resolver. The member reaches the host by
    name; Archil connects by name whatever address the guest dials.
  - The host is reached only with a port token: its maker's, from
    `Service`, and its members', from `Reach`. A member's own service URL
    answers only a token minted for its caller (ADR 26-11-17-311).
- **vz, libkrun, hcs** hold no pool here (`Members` empty). The way they
  would, a Linux host VM, members with no network device, and a vsock
  forward to the host set by the driver at the member's create, is
  deferred (below).
- **docker** and **fake** hold no pool: a container's network and a fake
  guest's host process are not a boundary.

### 5. The answers to the questions left to disco-vm

- **Names**: `Config.Host`/`PoolHost`, `Capabilities.Members` and
  `HostAccount`, `Reach`, `Driver.Reach`, `Engine.Reach`, `OpReach`.
- **How the pool's engine knows its host without acting on it**: through
  its driver's configuration, set by the embedder, used by the driver for
  a read-only lookup and never exposed as an instance of the pool (§1).
- **Whether archil's pool key can mint the host-listener token at a
  member's create**: there is no pool key on archil. The pool's driver is
  the embedder's, served, holding the account key, which mints it. A
  narrower key would need Archil to issue one; it issues none.
- **Whether boxd's pool-network resolver answers names beyond the pool**:
  not assumed either way. A member's reach is its host's `.boxd` name, and
  the conformance case (§6) resolves names from inside a member and fails
  on any but the host's. Seen 2026-10-29: a peer's name and no internet
  name; whether a machine of the same owner on another network resolves is
  for the live run to show.
- **Whether hcs and libkrun can relay a vsock forward across pools**: the
  local driver already splices a peer forward across pools
  (`AcrossPools`). Whether a member with no network device holds the rest
  of the guarantee on hcs and libkrun is not proven, so neither reports
  `Members` yet (Deferred).

### 6. Conformance proves it from inside a member

`machinetest` gains a **pool** case, given a host: the suite creates a Linux
host with the driver under test (the provider's scope), and a members'
driver from `machinetest.Config.Members`, which the driver's test makes
with `Config.Host` set to it. On a driver that lists `Members`, from inside
one of two running members:

- no name resolves but the reach's host: `getent hosts` of a public name
  and of the other member's name fail; a DNS query over UDP, and a TCP
  connection to 53, are answered by neither 8.8.8.8 nor 1.1.1.1, nor,
  where the reach gives an address so the member needs no resolver, by
  any resolver its `/etc/resolv.conf` names;
- every address but the host's is closed: an HTTP(S) request to 1.1.1.1,
  to example.com, and to the provider's API
  (`machinetest.Config.ProviderAPI`) is answered by nothing, and the host
  answers at its reach;
- the other member, serving on its service port, does not answer at its
  pool URL even with its own credential;
- the member's own service URLs (`Service`) refuse a caller with no
  credential, or give none.

On a driver that lists none, a members' driver is refused by `machine.New`.
The fakes cannot hold the boundary (their guests run on the test host), so
the case runs against boxd and Archil themselves; the fakes prove what each
driver asks its provider for.

### 7. Left to implementation, not decided here

- Whether a boxd host already on other networks (discobox's pool network
  today) leaves them once its members are remade on the pool's network:
  discobox's to do, by recreating its sandboxes; the driver adds the
  network and removes none.
- The flag that names a host on the command line, and its form.

## Alternatives rejected

- **A host role at the host's create** (`InstanceSpec.Host`). An existing
  boxd pool machine would have to be remade to carry it, and the issue
  asks it be adopted. Nothing the driver does to a host depends on how it
  was made: boxd adds a network to it at a member's create, and archil
  only mints for it.
- **The engine carries the host** (`Engine.Host`, beside `Forwards` and
  `From`), passed per create in the spec. `Reach` of an existing member
  would then need the host again, and neither boxd nor Archil keeps which
  host a member was made for. The driver needs it on every call, so its
  configuration holds it.
- **The host found by convention** (named after the pool, in a pool the
  driver is told). It hides a choice of discobox's in every driver, and a
  second embedder would inherit discobox's naming.
- **One shared network for a boxd pool with members not isolated.** Members
  would peer with each other. boxd's rule that isolated machines peer only
  with non-isolated ones is what keeps members apart on one network.
- **A network per member on boxd.** It holds the same boundary, but puts
  the host on as many networks as the pool has members, and changes the
  host at every create and destroy, where one network changes it once.
- **The member's reach in `Instance`**, read with every lookup. Archil's
  reach carries a token minted per call, so every listing would mint one per
  member.
- **A separate type for the member's reach beside `Endpoint`.** The issue
  asks the host's engine get each member's reach in the same shape; two
  types would differ only in fields one of them leaves empty.
- **Claiming `Members` on vz, libkrun and hcs now.** Their forwards exist,
  but the guarantee is proven from inside a member, on each hypervisor,
  which this change does not do. A claim without a run in a real guest is
  what CLAUDE.md forbids.

## Consequences

- discobox chooses no network, strip, or fence per driver: it names the
  host in the pool's driver configuration, creates members, and hands each
  `Engine.Reach` to its member. A new driver changes disco-vm alone.
- `machine.Endpoint` is gone, with no alias; discobox's callers of
  `Engine.URL` read `Reach`, at the pin bump that takes this.
- Every driver gains `Reach`. The served protocol gains `OpReach`, and a
  client and server of different builds are refused by `Disco-Vm-Version`,
  as before.
- A boxd host is changed at its first member's create: the pool's network
  is added, so its maker sees a network it did not set, and a host that
  was on boxd's default network leaves it, with every peer it had there.
  An embedder that adopts a host relying on the default network moves
  what it needs onto networks first.
- An archil member has no data volume, and a member whose host was made
  again reaches it no more: its `Reach` is refused, and the embedder makes
  it again.

## Deferred

- **vz, libkrun and hcs holding a pool**: a Linux host VM on the same root,
  each member made with no network device (`EgressNone`) and one forward,
  set by the driver at create, from a guest port to the host's service
  port across pools (`AcrossPools`), with `Reach.Port` the guest port.
  Revisit when one of them runs the pool case of §6 green in a real guest;
  that driver then lists `Members` in its own change.
