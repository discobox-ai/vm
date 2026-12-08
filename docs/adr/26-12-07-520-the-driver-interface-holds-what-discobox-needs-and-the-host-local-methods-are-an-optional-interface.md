# 26-12-07-520 — The driver interface holds what discobox needs, and the host-local methods are an optional interface

- **Status**: Proposed (would supersede in part, since each has shipped:
  [26-11-11-746](26-11-11-746-a-window-from-any-process-is-a-capability-and-reaches-the-guests-display-through-the-shims-own-route.md)
  §1's `View` and `ViewInstall` on `machine.Driver`, required of every
  driver, and `Capabilities.View`; its rejection of optional interfaces
  stands for behavior discobox requires.)
- **Date**: 2026-12-07
- **Relates to**: discobox ADR 26-12-07-232 (discobox's own interface to
  disco-vm, which this answers), discobox ADR 26-11-24-077 and
  [26-12-01-532](26-12-01-532-a-pool-has-one-host-and-its-members-and-the-driver-holds-the-boundary-between-them.md)
  (a pool's host and its members),
  [26-10-31-990](26-10-31-990-vz-boots-linux-guests-from-a-base-with-no-network-device-and-the-shim-relays-vsock-between-instances.md)
  and [26-11-03-247](26-11-03-247-a-caller-reaches-a-guest-at-its-agent-and-service-ports-alone.md)
  (guest ports and forwards), [26-11-14-816](26-11-14-816-hcs-installs-windows-inside-the-vm-from-the-iso-and-attaches-and-mounts-nothing-on-the-host.md)
  and [26-11-13-318](26-11-13-318-a-macos-guest-boots-its-agent-from-a-read-only-drive-the-host-attaches-at-every-boot.md)
  (installs), [26-10-24-562](26-10-24-562-a-driver-is-given-its-key-and-issues-keys-that-expire-and-cannot-issue.md)
  (issued keys).

## Context

The owner, 2026-12-07:

- "disco-vm only needs to support the features needed by discobox. If the
  features are not used by discobox then disco-vm does not need to support
  them."
- Windows and macOS support "has led the code down the wrong path and it's
  consistently deferred."
- "I don't want to drop any drivers yet. … In disco-vm move the host-local
  Windows/macOS methods to a different optional interface to remove them
  from the core required functionality."
- How a pool's host authenticates is "a disco-vm detail; keep discobox out
  of it."

At `344f541`:

- **`machine.Driver` has 25 methods**, every one required of every driver.
  Four of them serve only a VM on this host: `Install` (installation media,
  hcs and vz), `Boot` (a machine held by the calling process), and `View`
  and `ViewInstall` (a window on a guest's display). `Machine.Dial` and
  `HostListener` reach guest ports over vsock or hvsocket, and
  `InstanceSpec.Forwards` with `Engine.Forwards` and `Engine.From` relays
  them between instances (26-10-31-990).
- **boxd and archil stub them**: `Install`, `View` and `ViewInstall` return
  `ErrUnsupported` (`boxd/boxd.go`, `boxd/view.go`, `archil/archil.go`,
  `archil/view.go`), and so does every new remote driver.
- **`Capabilities` describes those methods** alongside what every driver
  needs: `Display`, `View`, `Ports`, `AcrossPools`, `Agent`, `Install`,
  `SharedDirectories` and `MaxRunning` sit with `Commit`, `Pause` and
  `Members`.
- **discobox, at its pin `7fddeeda143a`**, calls none of `Install`, `Boot`,
  `View`, `ViewInstall`, `Machine.Dial`, the forwards or the cache methods,
  and reads none of those capability fields (worked out from the type
  checker's record of every disco-vm object its non-test code uses). It
  links boxd and archil, and hcs on Windows, whose every pool it refuses.
- **discobox classifies driver errors itself**: its `unreachable`
  (`server/providers/discovm/poolmachine.go`) reads gRPC status codes and
  `net.Error` as well as `ErrUnavailable`, because `ErrUnavailable` covers
  only an HTTP 502, 503 or 504, and a transport's own error is left as it is
  (`machine.go`).
- **discobox chooses how a pool's host authenticates**: in-machine (boxd,
  `Definition.InMachine`), an issued key (`IssueKey`), or a sentinel its
  own proxy swaps for the driver's key (archil, `SecretSends`). That is
  discobox ADR 26-11-11-080 §9.

26-11-11-746 made `View` a required method with a capability, against an
optional `machine.Viewer`, because `AGENTS.md` forbids optional interfaces
"for behavior the system requires." The system is discobox, and discobox
requires no window, install, host-held boot or guest port.

## Decision

### 1. `machine.Driver` is the core every driver implements

`machine.Driver` keeps `Name`, `Capabilities`, `Check`, `Create`,
`Instance`, `Instances`, `Destroy`, `Start`, `State`, `Attach`, `Commit`,
`Upgrade`, `Listen`, `Service`, `Reach`, the cache methods and the key
methods. `machine.Machine` keeps `Guest`, `Kill`, `Pause`, `Done` and `Err`.

`Upgrade`, the cache methods and the key methods are not host-local, so they
stay here, though discobox's interface leaves them out (discobox ADR
26-12-07-232 §1). Whether they leave the core is a separate decision.

### 2. `machine.Local` is the optional interface of a VM on this host

```go
// Local is a driver whose VMs run on this host.
type Local interface {
	Install(ctx context.Context, spec InstallSpec, name string) (Instance, error)
	Boot(ctx context.Context, inst Instance, opts BootOptions) (LocalMachine, error)
	View(ctx context.Context, inst Instance, title string) error
	ViewInstall(ctx context.Context, name, title string, log io.Writer) error
	LocalCapabilities() LocalCapabilities
}

// LocalMachine is a running guest of a Local driver.
type LocalMachine interface {
	Machine
	Dial(ctx context.Context, port uint32) (net.Conn, error)
	Listen(port uint32) (net.Listener, error) // was HostListener
}
```

- **`LocalCapabilities`** takes `Display`, `View`, `Ports`, `AcrossPools`,
  `Agent`, `Install`, `SharedDirectories` and `MaxRunning` out of
  `Capabilities`. `Capabilities` keeps `GuestOS`, `MaxMachines`, `Commit`,
  `Pause`, `Keys`, `Bare`, `Networks`, `Egress`, `Volumes`, `URLs`,
  `Members` and `HostAccount`.
- **Implemented by** the drivers whose VMs run on this host: the `local`
  package's (vz, hcs, fake), libkrun, and docker for what it does.
  A driver implements `Local` only where one of its methods does something;
  boxd and archil drop their stubs.
- **The engine finds it by type assertion.** `Engine.Install`, `GUI`,
  `GUIInstall` and `Dial`, and a create that carries `Forwards` or an
  embedder's `From` of another pool, fail on a driver that is not `Local`
  with `ErrUnsupported` naming the driver. `Engine.Boot` on a driver that is
  not `Local` is `Start`, then `Attach`: a remote driver's machine already
  outlives the process that starts it.
- **`Reach.Port`** (a vsock port, 26-12-01-532 §3) is set only by a `Local`
  driver, which none does yet (532, Deferred).
- **The served driver carries the core alone.** Its client is not `Local`.
  discobox ADR 26-11-11-963 §3 already refused `Install`, `Boot` and a
  window there. A pool on a held driver, the one use of `Dial` through it,
  waits on 532's Deferred item.

That is an optional interface because the behavior is optional to the
system: discobox needs none of it, and a remote driver cannot have it. The
`AGENTS.md` rule, and 26-11-11-746's reason, stand for anything discobox
requires (§3).

### 3. What a driver must do to carry a discobox pool is one predicate, proven by conformance

`machine.CarriesPool(def Definition, caps Capabilities) error` refuses a
driver that does not do all of the following, naming each thing it lacks:

- holds a Linux member (`Members`, 532);
- commits (`Commit`) and pauses (`Pause`);
- sizes what it makes (`Definition.Sizes`);
- gives its maker an ingress URL (`URLs.Ingress` optional or always).

discobox calls it once, when a provider is created or resolved, and branches
on no capability after that. Each of these becomes a requirement of the
predicate, not something discobox finds out at runtime. `machinetest` gains a
**discobox** case: on a driver the predicate passes, it runs the operations
discobox ADR 26-12-07-232 §1 lists, with the fields it lists, against a host
and two members. boxd and archil pass today. A driver that fails stays a
disco-vm driver for the command line.

### 4. A driver's errors are disco-vm's

A core method that fails to reach its provider's service, by any transport,
returns an error that wraps `ErrUnavailable`: a network error, a deadline,
gRPC `Unavailable` or `DeadlineExceeded`, and HTTP 502, 503 or 504. A guest
operation that fails before the guest answered wraps `ErrUnreachable`, as
it does today. The transport's own error is still wrapped for its message,
but no caller needs it to classify the failure. `ErrUnavailable`'s
documentation changes to say so.

### 5. How a pool's host authenticates is disco-vm's

For a pool's host, the engine gives its embedder a **host access**: what to
do so that the engine the host runs can act on the pool. It is opaque to the
embedder, which does only two things with it:

- **places its files on the host**, at the paths it names, beside the
  host's engine configuration. The engine the host opens reads them;
- **serves the driver on the pool's own channel** when the access asks for
  it: `served.Handler` over the embedder's driver, made in the pool's scope,
  on a channel the embedder has authenticated to that host. The embedder
  sets the allow-list from its own interface (`Options.Allow`,
  `Options.Fields`).

disco-vm picks the way per driver, and the embedder never sees which:

| Driver | The host's engine |
| --- | --- |
| boxd | in-machine (`Definition.InMachine`): nothing placed but the setting that turns it on |
| a driver that issues keys | an issued key, placed as a file; the engine renews it |
| archil | served: it issues no narrower key, and its account key never goes on the host |

The embedder asks for the access each time it reconciles the host, and
places it again when it has changed, so renewal is disco-vm's: renewing an
issued key means returning a new file. When the pool goes, the embedder
calls one teardown that ends every access disco-vm made for that pool,
revoking keys by name. The names of these calls are left to the
implementation.

The sentinel way (a sentinel shaped like the key, swapped for it by the
embedder's proxy) ends. `SecretSends` stays in the definition, since it
describes where the driver sends its key, but no embedder needs it to carry
a pool.

## Alternatives rejected

- **Drop vz, hcs and libkrun now.** The owner keeps every driver. With the
  host-local methods out of the core, they cost the remote drivers nothing.
- **Keep the methods required, with `ErrUnsupported` stubs** (26-11-11-746).
  Every remote driver writes and tests stubs for features its provider
  cannot have, and the core describes hcs and vz to every reader. The rule
  746 applied is about behavior the system requires. Discobox requires none
  of this behavior.
- **One optional interface per method** (`Installer`, `Viewer`, `Booter`,
  `Dialer`). They have one implementer family and are asked for together, so
  one assertion is enough, and a driver cannot implement half of a family.
- **Report the predicate's parts and let discobox check them.** That is what
  discobox does today, and the owner wants discobox to make no
  per-capability choices. The predicate, with its conformance case, is what
  defines a driver that carries a pool.
- **Leave the sentinel in discobox's proxy for archil.** That keeps a
  driver's key format, and the hosts it is sent to, in discobox. Serving the
  driver to the host on the pool's channel already exists (discobox ADR
  26-11-11-963 §3 has it for held drivers) and puts no key on the host.
- **Classify errors in each embedder.** Every embedder would then have to
  know every transport, and a new driver on a new transport would change
  discobox (its `REVIEW.md` says so today).

## Consequences

- The `machine.Driver` interface loses 4 methods, `Capabilities` loses 8
  fields, and `Machine` loses `Dial`. boxd and archil lose their stubs. The
  `local` package, libkrun and docker implement `Local`.
- The command line's `install`, `gui` and `dial` refuse a driver that is
  not `Local`, as they refuse today through the capability. `run` on a
  remote driver starts the VM and attaches to it.
- discobox's pin bump that takes this also takes 532. Its callers read
  `Reach`, stop reading capability fields (discobox ADR 26-12-07-232), and
  stop classifying gRPC and network errors.
- A pool on archil runs its host's engine as a served client, so a host
  holds no account key. That host's driver calls go over discobox's channel.
- `docs/drivers/*.md` state each driver's host access, and `machine`'s
  `DESIGN.md` describes the core and `Local`.
