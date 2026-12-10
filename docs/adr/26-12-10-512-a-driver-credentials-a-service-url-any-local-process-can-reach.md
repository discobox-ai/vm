# 26-12-10-512 — A driver credentials a service URL any local process can reach, and the guest is given nothing to check

- **Status**: Proposed
- **Date**: 2026-12-10
- **Issue**: #45
- **Relates to**: [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
  (the credential shape this ADR extends), [26-12-04-945](26-12-04-945-a-credential-with-no-header-is-a-token-in-the-url-itself.md)
  (a credential with no header), [26-12-08-286](26-12-08-286-revoke-listener-credentials-by-handle.md)
  (revoking one credential by handle), [26-11-14-610](26-11-14-610-a-services-urls-are-named-by-who-reaches-them-ingress-and-pool-and-a-caller-asks-for-the-one-it-means.md)
  (ingress and pool), 0005 (every instance has one HTTP URL).

## Context

`pkg/engine/DESIGN.md` says, of a driver with no `URLCapabilities.Credential`:
"no URL takes a credential, so the service authenticates its callers." That
is the contract for every driver but archil (311). Compared with the rest of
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
| docker | **Open.** `vmConfig` publishes `servicePortKey` on `127.0.0.1` at every start (`pkg/machine/docker/docker.go:524-527`); `Service` (`:898`) reads the published port (`:913`) and the container's bridge address (`:931`). Neither checks anything. | `pkg/machine/docker/docker.go` |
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
  `docker.go:267`), and baked in by the `docker commit` that follows; it is
  not a daemon-managed mount. But the container's root is the guest's own,
  writable end to end (ADR 0002, 26-10-23-410), so the guest's root can
  overwrite that file after boot, same as any other — confirmed against a
  real daemon (replacing the binary at that path and restarting the VM runs
  the replacement as PID 1). Nothing in the guest can be trusted to check a
  secret disco-vm handed it, which is why this is the provider's edge to
  hold, not the guest's.
- **docker's pool URL** (the container's bridge address) is reached by any
  other container on the same Docker network — a boundary Docker already
  owns (any container on a user-defined bridge reaches any other
  container's exposed ports) and that disco-vm's pool-boundary ADR
  (26-12-01-532) does not claim for docker (`Capabilities.Members` is
  empty). A credential in front of it would not change who is on that
  network; keeping containers that should not reach each other off one
  network is the embedder's choice, as it is today.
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

### 2. docker gains an edge, in the one binary, with no published port

`Capabilities.URLs` becomes
`URLCapabilities{Ingress: URLOptional, Pool: URLAlways, Credential: true}`.

- **The daemon publishes nothing.** `vmConfig`'s `ExposedPorts`/
  `PortBindings` for `servicePortKey` are removed. A container exposes no
  TCP port to the host.
- **The driver runs one edge process per running container**, started by
  `Boot`/`Start` beside the container (not inside it: it is disco-vm's, on
  the host, as the vz/libkrun/hcs shim is) and stopped with it. It listens
  on an ephemeral loopback port, owner-bound (`127.0.0.1:0`, same
  listen-and-report pattern `listenService` already uses for fake), and
  relays an authenticated HTTP connection into the container over the
  existing exec path: the same `dialExec`/relay machinery `dialAgent` uses
  for the agent socket, dialing the guest's service port
  (`guest.ServicePort`) inside the container's namespace instead of the
  daemon's published one. This is not a second binary (`cmd/disco-vm`
  spawns it as it spawns the vz/libkrun/hcs shim) and is not a protocol
  change to the container: the container still listens on `0.0.0.0:7302`
  inside its own network namespace, exactly as `Listen` reports today;
  only the daemon's publish of it is gone.
- **`Service` mints one credential per call** (`machine.Credential{Header:
  "X-Disco-Vm-Token", Token, Expires}`), as 311 §3 already has it: one
  credential for every URL the `Service` call returns, not one per scope.
  The edge checks it before opening the exec relay for the ingress URL; a
  request without it, or with an old one, is refused before anything
  reaches the guest, as archil's edge refuses before the guest. Nothing
  checks it on the pool path (next bullet), so the same credential simply
  goes unused there, exactly as a driver with only one URL today leaves
  the unused scope's field empty.
  The edge keeps the one currently-minted token in its own process memory
  — a driver may hold state in its own process, only not in the engine
  (26-10-23-417). `RevokeCredential` tells the edge to drop the token, so
  it is real revocation and not merely "not listed any more"; as 286 §2
  requires of every driver, it is idempotent — a token already dropped, or
  a container (and so its edge) already gone, is not an error, read the
  same as an already-revoked one.
- **The pool URL is unchanged**: `http://<bridge address>:7302`, a direct
  path with no edge in front of it, for the reason given in Context. A
  caller on the same Docker network reaches it exactly as today, with or
  without the credential `Service` minted for the ingress URL.
- **A caller that calls `Engine.Dial` directly** (not through the ingress
  URL) is unaffected: `Dial` already goes through the agent's exec relay
  and was never the published port.

### 3. fake gains a credentialed mode, for conformance alone

