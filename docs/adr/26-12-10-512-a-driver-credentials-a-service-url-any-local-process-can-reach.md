# 26-12-10-512 — A driver credentials a service URL any local process can reach, and the guest is given nothing to check

- **Status**: Proposed (would supersede in part, since they have shipped:
  [26-10-23-417](26-10-23-417-the-engine-is-stateless-and-a-driver-keeps-its-state-in-its-provider.md)'s
  "boxd and docker keep no file on the host," for docker's service URL
  alone, a local daemon's host only (§2); and
  [26-11-14-610](26-11-14-610-a-services-urls-are-named-by-who-reaches-them-ingress-and-pool-and-a-caller-asks-for-the-one-it-means.md)
  §2's docker row and §4's pool-network promise for docker, both for a
  local daemon (§2) — a remote daemon's row becomes `URLNever` for both
  scopes, where only ingress was before;
  its docker pool URL is superseded before it lands, since docker gives none, by
  [26-12-17-180](26-12-17-180-an-instances-egress-is-open-or-reaches-one-instance-and-allowlists-networks-and-forwards-leave-the-seam.md))
- **Date**: 2026-12-10
- **Issue**: #45
- **Relates to**: [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
  (the credential shape this ADR extends), [26-12-04-945](26-12-04-945-a-credential-with-no-header-is-a-token-in-the-url-itself.md)
  and [26-12-10-803](26-12-10-803-daytonas-service-urls-are-signed-preview-urls-that-last-an-hour.md)
  (a credential with no header, and daytona's own signed one),
  [26-12-08-286](26-12-08-286-revoke-listener-credentials-by-handle.md)
  (revoking one credential by handle), 0005 (every instance has one HTTP
  URL).

## Context

`pkg/engine/DESIGN.md` says, of a driver with no `URLCapabilities.Credential`:
"no URL takes a credential, so the service authenticates its callers." That
is the contract for every driver but archil and daytona (311, 945, 803). Compared with the rest of
a running instance's surface — the shim's control API is an owner-only
socket needing a bearer token (26-10-31-990 §4) — the service URL is the one
way in that any unprivileged local process can use.

Reproduced at `dc22eaf`, on docker, against a real daemon (a static build,
`DISCO_VM_DRIVER=docker DISCO_VM_BASE=debian:sid`, a guest service playing
on port 7302, every request made as a different uid than the one that ran
`create`/`start`): both the ingress URL (`http://127.0.0.1:<port>`, the
daemon's publish) and the pool URL (`http://172.17.0.2:7302`, the
container's bridge address) answer any local process, with or without a
`Host` header naming another domain — the DNS-rebinding case. Today, per
driver:

| Driver | State | Source |
|---|---|---|
| vz, libkrun, hcs | **Closed.** Both URLs are an owner-only `service.sock` (`0o600`) or named pipe. The loopback port was removed by 26-11-14-610 §6. | `pkg/machine/local/shim.go:174`, `servicesock_other.go`, `servicesock_windows.go` |
| docker | **Open.** `vmConfig` publishes `servicePortKey` on `127.0.0.1` at every start (`pkg/machine/docker/docker.go:524-527`); `Service` (`:898`) reads the published port (`:913`) and the container's bridge address (`:927-928`). Neither checks anything. | `pkg/machine/docker/docker.go` |
| fake | **Open, test-only.** `listenService` binds `127.0.0.1:0` because a fake guest is a host process sharing the host's loopback. | `pkg/machine/local/shim.go:listenService` |
| boxd | **Open by design**, and out of this issue's threat model (below). | `pkg/machine/boxd/service.go` |
| archil, daytona | **Credentialed.** `Service` mints a per-call token (`URLCapabilities.Credential`), checked at the provider's edge, outside the guest (archil: 311, 945; daytona: 803's signed URL). | `pkg/machine/archil/edge.go`, `pkg/machine/daytona/edge.go` |

**Why boxd is out of scope.** The threat this issue names is a second local
process on the machine running disco-vm — another uid, another container,
a browser tab — reaching a guest through a URL the owner never chose to
publish beyond that machine. boxd's machine is never on the embedding
host: its ingress URL is an internet HTTPS domain and its pool URL is
reached only from other boxd machines on the account's network
(`docs/drivers/boxd.md`, "The ingress URL"). Who may reach either is
already boxd's and 610/454's question, not this one's. Nothing here
changes boxd.

**Why the held drivers need no change.** 610 §6 already made both their
URLs an owner-only socket; nothing but the owner's processes can open it.

**What is actually open, and why it differs by driver:**

- **docker's ingress URL** is a TCP port the Docker daemon publishes on the
  host's loopback — a path the daemon owns, not disco-vm. The driver has no
  shim: "the daemon owns everything... there is no shim" (`pkg/machine/docker/DESIGN.md`).
  disco-vm's only route into a running container today is a `docker exec`
  relay (`dialExec`, used by `dialAgent` for the agent's socket): a
  short-lived process per connection, not a listener. The agent at
  `agentPath` is copied into the image once, at readying (`putArchive`,
  `docker.go:270`), and baked in by the `docker commit` that follows; it is
  not a daemon-managed mount. But the container's root is the guest's own,
  writable end to end (ADR 0002, 26-10-23-410), so the guest's root can
  overwrite that file after boot, same as any other — confirmed against a
  real daemon (replacing the binary at that path and restarting the VM runs
  the replacement as PID 1). Nothing in the guest can be trusted to check a
  secret disco-vm handed it, which is why this is the provider's edge to
  hold, not the guest's.
- **docker's pool URL** (the container's bridge address) is not only a
  peer container's path in. Docker's bridge interface sits in the host's
  own root network namespace, so any process on the host routes to it
  directly — the reproduction above shows exactly this: its second
  request, to the pool URL, was a plain `curl` as `nobody`, no container
  involved. It is open to the same "any local process" threat as the
  ingress URL, not a boundary Docker keeps on disco-vm's behalf.
- **fake** exists only for tests to run on every OS without a real
  hypervisor; it shares the host's loopback because a fake guest is a
  process, not a VM. 311 §7 left open whether it gains a credentialed mode
  so the new capability is exercised on every OS; this issue answers that.

## Decision

### 1. Responsibility: the driver's edge, not the guest's

Extending 311's precedent rather than reversing it: a URL is credentialed
wherever the driver's URL is open to a local process other than the owner,
and the provider (or the driver's own process) checks it outside the
guest. The guest is never asked to check anything of disco-vm's. Nothing in
`guest.ListenService` or `guest.ServiceFile` changes: a guest program still
sees one listen address and knows nothing of a credential, as every driver
but archil and daytona already works today.

Rejected: giving the guest a secret beside its `ServiceFile` and having
`guest.ListenService` enforce it. It would require every service author,
in every guest language, to adopt a check disco-vm invented, for a
guarantee the driver's edge can already hold for docker, and cannot hold
for a plain TCP guest listener on any driver, including the three that are
already closed this way.

### 2. docker closes the raw paths, and checks a credential on both

`Capabilities.URLs` gains `Credential: true`. `Ingress` and `Pool` both
become the one conditional `d.remote` already gives `Ingress` alone today
(`docker.go:180-183`): `URLAlways` for a local daemon this process reaches
at a plain address, `URLNever` otherwise — a remote daemon, or the one
`NewWithDaemon` case below that gives neither URL.

- **The guest listens on its own loopback, not the bridge — for a
  container made after this ships.** `Listen` is called at every `Start`
  or `Boot`, not only at `Create` (`Engine.announceService`,
  `engine.go:641-648`), so it needs the same way `Service` has of telling
  a container apart by age, not a one-time switch: it inspects the one
  fact that survives from `Create` — whether the daemon still shows
  `servicePortKey` published (`NetworkSettings.Ports`, read the way
  `Service` already reads it, `docker.go:913`). Published: this
  container predates credentialed URLs, and `Listen` reports
  `tcp:0.0.0.0:7302` exactly as it does today, so its guest keeps
  binding where the daemon's own old publish still forwards. Not
  published (a fresh `Create` under this ADR stopped publishing it,
  below): `Listen` reports `tcp:127.0.0.1:{guest.ServicePort}` instead.
  For a container in the second case, nothing on its network interface
  answers the service port directly any more, so the bridge-address
  exposure (Context) is closed, independent of anything Docker's own
  networking does or doesn't isolate. `guest.ListenService` needs no
  change: it already just dials whatever `Listen` reports.
- **The daemon publishes nothing**, for a VM made after this ships:
  `vmConfig`'s `ExposedPorts`/`PortBindings` for `servicePortKey` are
  removed from a fresh `Create`.
- **A container made before this shipped is told to be made again, not
  silently broken.** Its publish was fixed at its own `Create` and cannot
  change (`vmConfig` runs only there; `Start` sizes CPU and memory
  alone), so `Listen` keeps it working exactly as before (above) rather
  than retargeting it to a loopback nothing reaches it through. `Service`
  makes the same age check `Listen` now does, and for a published
  container returns `machine.ErrStale`, the same shape
  `docker.go:919-920`'s existing "create the instance again" already
  takes, naming why: it predates credentialed URLs. No shim is spawned
  for it; it answers exactly as it does today, unauthenticated, at its
  published port and its bridge address, until it is destroyed and made
  again (0005's Consequences already has this driver's version of that
  path).
- **The one path in for a VM made after this ships is a shim disco-vm
  runs for the service alone** — not for guest operations, which stay
  exec-based with no shim, and not the vz/libkrun/hcs shim, which wraps a
  hypervisor process this driver has none of.
  - **Identity and where it lives.** `machine.Config.Dir` is docker's to
    ignore (`machine.go:446-449`), and two engine processes against the
    same daemon, each configured with a different `Dir` (as
    `internal/e2e` already runs, a fresh `t.TempDir()` per test against
    one shared daemon), would spawn two shims for one VM if the record
    lived there — neither able to revoke the other's tokens, and a
    `Destroy` from one leaking the other's. It lives instead at one
    location this driver derives from the daemon's own address and the
    VM's pool and name alone (`<pool>--<name>`, the pair that already
    names its container and its committed image), so every process
    reaching the same daemon finds the same shim; `machine.Config.Dir`'s
    own doc gains this one exception. The record also carries the
    running container's current ID; opening it against a container whose
    ID no longer matches (an out-of-band `docker rm` and a fresh
    container made under the same name, or the shim's process gone
    after a host reboot) is the same judgment `machine.ErrStale` already
    makes for a build mismatch, made here for an identity or a liveness
    mismatch instead — the stale shim is killed and a fresh one spawned
    in its place, the same as any later `Start` or `Boot` that finds no
    live shim recorded. A credential's `ID` is only ever looked up in its
    own shim's set, so a handle from a different VM's shim is simply not
    found there, the same not-an-error idempotence as one already
    revoked (286).
  - **Spawned only where its connection can be rebuilt.**
    `machine.Config.ShimCommand`'s contract calls `local.ShimMain`, which
    is vz's, libkrun's, hcs's, and fake's; docker needs its own entry
    point, `docker.ShimMain`, built the same way but taking the plain
    daemon address `New` already builds a `HostDaemon` from
    (`$DOCKER_HOST`, or the configuration's `host`), which it reaches the
    same way the process that spawned it does. A `NewWithDaemon` driver
    whose `Daemon` is not that plain address — `GuestDaemon` above all, a
    connection that is an exec into one specific running `machine.Guest`
    of this process, which no separately spawned process can rebuild
    from a string — reports `Capabilities.URLs` `URLNever` for both
    scopes and mints no credential: nothing spawned could answer for it,
    the conclusion a remote daemon already reaches for a different
    reason (above).
  - **Two credential-checked relays, behind one owner-only control
    socket.** The split is the one the vz/libkrun/hcs shim already has:
    an owner-only Unix socket (`0o600`) carries `POST /service/mint`,
    `DELETE /service/credentials/{id}`, behind the same bearer token
    `/stop`/`/kill` already use on top of the socket's own permission
    (26-10-31-990 §4); control never goes over a TCP port, which has no
    OS-enforced ownership — this issue's whole premise. Where the
    ingress URL answers is a loopback TCP port, an ephemeral one
    (`127.0.0.1:0`) this shim alone picked. Where the pool URL answers,
    for a container with an IPv4 address on a network (the one
    `containerAddress` already picks, `docker.go:936`), is a second TCP
    port, ephemeral the same way (`:0`) and bound not to the container's
    own address — a different network namespace a host process cannot
    bind into — but to that network's gateway address, a real address on
    the host's own side of the bridge (`endpointSettings` gains the
    `Gateway` Docker's API already reports beside `IPAddress`,
    `api.go:348-350`). That gateway address is not this VM's alone:
    `Create` refuses a configuration that names its own network
    (`spec.Bare` or `spec.Networks`, `machine.ErrUnsupported`,
    `docker.go:430-431`), so every VM this driver makes, on one daemon,
    shares the one network Docker gives containers by default and its
    one gateway address — which is exactly why the port there has to be
    picked fresh each time, the same as the ingress relay's, and never
    `guest.ServicePort` itself: a second VM's shim binding the identical
    `gatewayIP:7302` a first VM's shim already held would fail outright.
    A pool URL therefore names the gateway address and whichever port
    this VM's own relay happens to have, not a fixed one, the same way
    its ingress URL already does for the loopback side. A pool member
    already default-routes to its network's gateway — the same path a
    published port's NAT already used to reach the daemon — so reaching
    a relay there, at whatever port its URL names, costs it nothing new.
    A container with no IPv4 address on a network keeps no pool relay,
    as it keeps no pool URL today. Both relays check a request against
    the shim's one
    live-token set (below) before anything else, and both then dial the
    guest's own loopback (`127.0.0.1:{guest.ServicePort}`, the `Listen`
    change above) the same way, over `dialExec`, the machinery
    `dialAgent` already uses for the agent's socket: no new way into the
    container, only a credential checked in front of the one that
    already exists. Running the pool check inside the container instead
    (the agent's own process, which already has a foot there) was
    rejected: the agent's binary is exactly what §1's Context shows the
    guest's own root can overwrite after boot, so trusting it with the
    check would hand the guest-side trust §1 already refuses straight
    back to it.
  - **A narrower, not a reversed, reading of 610 §4.** A pool member
    still reaches another at a URL `Service` gives it, and still over the
    network, not relayed shim-to-shim the way vz's, libkrun's, and hcs's
    pool members are, which §4 already sets apart; only the address
    changed, from the peer's own IP straight to the one its gateway now
    answers for, and only because that address is now checked before
    anything behind it answers.
  - **The shim's lifetime is the VM's, not the running container's.**
    Spawned (or found, the same check made at every later `Start` or
    `Boot`, including one made out of band or after a host reboot finds
    no live shim recorded) at the VM's first reachable moment after this
    ships, it keeps its control socket and both relays answering through
    every later `Stop` and `Start`: `machinetest`'s `credentialed-url`
    case checks that a request against a stopped instance, with an old
    credential, still gets `401`, never a bare connection refusal — a
    shim torn down with its container could not answer that.
  - **`Commit` drops every token, though the shim keeps running.** 311
    §4: "`Commit` revokes them too," and `machinetest` sends the
    pre-commit credential to the committed VM and requires `401`
    (`machinetest.go:884`); a shim that merely "kept answering" could
    still honor it. `Commit` calls its own shim's revoke-every-token call
    (the same `DELETE`, with no `ID` left unrevoked) in the same step
    that removes the container — which is itself a call to `destroyVM`
    (`docker.go:742`), reused mid-`Commit` for the container alone, so
    the shim's teardown cannot hang off that call; only its tokens drop
    there. What a request with a still-live credential gets while the
    container is stopped, before any commit (there is nothing yet to
    relay into), is left to implementation (§6); only "answers before a
    guest, never a bare connection refusal, and never a credential from
    before a commit" is decided here.
  - **Torn down only at the VM's final `Destroy`.** Not `destroyVM`,
    which also runs mid-`Commit` for the container alone (above):
    `Driver.Destroy` is the one call that means the VM itself — a live
    container's, or a committed image's, whichever of its two branches
    runs (`docker.go:768`) — is gone for good, and it is where the shim
    is killed and its record removed.
- **Each `Service` call mints an independent credential; the shim keeps a
  set, not one slot.** `machine.Credential{Header: "X-Disco-Vm-Token",
  Token, ID, Expires}`, minted over the owner-only control socket by
  whatever process calls `Service` (the engine, on the same host, the way
  it already dials the vz/libkrun/hcs shim's control socket). The shim
  keeps every live token by `ID`, each with its own expiry, checked the
  same way at either relay, so two independently-minted credentials (311
  §4; `machinetest` mints two and revokes the second by `ID`, expecting
  the first to keep working) are both honored until each lapses on its
  own or `Commit` clears them. `RevokeCredential(id)` is the same
  control-socket call by handle (286), idempotent: a token already gone,
  or a shim already gone because its VM was destroyed, is not an error.
- **Local daemon only, and only a daemon this process reaches at a plain
  address.** None of this runs for `Daemon.Remote`, or for the
  `NewWithDaemon` case above: a shim this host spawns, reached by a
  control socket only this host's own processes can open, assumes the
  engine and the shim share a host and a reconstructable connection,
  which neither of those has. `Capabilities.URLs` reports `URLNever` for
  both `Ingress` and `Pool` in either case — today only ingress is
  blanked for `d.remote`, pool always given; this supersedes 610 §2's
  docker row for the remote case by giving pool the same `URLNever`
  treatment ingress already has, and 610 §4's pool-network promise for
  the same case, since a remote daemon's pool members now reach each
  other at no URL at all, not only an unauthenticated one. 417's "boxd
  and docker keep no file on the host; any process, on any host, with
  the provider's credentials, sees it" is written for exactly the remote
  case, and this mechanism stays out of it by construction: its
  directory never records what VMs exist (the daemon's labels still do,
  unchanged, read the same from any host); it only records where its own
  credential-checking process is, for a host that is, by this scoping,
  the one every caller of it already runs on. For the ordinary local
  daemon, this still supersedes 417's docker clause: a local daemon's
  host now also keeps one small file disco-vm did not keep before (the
  shim's record), named in the header above.

### 3. fake gains a credentialed mode, scoped so vz, libkrun and hcs never see it

`Hypervisor` (the interface `pkg/machine/local` already takes, beside
`SharesLoopback`) gains `Credentialed() bool`. vz's, libkrun's, and hcs's
hypervisors return `false` unconditionally, in code, not configuration, so
this mode can never reach them by mistake. `fake.Hypervisor` gains a
field of the same name it returns, set by the one new entry
`pkg/machine/fake/fake_test.go`'s own table adds (not `machinetest`,
which knows no driver-specific field), alongside `no-loopback`'s and
`no-pause`'s.

Where it is true, `pkg/machine/local` checks it the way docker's relay
does: a mint and a revoke on the control socket it already serves for
every hypervisor (`urlCapabilities`, `Service`, `RevokeCredential`,
`driver.go:91-98,908-934`), a set of live tokens by ID, a header checked
before the connection on `listenService`'s loopback listener
(`shim.go:189`). And the same VM-long lifetime §2 gives docker's shim:
today every hypervisor's shim loop ends at `m.Done()` (`shim.go:381-382`),
closing every listener with it, which would make a stopped or committed
credentialed-fake instance answer a connection refusal, not `401`
(`machinetest.go:860,884`; `refusal` accepts only `401` for a header
credential, `machinetest.go:2462-2466`) — and a plain `Stop` already
fires `m.Done()` the same way a `Destroy`-driven `/kill` does
(`m.Kill()`, `shim.go:303-309`), so the loop cannot simply stop treating
`m.Done()` as its end: nothing would, and `Destroy`'s existing
`shim.kill` (`driver.go:671-672`) — whose own doc says it "waits for the
shim to exit" so the caller can remove its files at once, polling the
PID for up to 15 s, `shim.go:990-1013` — would leave a credentialed
shim's process running past it, still answering on an instance record
already removed. So the `/kill` handler, in addition to the `m.Kill()`
it already calls, closes one more channel the loop did not have before,
`killed`; for a hypervisor that reports `Credentialed()`, the loop's
exit case becomes `<-killed`, not `<-m.Done()` — a plain `Stop` (whose
own `/stop` handler never touches `killed`) leaves the control socket
and both relays answering, through `Commit` too, and only the one call
every `Destroy` already makes ends the loop, the same lifetime docker's
shim gets (§2). vz's, libkrun's, and hcs's shims, which never report
`Credentialed()`, keep today's exact `<-m.Done()` case and never see
`killed`, since the branch only runs for a hypervisor that opts into it.
`Commit` clears every live token the same way docker's does (§2);
fake's own commit path gains the same call.

The fake used by `go tool task test` and the CLI's own tests is unchanged
and stays uncredentialed, since nothing depends on it emulating this.

### 4. Conformance

`machinetest`'s existing `credentialed-url` case (311 §5) runs for docker
and for fake's credentialed mode, unchanged itself: it already collects
`IngressURL` and `PoolURL`, deduplicated, into one list and checks the one
credential against every URL in it — docker's two relays need no new
case, only both to answer the one set — already mints two credentials and
checks each is independently revocable by `ID`, and already checks that a
stopped and a committed instance refuse with `401`, never a connection
error, which is why §2 and §3 give both shims a VM-long lifetime and make
`Commit` clear every token. docker's exposure to a plain `Host`-header
rebinding attempt is covered by the same unauthenticated-request
assertions the case already makes.

`internal/e2e`'s `TestURL` needs no new fetch: its existing
capability-driven path (`e.caps.URLs.Credential`, `e2e_test.go:1064-1073`)
already fetches the ingress URL with and without the credential once a
driver reports it, docker included. What changes is the assertion that
today expects the pool URL to be the container's own address
(`:1013-1016`) and the guest's own service-file want map
(`:1039`, `"docker": "tcp:0.0.0.0:7302"`) — both of which this ADR makes
untrue: the pool URL is a gateway address, not the container's own, and
the guest's listen address is open on no interface but its loopback.

### 5. Browsers

Once DNS rebinding resolves the attacker's hostname to a guest's address,
the browser still treats the page as same-origin with that hostname, so
its own script *can* attach an arbitrary header, including
`X-Disco-Vm-Token`, to a same-origin `fetch` — a custom header blocks
nothing by itself. What the credential closes is different: the
attacker's page never learns a token minted for someone else's `Service`
call, so whatever header it sends is not the one either relay checks for,
and it is refused before a guest sees a `Host` header naming another
domain at all. A `Host` check alone, which the issue correctly notes does
not close rebinding, is not part of this decision; nothing here relies on
it.

### 6. Left to implementation, not decided here

- **What a request with a still-live credential gets while the container
  is stopped, before any commit.** The shim answers before a guest and
  never refuses the connection outright (§2); the exact status code is
  the implementing PR's to pick and show against a real daemon.
- **Whether either relay needs TLS.** The ingress relay is loopback-only
  and local, as the vz/libkrun/hcs shim's socket is; the pool relay is
  not quite that (a gateway address other containers on the host, not
  off it, reach). Whether `Credential.InURL()` or a plain header is
  enough without TLS on either is the implementing PR's to show against a
  real daemon.
- **A shim's own crash recovery**: beyond the identity and liveness check
  §2 already decides (a stale or dead shim is replaced at the next
  `Start` or `Boot`), whether `Service` itself tries to respawn one
  outside that path is the implementing PR's call, proven against a real
  daemon.

## Alternatives rejected

- **A second, independent credential domain for the pool relay**, rather
  than the one live-token set the ingress relay already keeps. A peer
  dialing the pool relay needs no domain of its own: the same token,
  minted once by a `Service` call, already proves itself at both relays,
  because both check it against the shim's one set; a second domain
  would only duplicate 311 §4's independent-revocation machinery for no
  caller that needs it.
- **Checking the pool credential inside the container, at the agent's own
  process, instead of at a host-side relay on the gateway address.** The
  agent already has a foot in the container's namespace, which looks
  like the natural place to answer a peer's connection directly — but
  its binary is exactly what Context shows the guest's own root can
  overwrite after boot, confirmed against a real daemon. Trusting it
  with the one check that decides whether a credential is honored would
  hand back to the guest side the trust §1 already refuses to give it.
- **Self-verifying (signed) tokens, checked against a per-VM key, with no
  process keeping live state.** 311 §4 and `machinetest` require two
  credentials minted independently to be independently revocable by
  handle; that needs a key a revoke can rotate without invalidating every
  other live token, and the Docker API gives no way to change a
  container's labels after it is created to hold such a key. A set of
  live tokens kept in the shim's own memory — the shim's, not the
  engine's state (417) — revokes one without touching the rest, with
  nothing new to persist.
- **Tying the shim's life to the container's (`Start`/`Stop`), not the
  VM's.** `machinetest`'s `credentialed-url` case checks that a stopped
  and a committed VM's old credential answers `401`, never a connection
  refusal; a shim that stopped with its container could not.
- **Binding the published port, or the bridge address, to a specific uid
  or peer credential** (Linux `SO_PEERCRED`/`sock_diag`, Windows
  `GetExtendedTcpTable`). It would need a check per platform the daemon
  runs on, duplicate effort the credential model already solves once
  (311), and does nothing for the bridge path, which is the kernel's own
  routing, not a socket disco-vm owns.
- **An owner-only Unix socket in place of docker's TCP ingress**, as
  610 §6 chose for the held drivers. 0005's reason for an HTTP URL (any
  program, any language, can use it) still holds for docker's caller, and
  Docker's daemon has no notion of publishing a container's port to a
  host-side Unix socket; a pool peer, which is itself a container, could
  not open a host-side Unix socket at all.
- **TLS with client certificates per instance.** It needs a certificate
  authority disco-vm would have to run and distribute to every caller,
  for a guarantee a bearer credential, already proven on archil and
  daytona, gives with no new infrastructure.
- **Leaving docker's published port and bridge address as they are, and
  documenting the exposure.** The issue's own reproduction shows another
  local user, or a browser tab on the same host, reaches a guest's
  service at either address with no credential of any kind; "documented"
  is not "closed," and every other driver this issue covers already
  closes it one way or another.
- **A credentialed fake as the default everywhere.** It would change what
  every existing test observes (an uncredentialed fetch) for a capability
  only the new conformance case needs; a separate opt-in flag keeps
  today's fake behaviour the default.

## Consequences

- **The seam**: `pkg/machine/docker` gains a new shim entry point
  (`docker.ShimMain`), spawned and found the way `pkg/machine/local`'s
  already is but at a location this driver derives itself rather than
  `machine.Config.Dir` (which it still otherwise ignores, now with one
  named exception), keeping a set of live credentials in its own memory,
  never the engine's, across two relays, not one; `Listen` changes its
  address, for a VM made after this ships; `Capabilities.URLs` on docker
  gains `Credential: true`, and `Pool` gains `Ingress`'s existing
  `d.remote` conditional, both now also false for the `NewWithDaemon`
  case named in §2; `pkg/machine/fake`'s `Hypervisor` gains
  `Credentialed`, and `pkg/machine/local`'s shim loop gains one branch
  that only a hypervisor reporting it ever takes. `endpointSettings`
  (`pkg/machine/docker/api.go`) gains `Gateway`. `machinetest` needs no
  change; `internal/e2e` and `pkg/machine/fake/fake_test.go` do, with
  `pkg/machine/docker/DESIGN.md` (guest operations still have no shim;
  only the service URL gains one) and `docs/drivers/docker.md`'s `Listen`
  and `Service` rows, superseding 610 §2's docker row and §4's
  pool-network promise for docker, as the header says.
- **A caller of `Engine.URL`/`disco-vm url` on docker**, for a local
  daemon reached at a plain address, now gets a `Credential` it must
  carry (as archil's and daytona's callers already do) or be refused, at
  a loopback ingress URL and, where the container has one, a
  gateway-address pool URL, in place of a published port and a direct
  bridge path. `disco-vm url --credential` (945) already prints the
  shape; nothing new there.
- **An old container** gets a clear `machine.ErrStale` from `Service`
  once this ships, telling its caller to destroy and make it again, not
  a silent change at its next start; until then it answers exactly as it
  does today, unauthenticated, at its published port and bridge address,
  and no shim is spawned for it (§2).
- **DESIGN.md's proof table** gains a credentialed-URL row for docker,
  proven against a real daemon (CLAUDE.md's rule that a guest-behaviour
  claim needs a real-guest run), and for fake's new mode, proven by
  `machinetest`.
- **A docker daemon reached remotely, or reached through a
  `NewWithDaemon` connection a spawned process cannot rebuild,** loses
  its pool URL alongside the ingress URL the first already lacks; both
  now report `URLNever` in either case, where before only ingress did
  for the first, and neither did for the second.
- **417's docker clause** holds everywhere but the service URL of a local
  daemon reached at a plain address, which now keeps one small file
  disco-vm did not keep before (the header's supersession); every other
  fact 417 names about docker — that any process, on any host, with the
  provider's credentials, sees and operates the same layers, tags, and
  instances — is unchanged.
- **boxd is untouched**: this ADR settles nothing about it, and
  `docs/drivers/boxd.md`'s own account of who reaches its URLs stands.

## Deferred

- **Whatever a remote docker daemon's caller could use in place of a
  host-local shim.** 610 §6's existing deferral (whether such a daemon
  reports `URLNever` for ingress, or refuses the configuration outright)
  stands; this ADR only widens what it already lacks (Consequences), and
  gives it no path of its own.
