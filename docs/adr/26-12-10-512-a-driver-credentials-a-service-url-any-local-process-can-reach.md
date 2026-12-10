# 26-12-10-512 — A driver credentials a service URL any local process can reach, and the guest is given nothing to check

- **Status**: Proposed
- **Date**: 2026-12-10
- **Issue**: #45
- **Supersedes in part** (both shipped, so superseded, not amended):
  - [26-10-23-417](26-10-23-417-the-engine-is-stateless-and-a-driver-keeps-its-state-in-its-provider.md)'s
    "boxd and docker keep no file on the host," for docker's service URL
    alone: a local daemon's host now also keeps the shim's own record
    (§2). Every other state 417 names — what layers, tags, and instances
    exist — stays the daemon's alone, read the same from any host; this
    changes nothing a remote daemon's caller needs.
  - [26-11-14-610](26-11-14-610-a-services-urls-are-named-by-who-reaches-them-ingress-and-pool-and-a-caller-asks-for-the-one-it-means.md)
    §2's docker row: ingress is no longer the daemon's published port, and
    pool is no longer a direct bridge path — both are now one shim's one
    credentialed URL (§2), for a local daemon; a remote daemon's row
    becomes `URLNever` for both scopes, where only ingress was before.
- **Relates to**: [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
  (the credential shape this ADR extends), [26-12-04-945](26-12-04-945-a-credential-with-no-header-is-a-token-in-the-url-itself.md)
  (a credential with no header), [26-12-08-286](26-12-08-286-revoke-listener-credentials-by-handle.md)
  (revoking one credential by handle), 0005 (every instance has one HTTP
  URL).

## Context

`pkg/engine/DESIGN.md` says, of a driver with no `URLCapabilities.Credential`:
"no URL takes a credential, so the service authenticates its callers." That
is the contract for every driver but archil and daytona (311, 945). Compared with the rest of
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
| vz, libkrun, hcs | **Closed.** Both URLs are an owner-only `service.sock` (`0o600`) or named pipe. The loopback port was removed by 26-11-14-610 §6. | `pkg/machine/local/shim.go:176`, `servicesock_other.go`, `servicesock_windows.go` |
| docker | **Open.** `vmConfig` publishes `servicePortKey` on `127.0.0.1` at every start (`pkg/machine/docker/docker.go:524-527`); `Service` (`:898`) reads the published port (`:913`) and the container's bridge address (`:927-928`). Neither checks anything. | `pkg/machine/docker/docker.go` |
| fake | **Open, test-only.** `listenService` binds `127.0.0.1:0` because a fake guest is a host process sharing the host's loopback. | `pkg/machine/local/shim.go:listenService` |
| boxd | **Open by design**, and out of this issue's threat model (below). | `pkg/machine/boxd/service.go` |
| archil, daytona | **Credentialed.** `Service` mints a per-call token (`URLCapabilities.Credential`), checked at the provider's edge, outside the guest (311, 945). | `pkg/machine/archil/edge.go`, `pkg/machine/daytona/edge.go` |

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

### 2. docker closes both paths, and serves one credentialed URL for both scopes

`Capabilities.URLs` gains `Credential: true`. `Ingress` is already
conditional on `d.remote` today (`URLAlways` for a local daemon,
`URLNever` for a remote one, `docker.go:180-183`); `Pool`, unconditionally
`URLAlways` today, becomes the same conditional, symmetric with `Ingress`,
since a remote daemon now loses both (below). Nothing here needs the
optional case.

- **The guest listens on its own loopback, not the bridge.** `Listen`
  reports `tcp:127.0.0.1:{guest.ServicePort}` in place of
  `tcp:0.0.0.0:7302`. Nothing on the container's network interface answers
  the service port at all, so the bridge-address exposure (Context) is
  closed outright, independent of anything Docker's own networking does
  or doesn't isolate. `guest.ListenService` needs no change: it already
  just dials whatever `Listen` reports.
- **The daemon publishes nothing**, as before: `vmConfig`'s
  `ExposedPorts`/`PortBindings` for `servicePortKey` are removed.
- **The one path in is a shim disco-vm runs for the service alone** — not
  for guest operations, which stay exec-based with no shim, and not the
  vz/libkrun/hcs shim, which wraps a hypervisor process this driver has
  none of. It is spawned and found the way theirs already is
  (`machine.Config.ShimCommand`, or `os.Executable()` where the embedder
  sets neither): a record file (PID, its sockets, a build stamp that
  refuses a shim of another build as `machine.ErrStale`, the same shape
  `shimState` already carries) and a lock, so two racing `Start`s find or
  make exactly one shim. docker gains its own small per-instance
  directory to hold this, under the driver's configured root — the first
  state it keeps outside the daemon's own labels (26-10-23-417).
  - **Two listeners, the same split the vz/libkrun/hcs shim already has.**
    An owner-only Unix socket (`0o600`) carries the control API —
    `POST /service/mint`, `DELETE /service/credentials/{id}` — behind the
    same bearer token on top of the socket's own permission that
    `/stop`/`/kill` already use (26-10-31-990 §4). A loopback TCP port
    (`127.0.0.1:0`) carries the HTTP relay the caller's URL names; a TCP
    port has no OS-enforced ownership — this issue's whole premise — so
    control never goes over it, only the header-checked relay does.
  - **The relay is the existing exec path**: `dialExec`, the same
    machinery `dialAgent` already uses for the agent's socket, dialing
    the guest's own loopback (`127.0.0.1:{guest.ServicePort}`, the
    `Listen` change above) from inside the container's namespace. No new
    way into the container; only a credential checked in front of the
    one that already exists.
  - **The shim's lifetime is the VM's, not the running container's.**
    Spawned (or found) at the VM's first `Start` after this change, it
    keeps answering its loopback listener through every later `Stop` and
    `Start`, and through `Commit`, which removes the container but not
    the shim: `machinetest`'s `credentialed-url` case checks that a
    request against a stopped or a committed VM, with an old credential,
    still gets `401`, never a bare connection refusal — a shim torn down
    with its container could not answer that. It is torn down, and its
    directory removed, only at the VM's final `Destroy` (of the live
    container if never committed, or of the committed image once that is
    destroyed). What a request with a still-live credential gets while
    the container is stopped (there is nothing to relay into) is left to
    implementation (§6); only "answers before a guest, never a bare
    connection refusal" is decided here.
