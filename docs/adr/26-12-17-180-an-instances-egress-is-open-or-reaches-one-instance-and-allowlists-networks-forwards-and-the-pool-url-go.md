# 26-12-17-180 — An instance's egress is open or reaches one instance, and allowlists, networks, forwards, and the pool URL go

- **Status**: Proposed (would supersede, since each has shipped:
  26-12-08-374 whole; 26-10-29-129 §2, the egress allowlist, and its
  Deferred `SetEgress`; 26-11-14-610 §1's pool scope, §2's pool column,
  §4, and §6's pool scope; 26-11-17-311 §1's `Networks`, §2, and §5's
  close-dns case; 26-10-31-990 §4's guest-to-host and guest-to-peer
  forwards, and §5's `Egress{}` as the fence that names no network
  device; and 26-11-03-247 §2 and §3's forwards)
- **Date**: 2026-12-17

## Context

discobox runs two kinds of instance (#373):

- **A pool machine** is open, for egress and for ingress.
- **A box** reaches its one pool machine and nothing else.

disco-vm's seam carries much more than that. At `9f87be7`:

- **An allowlist fence.** `InstanceSpec.Egress` is a `*Egress{Allow,
  CloseDNS}` of hosts, wildcards, IPv4 addresses, and ranges
  (`pkg/machine/machine.go:714`). `Capabilities.Egress` lists the fences a
  driver holds (`EgressNone`, `EgressAllow`, `EgressCloseDNS`, `:226`,
  `:381`), and `Capabilities.Fences` checks a spec against them (`:407`).
  boxd lists none and allow, archil lists all three, daytona lists none and
  allow, vz and libkrun list none, and hcs, fake, and docker list nothing
  (`boxd/boxd.go:135`, `archil/archil.go:94`, `daytona/daytona.go:101`,
  `vz/driver_darwin.go:79`, `libkrun/driver.go:84`).
- **An in-place fence update.** `Driver.SetEgress` (`machine.go:969`)
  rewrites a running instance's fence on boxd, archil, and daytona, and is
  `ErrUnsupported` elsewhere (`local/driver.go:985`,
  `docker/docker.go:1002`). The served driver carries it as `OpSetEgress`
  on `PUT /v1/vms/{name}/egress` (`served/server.go:72`). ADR 26-12-08-374
  added it for discobox-ai/discobox#2173: a box fenced to its pool
  machine's edge host is stranded when the pool machine is replaced and its
  host changes.
- **Provider networks.** `InstanceSpec.Networks`, `Instance.Networks`, and
  `Capabilities.Networks` (`machine.go:689`, `:753`, `:220`) place a boxd
  machine on the caller's networks, with `SetVmNetworks` after a restore
  (`boxd/boxd.go:337`). Machines on one boxd network reach each other on
  every port (`boxd/DESIGN.md:117`), so two boxes on a pool's network reach
  each other as well as their pool machine.
- **Forwards.** `Forward` (`machine.go:633`) splices a guest's vsock port
  into a host socket, or into another instance's agent or service port.
  `Engine.Forwards` is the embedder's, served on every VM the engine makes
  (`pkg/engine/engine.go:49`). The local shim looks the peer up by pool and
  name on every connection, and closes the connection when the peer does
  not answer (`local/shim.go:496`). archil, daytona, docker, and the served
  driver refuse forwards (`archil/archil.go:220`, `daytona/daytona.go:184`,
  `docker/docker.go:424`, `served/server.go:224`).
- **A pool URL.** `URLPool` and `Service.PoolURL` (`machine.go:283`,
  `:841`) say where an instance's peers reach its service: boxd's
  `http://<machine>.boxd:7302` on networks, else its ingress URL; archil's
  and daytona's ingress hostname; docker's container address; and on vz,
  libkrun, and hcs the owner-only socket on the host, which no guest
  reaches.
- **Across pools.** `Capabilities.AcrossPools` (`machine.go:183`) lets a
  `Forward.Pool` or an `InstanceSpec.From` name another pool. vz, libkrun,
  hcs, and fake list it. `engine.checkPool` (`engine.go:233`) and
  `local.acrossPools` (`local/driver.go:269`) refuse it otherwise, and
  refuse it to a caller holding a key the driver issued.

How each driver could hold "reach one instance" today:

- **vz and libkrun** boot a fenced guest with no network device
  (`vz/machine_darwin.go:133`, `libkrun/boot.go:134`). Its only way out is
  the vsock its shim relays, so a peer forward is the whole fence.
- **archil** writes the fence into the sandbox's network policy, deny by
  default (`archil/edge.go:69`). A box reaches its pool machine today at
  the machine's port-token hostname, the one name Archil gives a sandbox
  (`archil/edge.go:325`), with DNS closed by denying the two resolvers the
  guest names (`archil/edge.go:22`).
- **daytona** writes `block_all` with `allow_domains` and `allow_cidrs`
  (`daytona/edge.go:27`). Its service URL is a signed preview URL whose
  token is in the hostname, new on every `Service` call and good for an
  hour (ADR 26-12-10-803). A fence that names that host stops matching
  within the hour.
- **boxd** fences with its allowlist, `["none"]` for nothing
  (`boxd/boxd.go:476`). It still admits the hosts of the org's host-bound
  secrets, which is why `Check` refuses a key while such a secret reaches
  its machines (`boxd/boxd.go:143`, ADR 26-11-15-274).
- **docker** fences nothing (`docker/docker.go:436`).

What discobox uses, as this repository records it. This box cannot read
discobox's source, so each item is from vm's own documents:

- ADR 26-12-07-520 found that discobox, at its pin `7fddeeda143a`, called
  no forward.
- `pkg/engine/DESIGN.md` names discobox's one forward, from a box to its
  pool machine's service port with a `Forward.Pool` naming the provider's
  scope, and discobox's darwin base VM, a committed VM in a scope of its
  own that `Engine.From` names. That is the held-driver path.
- `SetEgress` exists for discobox-ai/discobox#2173 (ADR 26-12-08-374).
- ADR 26-10-29-129 records discobox's pool machine and boxes on one boxd
  network.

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

- **What it reaches** is the target's service, `guest.ServicePort`, and
  nothing else of the network: no other instance, no host, no resolver, no
  internet. A driver may let the guest reach more ports of the target, as
  boxd's direct path would. Only the service port is promised.
- **The driver resolves the target by name**, with `Driver.Instance` or
  its own pool-scoped lookup, at Create and at every Start. A local
  driver's shim also resolves it on every connection, as it does today.
- **A missing target refuses the Create** with `ErrNotFound`, and makes
  nothing. A target that is missing or down later fails closed: the guest
  reaches nothing until the target answers again.
- **The fence is held outside the guest**, where its root cannot loosen
  it, from before Create returns, across stop and start. It is the spec's,
  never a committed VM's. A VM created from a committed one gets the fence
  its own spec asks for, or none.
- **`Instance.Egress`** reports the target as the driver reads it back. It
  is nil for an open instance.
- **Only the embedder names another pool.** `EgressTo.Pool` other than the
  driver's own is set by the program that embeds the engine, never by a
  pool's own request. A driver called with a key it issued refuses it with
  `ErrUnauthorized`, since that key is one pool's (`local.acrossPools`'s
  rule today, narrowed to this one field). Whether a driver resolves
  another pool at all is the driver's. The seam makes no promise and has no
  capability for it. A driver that cannot returns `ErrNotFound` or
  `ErrUnsupported`.

### 2. The guest learns where its target is from the fenced instance's `Service`

The pool URL goes (§4), and a box still needs a URL to dial. That URL
depends on the box, not on the target: an edge rule on archil, a relay on
the host on vz and libkrun. The spec still takes no address, as #373
asks. The driver gives one back.

- **`Service.Target *Endpoint`**, on the fenced instance's `Service`: the
  URL the instance's guest dials to reach its target's service, with the
  credential that reaches it, minted for this call as `Service` mints its
  own (ADR 26-11-17-311 §4). It is nil on an open instance.
- **On a remote driver** it is the target's own edge URL as the fence
  names it: on archil, the target's port-token hostname and a token.
- **On a local driver** it is the relay the shim serves to the guest over
  vsock, on `guest.ServicePort`. The URL's form, and how a guest program
  dials it, are left to implementation (§8).
- **`Engine.URL`** keeps the ingress scope alone. The engine accessor
  that gives a fenced instance's target is left to implementation.

### 3. A driver reports whether it holds the fence, with one bit

`Capabilities.Egress []EgressFence` and `Capabilities.Fences` go.
`Capabilities.EgressTo bool` says the driver holds §1 for a target in its
own pool. A driver without it refuses a set `Egress` with
`ErrUnsupported`, and the engine refuses it first, as it refuses other
capabilities. discobox reads it once, when it resolves a provider, as ADR
26-12-07-520 §3 has it read every pool requirement.

| driver | `EgressTo` | how it holds it |
|---|---|---|
| vz, libkrun | yes | no network device, and a shim relay to the target's service |
| archil | yes | a deny-by-default policy that allows the target's port-token hostname, with both resolvers denied |
| boxd | yes, once proven | the allowlist names the target's ingress host alone (§7) |
| daytona | no, until a stable name is proven | see §7 |
| hcs, docker | no | no fence is held today |
| fake | left to implementation | a relay it can prove in `machinetest` (§8) |

### 4. These go

- `Egress.Allow`, `Egress.CloseDNS`, `EgressFence` and its constants,
  `Capabilities.Egress`, and `Capabilities.Fences`.
- `Driver.SetEgress`, `OpSetEgress` and `PUT /v1/vms/{name}/egress`, and
  each driver's implementation.
- `Forward`, in both forms, `InstanceSpec.Forwards`, `Instance.Forwards`,
  `Engine.Forwards`, `engine.checkForwards`, and the forward half of
  `Capabilities.Ports` (or `LocalCapabilities.Ports`, if ADR 26-12-07-520
  lands first). `Machine.Dial` and the service port stay.
- `InstanceSpec.Networks`, `Instance.Networks`, `Capabilities.Networks`,
  the CLI's `--network`, boxd's `SetVmNetworks` call, and boxd's refusal of
  networks on a restore that is not bare.
- `URLPool`, `Service.PoolURL`, `URLCapabilities.Pool`, `URLRequests.Pool`,
  and the `pool` scope of `disco-vm url --scope` and `create --url`. The
  ingress scope, its requests, and `Service.Credential` stay.
- `Capabilities.AcrossPools`, `engine.checkPool`, `Instance.FromPool`, and
  the pool on `InstanceSpec.From` and `Engine.From`. A `From` names a
  committed VM of the driver's own pool. `local.acrossPools` keeps only the
  issued-key rule of §1.
- The CLI's `--egress` list syntax and `--close-dns`. `create` takes
  `--egress-to [POOL/]INSTANCE` instead. The flag's name is left to
  implementation.

### 5. These stay

- `Machine.Dial` of the agent and service ports, and ingress on or off.
- vz's and libkrun's guest with no network device, now as the mechanism of
  §1 and not as a fence of its own.
- **boxd's `Check` that refuses a key while a host-bound secret reaches
  its machines.** The issue lists it for removal as a feature of host
  allowlists. It guards against something else: boxd admits a host-bound
  secret's hosts past any allowlist, `["none"]` included
  (`boxd/DESIGN.md:213`). A box fenced to one instance would still reach
  those hosts, so the check stays while boxd holds §1 with its allowlist.
- `Bare`, which #374 decides.

### 6. The target is tracked by name alone

A fence names its target by pool and name, never by provider ID. Every
Start resolves the name again, and the driver rewrites the edge rule when
the target's host changed. So a pool machine replaced under the same name
is the target of its boxes from their next start, which is what
discobox-ai/discobox#2173 needed `SetEgress` for. A box running while its
target is replaced reaches nothing until it is started again. That is the
fail-closed rule of §1, not a new state.

A name in a pool is the embedder's to give. Only the embedder creates in a
pool whose instances other pools' boxes are fenced to, so a recreated name
is the embedder's own replacement.

The guest never runs with a fence wider than one target. Where a provider
writes a policy only on a running machine (archil), the guest runs under
the old target's rule until the new one is written. The old rule reaches
one host, or nothing.

### 7. Each remote driver holds it at its edge, or reports that it cannot

- **archil** keeps today's mechanism, narrowed to one host: allow the
  target's port-token hostname, deny both resolvers, deny by default.
  Archil gives that hostname only with a minted token
  (ADR 26-11-17-311), so finding it at Start mints a token. Whether the
  driver revokes that token at once, or keeps it as `Service.Target`'s
  credential, is left to implementation. #238 still applies: whether the
  mount hosts Archil adds let a fenced guest reach another account.
- **boxd** names the target's ingress host in the allowlist, which needs
  the target's ingress on. A pool machine asks for ingress on strictly
  already (ADR 26-11-17-311 §3). A network of the box and its target alone
  would also hold §1, with a direct path, at the cost of a network for each
  box and a `SetVmNetworks` call on the target for each one. The
  implementation picks the allowlist unless a run on boxd shows a fenced
  machine cannot reach another machine's ingress host. Either way, the
  run must show that the box reaches no other box.
- **daytona** reports no `EgressTo` until it has a host that does not
  change for the life of the target. Daytona's unsigned preview host,
  `{port}-{sandbox}.{domain}`, with its token in a header, is the
  candidate. That would make `Service.Target` on daytona the unsigned host
  and a header token, while the ingress URL stays signed. Until it is
  proven, daytona cannot host boxes. If ADR 26-12-07-520 lands, its
  `CarriesPool` requires `EgressTo`, and so refuses daytona.

### 8. Left to implementation, not decided here

- The URL form of a local driver's `Service.Target`, and how a guest
  program dials it.
- Whether fake holds `EgressTo`. Its guests are host processes on the
  host's loopback, so it cannot keep one from the network. A relay that
  `machinetest` can see is enough to keep the engine, `machinetest`, and
  `internal/e2e` green on every OS, as ADR 26-12-10-512 §3 scoped fake's
  credentialed mode.
- The accessor for `Service.Target` on the engine, and the CLI flag's
  name.
- Whether delivery is one PR or two. Two would first remove what nothing
  replaces (`SetEgress`, forwards to a host socket, `Networks`, the pool
  URL, and `AcrossPools`), then replace `Allow` with `EgressTo` in every
  driver, the CLI, and the served protocol. `Allow` cannot go before
  `EgressTo` exists, because boxes are fenced with it today.

### 9. Conformance and the proof table

- `machinetest` drops a-fenced-instance's allowlist cases, close-dns,
  a-peer-forward, and across-pools, and gains
  **egress-to**, run on every driver that reports `EgressTo`:
  - an instance fenced to a target reaches the target's service at
    `Service.Target`;
  - it reaches no other instance of the pool, no host on the internet by
    address or by name, and no resolver;
  - a Create fenced to a missing target is refused and makes nothing;
  - a target stopped fails closed, and a target destroyed and made again
    under its name is reached after the fenced instance's next start.
- `DESIGN.md`'s proof table loses its rows for the allowlist, close-dns,
  `SetEgress`, forwards, networks, the pool URL, and across-pools, and
  gains one row: a fenced instance reaches its target and nothing else,
  proven per driver on the provider itself.

## Alternatives rejected

- **Keep the allowlist and add a target beside it.** discobox needs only
  the target. Each allowlist feature has its own driver work, proof rows,
  and pitfalls: archil's TLS termination for domain rules, its resolvers,
  boxd's open DNS, daytona's 128-entry cap. The owner's rule is that
  disco-vm carries what discobox needs (ADR 26-12-07-520).
- **No capability, only a refusal at Create.** The issue proposes removing
  `Capabilities.Egress` with nothing in its place. discobox decides from
  what disco-vm reports and never from a driver's name (discobox ADR
  26-11-16-619), and a provider that cannot fence must be refused when it
  is resolved, not at the first box. One bit says that. A capability for
  another pool stays out, as the issue proposes, because that one is the
  embedder's and no pool's request can depend on it.
