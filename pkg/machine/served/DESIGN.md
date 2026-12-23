# pkg/machine/served

A driver served over a stream, and the driver that is its client (discobox
ADR 26-11-11-963 §3). An embedder that holds a driver serves it to a caller
it cannot hand the driver to; the caller opens an engine on the client as on
any driver. discobox's server serves a held driver (vz, libkrun) this way to
one pool agent, on that pool's tagged channel.

## What the embedder decides

`Handler(driver, Options)` serves one driver, made for one pool. The
embedder authenticates the channel; the handler authenticates no one.

- **Scope.** A client names VMs, never paths. The server finds every VM, a
  create's `From` included, in its driver's pool, and hands the driver only
  what it found.
- **Name and ID.** Every request about one VM but `Instance`, which is how a
  client learns the ID, carries both (`?id=`, a create's `fromId`), a
  machine's guest, dial, kill, and pause included. The server acts on the VM
  of that name and ID: the one that holds the name, or one its pool lists,
  since an interrupted install can have lost its name to a later VM. It looks
  in the list when the name lookup fails too. With no such VM it answers not
  found, or the lookup's own error. It refuses a request with no ID. It never
  falls back to the name, which can be a later VM's by then. A create's
  `From` is the exception to the list: it must be the VM that holds its name,
  because a list reports no egress fence and the create hook may read
  `From`'s. A create's egress target is
  a name alone, as `machine.EgressTo` has it.
- **Allow-list.** `Options.Allow` lists operations (`Op`), each a group of
  driver calls in the engine's terms; `Options.Fields` lists what a create
  may set past its name (`Field`). Anything else is refused with
  `ErrRefused`, a body field the protocol does not know included.
  `GET /v1/driver` reports the driver's capabilities narrowed to the list,
  so an engine on the client refuses up front most of what the server
  would. The client reads it when it is made and again after each `Check`,
  where a driver may learn some of them from its provider (`MaxMachines`, and
  `InMachine`, `EgressTo`, and the pool URL on boxd). `InMachine` is the
  driver's, whatever is allowed. `Keys` is always none, because a server issues
  no keys. A capability that covers two listed things is reported only where
  the first is allowed, and the server refuses the second. `Ports` is
  reported where `OpDial` is listed, and `EgressTo` where `FieldEgress` is.
  `Bare` is the driver's where `FieldBare` is listed, `BareAlways` whether or
  not it is (a driver whose every machine is bare needs no request, so the
  client sends none), and never otherwise.
- **Where the service listens, and its URLs, are two calls** (ADR
  26-11-17-311 §6). `GET /v1/vms/{name}/listen` (`Driver.Listen`) is
  `OpStart`'s, since a start writes it to the guest, and mints nothing. A
  create asked to start (`InstanceSpec.Start`, `createRequest.Start`) is
  `OpCreate`'s and needs `OpStart` too, not a field; a window is never
  served.
  `OpService` (`Driver.Service`) carries the driver's `Credential` where its
  URLs need one, so the allow-list that grants `OpService` decides who gets
  a credential. A client and server of different builds are refused by
  `Disco-Vm-Version`, so neither misreads a field the other renamed.
- `OpRevokeCredential` (`DELETE /v1/credentials/{id}`,
  `Driver.RevokeCredential`, ADR 26-12-08-286) revokes one credential by the
  `Credential.ID` `OpService` gave. The driver refuses an ID it did not
  mint for the pool; the allow-list decides who may ask.
- **A VM's state is `Driver.State`.** `GET /v1/vms/{name}/state`
  (`OpState`) answers `state`: running, stopped, or paused. The client
  attaches to a running VM, refuses a paused one with `machine.ErrPaused`
  (whose wire code is `paused`), and refuses a
  state it does not know rather than guess. Its `Boot` (a Start) refuses a
  paused VM with `ErrPaused`, and one whose state could not be read with
  that error, never starting it, since a start resumes a paused VM.
- **A pause is `OpPause`.** `POST /v1/vms/{name}/pause` attaches and pauses
  the VM (`Machine.Pause`); one already paused is not an error. The client
  reports `Capabilities.Pause` only where `OpPause` is listed, and its
  machine refuses a pause with `machine.ErrUnsupported` otherwise. A start
  (`OpStart`) resumes it.
- **What the engine checks, the server's side checks again.** The engine
  runs on the client, which is the caller's. A client names an egress target
  of its own pool alone: the server finds the target in its driver's pool, and
  answers `machine.ErrUnauthorized` for one that names another. It learns its
  pool's name only from a VM it finds, so a client that spells its own pool out
  and names a VM that is not there is answered `ErrUnauthorized` too. One that
  leaves the pool out is answered `ErrNotFound`. It refuses a
  `From` (`fromPool`) of another pool with `ErrUnsupported`. The driver
  refuses whatever else is malformed.
- **URL requests** (`InstanceSpec.URLs`, ADR 26-11-12-604, by scope,
  ingress and pool, ADR 26-11-14-610). The client reports the driver's URL
  reach unnarrowed, since it is what an instance gets, and runs
  `URLRequests.Check` itself. Its `Service` is the driver's too: where the
  server's host and the instance's peers reach it; a client on another host
  reaches the service by `Dial`. It sends a request only of a URL
  the driver gives or withholds as asked (`URLOptional`), and only where
  `FieldURLs` is listed; unlisted, a request is not sent and the driver's
  default applies, a strict one refused on the client with
  `ErrUnsupported`. A request a fixed reach already meets crosses nothing.
  `FieldURLs` decides whether a client may ask, on or off alike, not what it
  gets: an embedder that must withhold a URL (an ingress one on the
  internet, from a driver whose default gives it) forces the request in `Options.Create`, strictly,
  where the driver's Create holds it.
- **A hook on every create** (`Options.Create`), after the fields are
  checked and `From` found, before the driver: the embedder sets the one
  instance the VM reaches there, in any pool, or a size, or refuses. Nothing else makes or replaces a VM's root, so there is no
  other hook.
  Create accepts no separate disk settings (ADR 26-12-09-169).
- **Version.** Every request carries the client's (`Disco-Vm-Version`);
  another than `Options.Version` is refused with a `*VersionError` naming
  both, before the request is routed.

Never served, whatever the list says: `Install`, `Boot` in the serving
process, a window, host directories, and keys. The client's `Report` is
empty: the drivers served are held ones (vz, libkrun), which report nothing,
and archil, which does, runs in the embedder's own process. A served driver
with a component gets an `Op` then. The client's `Boot`
is its `Start`, as boxd's is: the machine is the server's, held as its
driver holds it, and outlives the client.

## The protocol

HTTP/1.1, a new stream per call from the client's dialer, nothing kept
between calls, as the agent's protocol is (`pkg/guest`). Errors carry a
code that names a sentinel (`machine.ErrNotFound`, `ErrRefused`, ...), so
`errors.Is` answers the same on both sides; a sentinel the seam gains gets a
code and a status with it. `machine.ErrStale`'s is `stale`: a VM whose shim
is of another protocol refuses `dial` and guest operations with it. Machine
sentinel codes are shared through `machine.ErrorCode` and `ErrorSentinel`.
Guest operations carry them in the `Disco-Vm-Error-Code` response header,
which older clients ignore, and an exec's `Wait` in its error frame
(`machine.ErrGuestNotRunning`, `guest-not-running`, answered 502 where JSON
carries it). A start's `machine.ErrGuestInitMissing` is `guest-init-missing`,
also 502. The client refuses an operation the list does
not allow before it asks, with `ErrRefused`, and
the server refuses it whatever the client does. A VM's guest operations upgrade
their connection to the agent's protocol, answered by `guest.Relay` over the
attached machine, with each request checked against the list (exec, copy,
info, shutdown); `dial` upgrades to the guest port's stream, the agent's or
the service's alone. The relay copies with the attached machine's `CopyTo`
and `CopyFrom`, so a driver that copies over its exec does so on the server,
governed by `copy`, not `exec`. A client refused `copy` and allowed `exec`
runs that copy itself, over the remote exec (`internal/execcopy`): a client
that may exec as the guest's administrator can write any file. Refused both,
a copy fails with `ErrRefused` (ADR 26-12-16-612 §6). That is the shim's control API's shape
(`pkg/machine/local`), and the splice and buffered connection are shared
from `internal/netutil`.

A client's machine watches for its stop only once `Done` or `Err` is called,
by asking the server whether the VM runs; a server that stops answering for
30 s gives the machine up with an error, as a remote driver does.