- **Each `Service` call mints an independent credential; the shim keeps a
  set, not one slot.** `machine.Credential{Header: "X-Disco-Vm-Token",
  Token, ID, Expires}`, minted over the owner-only control socket by
  whatever process calls `Service` (the engine, on the same host, the way
  it already dials the vz/libkrun/hcs shim's control socket). The shim
  keeps every live token by `ID`, each with its own expiry, so two
  independently-minted credentials (311 §4; `machinetest` mints two and
  revokes the second by `ID`, expecting the first to keep working) are
  both honored until each lapses on its own. `RevokeCredential(id)` is the
  same control-socket call by handle (286), idempotent: a token already
  gone, or a shim already gone because its VM was destroyed, is not an
  error.
- **One credential covers both URLs because there is now only one URL.**
  `Service.IngressURL` and `Service.PoolURL` are the shim's one loopback
  URL — the pattern 311 §3 already uses on archil and daytona ("gives its
  hostname as both URLs"; daytona's "the pool URL either way"), not a new
  one, and exactly 610 §1's case of "the ingress URL where the driver
  gives peers no path to each other but its ingress URL reaches them":
  docker gives a peer no path once the bridge is closed, so its one
  credentialed URL serves both audiences. There is no longer a second URL
  for `Service.Credential` to leave unchecked.
- **Local daemon only.** None of this runs for `Daemon.Remote`: a shim
  this host spawns, reached by a control socket only this host's own
  processes can open, assumes the engine and the shim share a host, which
  a remote daemon's caller does not. `Capabilities.URLs` reports `URLNever`
  for both `Ingress` and `Pool` on a remote daemon (above), and `Service`
  gives neither URL — today only ingress is blanked for `d.remote`,
  `Pool` always given; this supersedes 610 §2's docker row for the remote
  case by giving pool the same `URLNever` treatment Ingress already has.
  417's "boxd and docker keep no file on the host; any process, on any
  host, with the provider's credentials, sees it" is written for exactly
  this remote case, and this mechanism stays out of it by construction:
  the shim's directory never records what VMs exist (the daemon's labels
  still do, unchanged, read the same from any host); it only records
  where its own credential-checking process is, for a host that is, by
  this scoping, the one every caller of it already runs on. **For the
  ordinary local daemon, this still supersedes 417's docker clause**: a local
  daemon's host now also keeps one file disco-vm did not keep before (the
  shim's record), named explicitly in the header below.
- **An old container is told to be made again.** One created before this
  ships still has its service port published the old way, and nothing
  about a container's publish can change after its create (`vmConfig`
  runs only at `Create`; `Start` sizes CPU and memory alone, `docker.go`).
  `Service` of such a container reports it, exactly as 0005's own
  Consequences already has it for this driver: "A Docker container
  created before it publishes no port, and is created again."

### 3. fake gains a credentialed mode, scoped so vz, libkrun and hcs never see it

`Hypervisor` (the interface `pkg/machine/local` already takes, beside
`SharesLoopback`) gains `Credentialed() bool`. vz's, libkrun's, and hcs's
hypervisors return `false` unconditionally, in code, not configuration, so
this mode can never reach them by mistake; `fake.Hypervisor` gains a field
of the same name it returns, set only by `machinetest`'s new case. Where
it is true, `listenService` wraps fake's loopback listener the way
docker's relay is checked: a mint and a revoke on the control socket
`pkg/machine/local` already serves for every hypervisor, a set of live
tokens by ID, a header checked before the connection. The fake used by
`go tool task test` and the CLI's own tests is unchanged and stays
uncredentialed, since nothing depends on it emulating this.