- **Track the target by name and provider ID.** A pool machine replaced
  under its name would strand its boxes, as discobox-ai/discobox#2173
  found, and `SetEgress` would have to stay to rebind them. Only the
  embedder names a target, so the name is not a way in for anyone else.
- **Keep `SetEgress` to rebind a running box.** Re-resolving at Start
  covers #2173 with no operation that rewrites a running guest's fence. A
  rebind while the box runs is deferred until a caller needs it.
- **A fence that names nothing, beside one that names an instance.** No
  discobox instance reaches nothing. vz and libkrun still boot a fenced
  guest with no network device, as the mechanism of §1. A fence of its own
  is deferred.
- **The box dials the target's ingress URL, with no `Service.Target`.**
  That holds on boxd and archil, where the fence names the ingress host. On
  vz and libkrun the ingress URL is a socket on the host, which no guest
  reaches. On daytona the ingress URL is signed and changes hourly. The
  embedder would have to branch by driver.
- **Keep `Networks` on boxd for a direct path.** A shared network lets
  boxes reach each other on every port (`boxd/DESIGN.md:117`), which §1
  forbids. A network for each box holds §1, and §7 keeps it as boxd's
  second choice, behind the seam, where no caller names a network.
- **Remove boxd's host-bound-secret `Check` with the allowlist.** boxd
  admits those secrets' hosts past every allowlist, so a box fenced to one
  instance would reach them (§5).