`pkg/machine/fake.Hypervisor` gains a boolean (`Credentialed`) that, when
set, has `listenService` wrap its loopback listener the same way: mint a
token per `Service` call, check an `X-Disco-Vm-Token` header, refuse
without it. It is never set outside `machinetest`'s new case (below); the
fake used by `go tool task test` and the CLI's own tests is unchanged and
stays uncredentialed, since nothing depends on it emulating this.

### 4. Conformance

`machinetest` gains a `credentialed-url` case for docker (alongside
archil's and daytona's, 311 §5) and for fake's credentialed mode:

- a request to the ingress URL with no credential, or a wrong one, is
  refused before the guest answers;
- the minted credential reaches the service;
- after `Destroy`, the credential is refused (`RevokeCredential` closes
  the edge, or the edge is simply gone);
- a plain request with an attacker-chosen `Host` header (the
  DNS-rebinding case this issue opened with) is refused the same as any
  other uncredentialed request, proving the credential — not `Host` — is
  what closes it.

`internal/e2e`'s `TestURL` is updated: its uncredentialed fetch assertion
moves from docker to a scope this ADR leaves open (§6), and gains an
assertion that a credentialed fetch on docker needs the header.

### 5. Browsers

A credential carried in a custom header closes the DNS-rebinding case
named in the issue: a page's own script cannot attach
`X-Disco-Vm-Token` to a plain navigation or `fetch`, and the edge refuses
anything without it, before the guest sees a `Host` header at all. A
`Host` check alone, which the issue correctly notes does not close
rebinding, is not part of this decision; nothing here relies on it.

### 6. Left to implementation, not decided here

- **Whether the edge needs TLS.** It is loopback-only and local, as the
  vz/libkrun/hcs shim's socket is; whether `Credential.InURL()` or a plain
  header is enough without it is the implementing PR's to show against a
  real daemon.
- **fake's default in `internal/e2e` and the CLI's integration tests**,
  i.e. which of them, if any, turns `Credentialed` on to keep one
  uncredentialed-URL assertion alive on every OS without a real
  hypervisor.
- **The edge's own crash recovery** (a container running with its edge
  process gone): whether `Service` restarts it or fails until the next
  `Start` is the implementing PR's call, proven against a real daemon.

## Alternatives rejected

- **A credential on docker's pool URL too.** It would not close anything:
  every container on the bridge can already reach every other one's
  exposed ports, with or without disco-vm in front. A credential there
  protects a path that is Docker's own boundary, already open by the
  embedder's choice of network, and would make the pool URL stop being
  "a direct path" in 610 §1's sense for no real gain.
- **Binding the published port to a specific uid or peer credential**
  (Linux `SO_PEERCRED`/`sock_diag`, Windows `GetExtendedTcpTable`). It
  would need a check per platform the daemon runs on, duplicate effort
  the credential model already solves once (311), and still leaves the
  pool's bridge address reachable by any container regardless of uid.
- **An owner-only Unix socket in place of docker's TCP ingress**, as
  610 §6 chose for the held drivers. 0005's reason for an HTTP URL (any
  program, any language, can use it) still holds for docker's caller, and
  Docker's daemon has no notion of publishing a container's port to a
  host-side Unix socket.
- **TLS with client certificates per instance.** It needs a certificate
  authority disco-vm would have to run and distribute to every caller,
  for a guarantee a bearer credential, already proven on archil and
  daytona, gives with no new infrastructure.
- **Leaving docker's published port as is, and documenting the exposure.**
  The issue's own reproduction shows another local user, or a browser tab
  on the same host, reaches a guest's service with no credential of any
  kind; "documented" is not "closed," and every other driver this issue
  covers already closes it one way or another.
- **A credentialed fake as the default everywhere.** It would change what
  every existing test observes (an uncredentialed fetch) for a capability
  only the new conformance case needs; a separate opt-in flag keeps
  today's fake behaviour the default.

## Consequences

- **The seam**: `pkg/machine/docker` gains an edge process, keyed per
  container, holding one credential in memory; `Capabilities.URLs` on
  docker gains `Credential: true`; `pkg/machine/fake.Hypervisor` gains
  `Credentialed`. `machinetest` and `internal/e2e` change together, with
  `pkg/machine/docker/DESIGN.md` and `docs/drivers/docker.md`'s service
  row.
- **A caller of `Engine.URL`/`disco-vm url` on docker** now gets a
  `Credential` back where it didn't before, and must carry it (as archil's
  and daytona's callers already do) or be refused. `disco-vm url
  --credential` (945) already prints the shape; nothing new there.
- **A container created before this change** publishes its service port as
  it always has; its next `Start` after the implementing PR removes the
  publish and starts the edge, so an old container's ingress URL changes
  shape the first time it is started again.
- **DESIGN.md's proof table** gains a credentialed-ingress row for docker,
  proven against a real daemon (CLAUDE.md's rule that a guest-behaviour
  claim needs a real-guest run), and for fake's new mode, proven by
  `machinetest`.
- **boxd is untouched**: this ADR settles nothing about it, and
  `docs/drivers/boxd.md`'s own account of who reaches its URLs stands.

## Deferred

- **A docker daemon reached remotely** (`Daemon.Remote`, which already
  reports no ingress URL, 610 §3 Deferred). Whether such a daemon's
  containers could still get a credentialed ingress through some other
  path is not addressed here; today they have none to credential.