### 4. Conformance

`machinetest`'s existing `credentialed-url` case (311 §5) runs for docker
and for fake's credentialed mode, unchanged itself: it already collects
`IngressURL` and `PoolURL` into one deduplicated list and checks the one
credential against every URL in it (so docker's single shared URL needs
no new case), already mints two credentials and checks each is
independently revocable by `ID`, and already checks that a stopped and a
committed instance refuse with `401`, never a connection error — which is
why §2 gives the shim a VM-long lifetime. docker's exposure to a plain
`Host`-header rebinding attempt is covered by the same
unauthenticated-request assertions the case already makes.

`internal/e2e`'s `TestURL` keeps its existing uncredentialed-fetch
assertion as it is, since fake's default stays uncredentialed (§3), and
gains one fetch against docker that must carry the header.

### 5. Browsers

A credential carried in a custom header closes the DNS-rebinding case
named in the issue: a page's own script cannot attach
`X-Disco-Vm-Token` to a plain navigation or `fetch`, and the relay refuses
anything without it, before a guest sees a `Host` header at all — true on
whichever of the two scopes a caller asks for, since §2 makes them the
same URL. A `Host` check alone, which the issue correctly notes does not
close rebinding, is not part of this decision; nothing here relies on it.

### 6. Left to implementation, not decided here

- **What a request with a still-live credential gets while the container
  is stopped.** The shim answers before a guest and never refuses the
  connection outright (§2); the exact status code is the implementing
  PR's to pick and show against a real daemon.
- **Whether the shim needs TLS.** It is loopback-only and local, as the
  vz/libkrun/hcs shim's socket is; whether `Credential.InURL()` or a plain
  header is enough without it is the implementing PR's to show against a
  real daemon.
- **The shim's own crash recovery**: whether `Service` respawns a shim its
  record file names but that is no longer running, or fails until the next
  `Start`, is the implementing PR's call, proven against a real daemon.

## Alternatives rejected

- **Two separately credentialed URLs, one per scope.** Once the bridge
  path is closed (§2), docker gives a peer no path to another instance
  that is not also the controller's own path in; a second loopback port
  relaying to the same exec path would differ from the first in nothing
  an embedder can use. One credentialed URL for both, as archil and
  daytona already have, needs no second listener and leaves nothing for
  `Service.Credential` to go unchecked against.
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
  host-side Unix socket.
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

- **The seam**: `pkg/machine/docker` gains its own per-instance directory
  and a shim it spawns and finds the way `pkg/machine/local`'s already
  is, keeping a set of live credentials in its own memory, never the
  engine's; `Listen` changes its address; `Capabilities.URLs` on docker
  gains `Credential: true`, and `Pool` gains `Ingress`'s existing
  `d.remote` conditional; `pkg/machine/fake`'s `Hypervisor` gains
  `Credentialed`. `machinetest` and `internal/e2e` change together, with
  `pkg/machine/docker/DESIGN.md` (guest operations still have no shim;
  only the service URL gains one) and `docs/drivers/docker.md`'s `Listen`
  and `Service` rows, superseding 610 §2's docker row as the header says.
- **A caller of `Engine.URL`/`disco-vm url` on docker**, for a local
  daemon, now gets one URL for both scopes in place of a published port
  and a direct bridge path, and a `Credential` it must carry (as archil's
  and daytona's callers already do) or be refused. `disco-vm url
  --credential` (945) already prints the shape; nothing new there.
- **An old container** keeps answering at its open, published address
  until it is destroyed and made again (§2); nothing silently changes
  under a container already running when the implementing PR ships.
- **DESIGN.md's proof table** gains a credentialed-URL row for docker,
  proven against a real daemon (CLAUDE.md's rule that a guest-behaviour
  claim needs a real-guest run), and for fake's new mode, proven by
  `machinetest`.
- **A docker daemon reached remotely** loses its pool URL alongside the
  ingress URL it already lacks; both now report `URLNever`, where only
  ingress did before.
- **417's docker clause** holds everywhere but the service URL of a local
  daemon, which now keeps one small file disco-vm did not keep before
  (the header's supersession); every other fact 417 names about docker —
  that any process, on any host, with the provider's credentials, sees
  and operates the same layers, tags, and instances — is unchanged.
- **boxd is untouched**: this ADR settles nothing about it, and
  `docs/drivers/boxd.md`'s own account of who reaches its URLs stands.

## Deferred

- **Whatever a remote docker daemon's caller could use in place of a
  host-local shim.** 610 §6's existing deferral (whether such a daemon
  reports `URLNever` for ingress, or refuses the configuration outright)
  stands; this ADR only widens what it already lacks (Consequences), and
  gives it no path of its own.