- **Keep the pool on `From`, with no promise, as `EgressTo.Pool` has.**
  The issue removes it. `From` names a disk to copy, and the darwin base
  in a scope of its own can be committed in the pool that uses it. If
  discobox cannot do that, this ADR is amended before it is accepted.

## Consequences

- A breaking change to `machine.InstanceSpec`, `machine.Instance`,
  `machine.Capabilities`, `machine.Service`, `machine.Driver`,
  `engine.Engine`, the served wire format, and the CLI's flags. A client
  and server of different builds are refused by `Disco-Vm-Version`, so the
  wire needs no compatibility.
- Every driver, fake, `machinetest`, `internal/e2e`, the served protocol,
  the CLI, and the `DESIGN.md` and `REVIEW.md` files that name the removed
  fields change together, with `docs/drivers/*.md`.
- **Machines that exist keep what the provider holds.** A boxd or daytona
  machine created with an allowlist, or an archil sandbox with a policy,
  keeps it, and disco-vm no longer reads or changes it. Such a machine
  reads back as open (nil `Egress`) unless the driver recognizes the
  policy as one target's. Whether a driver recognizes today's
  one-host fences as a target is left to implementation. A box re-created
  under the new fence is the migration.
- **discobox moves in step** when it moves its pin. It replaces each box's
  `Allow` of its pool machine's host with `EgressTo`, drops `Networks` and
  any `SetEgress` call, reads `Service.Target` where it read the pool
  machine's pool URL, replaces its held-driver forward with `EgressTo`
  naming the provider's scope, and stops naming another pool in
  `Engine.From`. Which of these discobox still does at its current pin is
  for its maintainers to confirm.
- daytona cannot host boxes until §7's stable host is proven.
- #339, #340, #342, #344, and #348, which test `SetEgress`, the allowlist,
  and close-dns, become obsolete where they test what §4 removes.
- #374 can make every boxd machine bare once `Networks` is gone.
- ADR 26-12-07-520 is Proposed. If it lands, its `LocalCapabilities` has
  no `AcrossPools` and no forward half of `Ports`, and its `Capabilities`
  has `EgressTo` in place of `Networks` and `Egress`.

## Deferred

- **Rebinding a running instance's target.** Revisit when a caller cannot
  wait for the fenced instance's next start after its target is replaced.
- **An instance that reaches nothing.** Revisit when a caller needs one.
  vz and libkrun already boot such a guest, so the fence would be a new
  `EgressTo` with no target, not new driver work there.
- **A promise that a driver resolves another pool.** Revisit when an
  embedder must know before it creates, rather than learning from
  `ErrNotFound` or `ErrUnsupported`.
