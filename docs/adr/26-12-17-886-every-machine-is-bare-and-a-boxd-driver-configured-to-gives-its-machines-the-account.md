# 26-12-17-886 — Every machine is bare, and a boxd driver configured to gives its machines the account

- **Status**: Accepted (supersedes in part, since it has shipped:
  26-11-17-311 §1's `Bare` half, `Capabilities.Bare`, `BareReach`,
  `InstanceSpec.Bare` and `Instance.Bare`; §5's bare conformance check;
  §6's `FieldBare`; and 26-12-17-180 §3's rule that a driver reporting no
  `EgressTo` gives no pool URL, for a boxd driver with `accountInGuest`)
- **Date**: 2026-12-17
- **Issue**: #374, which depends on #373
- **Relates to**: 26-11-17-311 (the fence at a provider's edge),
  26-11-11-215 and 26-11-12-461 (a driver declares its configuration and
  its privileged fields), and 26-12-17-180 (#373, proposed in #376), which
  removes `Networks` and replaces the egress allowlist with `EgressTo`, a
  fence to one instance

Accepted by merging #375, 2026-12-23.

## Context

A machine should hold nothing of its provider's account unless someone who
holds the account's key chooses otherwise. Today a caller asks for that per
machine, and only boxd needs to be asked. At `9f87be7`:

- **Bare is a request with a capability.** ADR 26-11-17-311 §1 split
  `Isolation` into `Bare` and `Networks`. `Capabilities.Bare BareReach`
  (`pkg/machine/machine.go`) is `BareNever`, `BareStrip` or `BareAlways`,
  with `Strips()` beside it. `InstanceSpec.Bare` asks for a bare machine,
  and `Instance.Bare` reports one.
- **boxd strips only when asked.** It reports `BareStrip`
  (`pkg/machine/boxd/boxd.go`, `Capabilities`) and passes
  `Isolated: spec.Bare` to both `CreateVm` and `CreateVmFromSnapshot`
  (`Create`). `Instance.Bare` is `GetIsolated()`
  (`pkg/machine/boxd/store.go`).
- **What boxd's `isolated` does**, from the API's own proto
  (`pkg/machine/boxd/internal/boxdapi/discobox_vm_boxd.proto`):
  - An isolated machine is "never in the default network, never a peer of
    another isolated machine, and stripped of the in-VM boxd CLI, the git
    credential helper, and the integrations. Immutable; a restore inherits
    it" (`CreateVmRequest.isolated`).
  - An empty `networks` is "the org's implicit default network"
    (`CreateVmRequest.networks`).
  - A restore is one-way: "the restore is `snapshot.isolated || isolated`"
    (`CreateVmFromSnapshotRequest.isolated`). Asking for `isolated` always
    gives an isolated machine. Not asking gives whatever the snapshot's
    machine was.
  - `SnapshotInfo` carries no `isolated`, so a committed VM's isolation
    cannot be read before it is restored.
  - The fake API plays the restore the same way
    (`pkg/machine/boxd/fakeapi_test.go`).
- **boxd's fence does not cover a machine's networks.** `InstanceSpec.Egress`
  "fences what the machine reaches beyond its networks"
  (`pkg/machine/machine.go`), and `docs/drivers/boxd.md` ("Egress") says
  the same of boxd's allowlist. A machine that is not isolated and names no
  network is on the default network, so its fence leaves every other
  machine of the org on that network reachable.
- **The metadata adapter answers a machine that is not isolated.** boxd's
  privileged `inMachine` setting (`pkg/machine/boxd/config.go`,
  `vmtoken.go`) authenticates the driver as the boxd machine it runs on,
  through the adapter on the default gateway. Its token is the machine
  owner's `member` credential, and it reaches every machine of the owner's
  in the org. An isolated machine has no adapter, and the driver's calls
  there fail with "no credentials" (`docs/drivers/boxd.md`, "Keys").
- **archil is always bare.** It reports `BareAlways`
  (`pkg/machine/archil/archil.go`) and sets `Instance.Bare` on every VM.
  The proof table holds a run on Archil itself (`DESIGN.md`, the bare row;
  `docs/drivers/archil.md`).
- **Every other driver refuses the request.** docker
  (`pkg/machine/docker/docker.go`), `local` for vz, hcs and fake
  (`pkg/machine/local/driver.go`), and daytona
  (`pkg/machine/daytona/daytona.go`) refuse `spec.Bare` with
  `ErrUnsupported`, and the engine refuses it first
  (`pkg/engine/engine.go`, `Create`). docker and the local drivers have no
  provider account to give a guest. daytona's guest holds
  `DAYTONA_SANDBOX_ID` and Daytona's daemon, and nobody has checked that it
  holds no credential, so daytona claims nothing
  (`pkg/machine/daytona/DESIGN.md`, "Bare"). The new-driver skill tells a
  new driver to claim no bare it cannot show
  (`.agents/skills/new-driver/SKILL.md`), and #368's Boat driver claims
  none.
- **The wire and the CLI carry it.** `served.FieldBare` and the request's
  `Bare` (`pkg/machine/served/served.go`), the server's capability
  narrowing (`server.go`), and the client's `Bare` that skips a
  `BareAlways` driver (`client.go`). The flag is `create --bare`
  (`internal/cli/instances.go`). `machinetest` has a bare check
  (`machinetest.go`), and `pkg/machine/drivers` checks that a driver which
  cannot strip refuses it (`refusals_test.go`).
- **boxd's `isolated` changes networking, so this waits on #373.** An
  isolated machine peers only with non-isolated machines on the networks it
  names. boxd's restore takes no networks, so the driver refuses networks
  on a restore that is not bare and sets them with `SetVmNetworks`
  afterwards (`boxd.go`, `Create`). A strict pool URL with ingress off and
  no networks is refused, because peers reach such a machine at its
  ingress URL alone. ADR 26-12-17-180 §4 removes `Networks`, the pool URL
  and that restore case. Until it lands, a caller that uses `Networks` on
  boxd depends on a non-isolated peer.
- **A driver's configuration is the admin's.** Each driver declares its
  fields in its `Definition` (ADR 26-11-11-215). A `Privileged` field
  (`pkg/machine/config.go`) is one an embedder lets no one set who could not
  be handed the key and the host. boxd's are `addr`, `tokenUrl` and
  `inMachine` (`pkg/machine/config_test.go`, `TestPrivileged`). A boolean
  field such as `inMachine` defaults to off, and `pkg/machine/REVIEW.md`
  says every way a driver acts as its host does. `Definition.check`
  holds `inMachine` to that (`pkg/machine/inmachine.go`).

discobox, at `eba53ee`, runs a pool on boxd with two engines over one
disco-vm pool:

- **The server's engine makes the pool's machine**, with the provider's
  key and no `Bare` (`server/providers/discovm/poolmachine.go`, `create`).
  The machine is not isolated on purpose: it keeps the driver's machine
  token, which the pool shows as `MachineToken`
  (`server/providers/discovm/DESIGN.md`; `poolkey.go`, `hostCredential`,
  which reads `Capabilities.Bare == BareStrip`).
- **The pool's own engine runs on that machine and authenticates
  in-machine** (discobox ADR 26-11-11-080 §9). The server copies the
  provider's driver configuration into the machine's bootstrap and turns
  `inMachine` on there (`poolmachine.go`, `withInMachine`). It refuses an
  `inMachine` that a provider's configuration sets itself (`provider.go`,
  `decode`). discobox's public boxd page says the same
  (`docs/public/boxd.md`, "What the key can reach").
- **The pool's engine makes every box's machine with `Bare`** and an
  egress fence (`pool-agent/sandboxruntime/machine.go`, `createOptions`),
  after `PoolFencing` requires `Capabilities.Bare.Strips()`
  (`fencing.go`).
- **Both engines use the pool's scope as the disco-vm pool**
  (`server/providers/discovm/runtime.go`, `driverConfig`;
  `pool-agent/machines.go`, `openMachineEngine`, from
  `Bootstrap.MachinePool`). The server reads `Instance.Bare` of the machine
  under the pool's name (`poolmachine.go`, the `stripped` check).
- **Nothing in a guest uses boxd's own tools.** A box's git credentials
  come from discobox's sandbox agent (`sandbox-agent/sourceconverge`,
  `credential.go`). `boxd login` runs only on the admin's own host
  (`scripts/boxd-pool.sh`).

## Decision

### 1. A machine is bare unless its driver reports otherwise

A machine holds nothing of its provider's account: no credential of the
account, no in-guest tool that acts as it, no integration it set up, and no
peer on a default network of the account's. That is `BareReach`'s
definition today. It moves to the doc of `machine.Driver.Create` as the
rule for every machine whose `Instance` does not report `AccountInGuest`
(§4).

These go, with no alias:

- `Capabilities.Bare`, `BareReach`, `BareNever`, `BareStrip`, `BareAlways`
  and `Strips()`.
- `InstanceSpec.Bare` and `Instance.Bare` (§4 replaces the second).
- `engine.CreateOptions.Bare` and the engine's refusal of it.
- `served.FieldBare`, the request's `Bare`, the server's narrowing of
  `Capabilities.Bare`, and the client's mapping of it.
- `disco-vm create --bare`.
- Each driver's refusal of `spec.Bare` (docker, `local`, daytona).
- `machinetest`'s bare check and the bare case in `pkg/machine/drivers`'
  refusals test.

A client and a server of different builds are refused by the version
header (`served.VersionHeader`), so the wire needs no compatibility.

### 2. boxd creates every machine isolated, and checks

With its default configuration, boxd sets `Isolated: true` on every
`CreateVm` and every `CreateVmFromSnapshot`. boxd documents a restore as
`snapshot.isolated || isolated`, so a restore asked for `isolated` is
isolated whatever its snapshot was.

The driver checks all the same, because the rule rests on it. It already
reads the machine it made (`GetVm`, at the end of `Create`). If a bare
driver finds the machine not isolated, it destroys it and refuses the
create with `ErrUnsupported`. If that destroy fails, the error is joined to
the refusal, as `Create`'s other undos are, and the machine stays listed
with `AccountInGuest` set.

### 3. boxd's `accountInGuest` gives its new machines the account

boxd's `Config` gains one field:

```go
// AccountInGuest makes the driver create machines without boxd's
// isolated. A fresh machine, and a restore of a committed VM whose machine
// was not isolated, then hold the account as boxd gives it: the in-VM CLI
// and its token, the git credential helper, the integrations, the default
// network and its peers, and the metadata adapter that mints the owner's
// token. A restore of a committed VM whose machine was isolated stays
// isolated, as boxd's restores are one-way.
AccountInGuest bool `json:"accountInGuest,omitempty"`
```

- **Declared in the `Definition`** like `inMachine`: key `accountInGuest`,
  label "Account in Guest", type `ConfigBoolean`, default `"false"`, env
  `BOXD_ACCOUNT_IN_GUEST`. Its description says what a guest then holds and
  that the metadata adapter's token reaches every machine of the owner's in
  the org.
- **It is `Privileged`.** A guest of such a driver holds what the driver's
  key reaches, so whoever sets the field could as well be handed the key.
  `ConfigField.Privileged`'s doc widens to say a field that gives the
  driver's guests what its key reaches is privileged too. `TestPrivileged`
  lists it for boxd.
- **It applies to every machine the driver creates.** There is no request
  in `InstanceSpec` to opt a machine in or out. An embedder that needs both
  kinds of machine opens two drivers with two configurations.
- **Off, the default, every machine is isolated** (§2). On, both creates
  pass `Isolated: false`. A restore that comes back isolated is accepted
  and reports `AccountInGuest` false (§4), since that is what boxd made.

### 4. `Instance.AccountInGuest` reports a machine that may hold the account

`Instance.Bare` becomes `Instance.AccountInGuest bool`
(`json:"accountInGuest,omitempty"`). It is set on a machine its driver does
not claim is bare:

- **boxd** sets it to `!GetIsolated()` for a machine. A committed VM
  reports it false: `SnapshotInfo` says nothing of isolation, and the
  machine a restore makes reports its own.
- **daytona** sets it on every machine until a run on Daytona shows its
  guest holds no credential of the account. Then it stops, in the change
  that records the run.
- **A new driver** sets it on every machine until it can show otherwise,
  as #368's Boat driver would. The new-driver skill says so.
- **archil, docker, and the local drivers** never set it.

It is carried on the wire in `Instance`'s JSON, and `disco-vm inspect`,
which prints that JSON, shows it. A caller never has to read it to keep a
fenced machine bare: §5 refuses the fence before any machine is made.

### 5. A driver holds a fence only where every machine it makes is bare

A driver that may make a machine reporting `AccountInGuest` reports that it
holds no egress fence, and refuses a create that asks for one with
`ErrUnsupported`. The engine and an embedder then refuse first, before any
machine is made, so no caller has to check `AccountInGuest` after a create
to keep a box bare. That is the gate discobox's `PoolFencing` keeps today
with `Capabilities.Bare.Strips()`, moved into each driver's fence
capability. It covers:

- **boxd with `accountInGuest`.** The fence covers only what the machine
  reaches beyond its networks, and a machine that is not isolated is on
  the default network with every other non-isolated machine of the org
  (Context). It may also reach the metadata adapter past the fence. That
  second path is inferred from the adapter answering any process on such a
  machine (`pkg/machine/REVIEW.md`), not shown on boxd.
- **daytona, until a run clears §4.** It lists `EgressNone` and
  `EgressAllow` today (`pkg/machine/daytona/daytona.go`, `Capabilities`),
  and those go. It loses nothing in practice: this lands after ADR
  26-12-17-180 (§9), whose §7 gives daytona no `EgressTo` until it has a
  stable host. daytona reports a fence again only once both are proven.
- **A new driver, until it clears §4**, as #368's Boat driver would be.

A boxd driver with its default configuration, archil, and the local
drivers make only bare machines, and keep the fences they hold.
`machinetest` checks the rule: a driver that reports a fence never returns
an `Instance` with `AccountInGuest` set.

The fence is whichever one the seam has when this lands:

- before ADR 26-12-17-180, today's `Egress`, refused with
  `Capabilities.Egress` empty;
- after it, `EgressTo`, refused with `Capabilities.EgressTo` false.

So a box, which is fenced, is always made by a bare driver. A pool machine,
whose egress is open, may be made by a driver with `accountInGuest`. ADR
26-12-17-180 §7's other way for boxd, a network of a box and its target
alone, needs the target not isolated, which here means a pool machine made
with `accountInGuest`.

### 6. In-machine auth runs on a machine made with `accountInGuest`

A disco-vm boxd driver that authenticates with `inMachine` needs the
metadata adapter, which only a machine that is not isolated has. So a
machine meant to run such a driver is made by a boxd driver with
`accountInGuest`, from a fresh base or a committed VM whose machine was not
isolated. Made otherwise, its in-machine calls fail with "no credentials",
as on an isolated machine today. `inMachine`'s description and
`docs/drivers/boxd.md` say so.

discobox's pool machine on boxd is such a machine (Context). The server's
engine, which makes it, needs `accountInGuest`, and the pool's own engine,
which makes boxes, must not have it.

### 7. Two drivers can share a pool

discobox's two engines over one pool are two drivers over one prefix, and
that stays allowed. The bare driver lists the pool machine and reports
`AccountInGuest` on it. disco-vm destroys nothing because of the field:
what to do with a machine that holds the account is the caller's. A `From`
between the two is within one pool, so ADR 26-12-17-180 §4's rule against
a `From` of another pool does not touch it.

### 8. Machines made before this change keep working

A boxd machine created before this change without `isolated` keeps its
account. The driver reports it with `AccountInGuest`, starts and stops it,
and never destroys it on its own. The embedder sees the field and replaces
the machine when it chooses.

### 9. It lands after #373

The implementing PR merges after ADR 26-12-17-180's implementation. By
then `InstanceSpec.Networks`, `SetVmNetworks`, the restore case that
refuses networks on a machine that is not bare, and the strict pool URL
check in boxd's `Create` are gone, so this change touches none of them. If
any is still there, this waits.

### 10. Docs and the proof table follow

- `DESIGN.md`'s proof table loses the row "a bare machine and networks at
  create". ADR 26-12-17-180 removes its networks half. It gains a row:
  every machine holds nothing of the account unless it reports
  `AccountInGuest`, and boxd's `accountInGuest` gives the account back and
  refuses a fence.
  - boxd's column holds the fake API (both creates isolated by default, a
    restore found not isolated destroyed and refused, `accountInGuest`
    making fresh machines that are not isolated, accepting an isolated
    restore and refusing a fence) and a run on boxd itself.
  - archil's column keeps its proof from Archil itself.
  - fake, hcs, vz, docker and libkrun are `n/a`, with no account to give.
  - daytona's column says every machine reports `AccountInGuest` and a
    fence is refused, and is ⬜ for a run that would clear it.
- `pkg/machine/DESIGN.md` drops the bare column of its capability table
  and the `Bare` paragraph. `pkg/machine/boxd/DESIGN.md`,
  `pkg/machine/archil/DESIGN.md`, `pkg/machine/daytona/DESIGN.md`,
  `pkg/machine/served/DESIGN.md`, `pkg/engine/DESIGN.md` and
  `pkg/machine/docker/REVIEW.md` lose their `Bare` lines, and the
  new-driver skill takes §4's rule.
- `docs/drivers/boxd.md` replaces "A bare machine, and networks" with a
  section on `isolated` and `accountInGuest`: that `isolated` is immutable,
  that a restore is `snapshot.isolated || isolated`, and what §§2 and 3 do
  with a restore. `docs/drivers/archil.md`'s bare row says every machine is
  bare.

### 11. Left to implementation

- **Account material on the disk of an isolated restore.** A restore of a
  snapshot whose machine was not isolated comes back isolated, and boxd
  says the CLI, the git helper and the integrations are stripped. Whether
  files they wrote to the disk, such as a token or a git credential, are
  gone too is not documented, and `GetIsolated()` cannot tell. Check it on
  boxd itself. If they stay, a bare driver refuses a restore it cannot
  show came from an isolated machine, which needs isolation recorded where
  the driver can read it, since `SnapshotInfo` has none.
- **How daytona proves §1**: which files, environment variables and daemon
  endpoints of its guest a run on Daytona inspects.
- **A `Definition.check` rule for `accountInGuest`**, as `inmachine.go`
  has for `inMachine`, that holds it a privileged boolean defaulting to
  false. `Privileged` alone is advisory.
- Where §2's check sits among `Create`'s undos, and the refusal's wording.

**Amended 2026-12-23, while delivering #374: what `accountInGuest` changes on
boxd besides the fence.** ADR 26-12-17-180 §5, as delivered, fences a boxd VM
on a network with its target, and boxd connects no isolated machine to another
isolated one. Three rules follow that §5 and §6 above do not state.

- **A fence's target on boxd is made with `accountInGuest`.** A driver with its
  default configuration makes fenced VMs, and cannot make the VM they are
  fenced to. The target comes from the base, or from a VM committed from a
  machine that holds the account, because boxd restores a VM committed from an
  isolated machine as isolated.
- **A boxd driver with `accountInGuest` still gives a pool URL**, although it
  reports no `EgressTo`. This is an exception to ADR 26-12-17-180 §3, which
  gives no pool URL where a driver reports no `EgressTo`. The VMs of such a
  driver are the ones another driver fences to, and discobox reads the pool
  machine's pool URL from the driver that makes the pool machine.
- **`Capabilities.InMachine` is true on boxd only with `accountInGuest`** and a
  `member` key, because only such a machine has the metadata adapter (§6).

§11's question about an isolated restore was checked on boxd in fra on
2026-12-23. The restore had no `boxd` CLI, git credential helper, token file of
boxd's, or metadata adapter, and the coding-agent credential files held `{}`.
The org had no GitHub integration and no coding-agent account connected, so
the run does not show what a restore does with a real token of either kind.
The run also did not search `/home/boxd` for a token that the `boxd` CLI or
another tool had cached. A bare driver restores without a further check, which
is a risk this change accepts. [docs/drivers/boxd.md](../drivers/boxd.md)
records what was looked at.

§1 has one more exception that this ADR did not know of. An isolated boxd
machine still mounts the account's coding-agent logins. No run has had an agent
connected to read them
([vm#418](https://github.com/discobox-ai/vm/issues/418)).

## Alternatives rejected

- **A `bare` field that defaults to true.** A Go `bool` cannot tell an
  absent field from false without a pointer, so a configuration written
  without it, or a decode that misses the default, would give every guest
  the account. `accountInGuest` fails closed: absent is bare. It also
  follows `inMachine`, which defaults to off as every way a driver acts as
  its host does.
- **A per-instance opt-out** (`InstanceSpec.Bare` kept, or inverted). The
  choice is a trust choice about the account's key, so it belongs to
  whoever holds the key and sets the driver's configuration. A caller of
  the engine, or a holder of an issued key on the served wire, must not be
  able to make it.
- **Keep `Capabilities.Bare` with `BareNever` for an unproven driver.**
  A machine is what a caller holds, and §4 says per machine whether it may
  hold the account, which covers boxd's old machines as well as daytona's.
  A capability beside it would say the same thing twice.
- **Name daytona an exception to §1 in prose alone.** discobox decides
  from what disco-vm reports, never from a driver's name (ADR
  26-11-17-311's context), so an exception nothing reports is invisible to
  it.
- **Keep `Instance.Bare`, true on every bare machine.** Every driver would
  have to set it, and one that forgot would report a bare machine as
  holding the account. A new driver is safer starting from "may hold" and
  clearing it with proof.
- **Refuse an isolated restore under `accountInGuest`.** The machine is
  bare, which is never worse, and it says so. Refusing would only stop a
  committed bare VM from being restored by the other driver of a pool.
- **The embedder reads `AccountInGuest` after a fenced create, and
  destroys the machine.** A machine that holds the account would be made,
  billed and run before anyone looked, and every embedder would have to
  remember the check. A fence capability the driver withholds refuses it
  before any machine exists, in disco-vm, for every caller.
- **Allow a fence with `accountInGuest` and document the gap.** The fence
  says a box reaches one instance and nothing else. A machine on the
  default network reaches every other one there, and the caller would not
  see it.
- **Drop §2's check, since boxd documents the restore.** Every machine of
  a bare driver rests on boxd keeping that promise. One `GetVm` the driver
  already makes keeps a broken promise from passing unseen.
- **Refuse to start a machine made before this change.** A pool's existing
  machines would stop working on the day disco-vm is updated. The embedder
  reads `AccountInGuest` and replaces them on its own schedule.
- **Fold this into ADR 26-12-17-180**, as the triage allowed. That ADR
  already rewrites the fence, the networks and the pool URL across every
  driver. This decision adds a privileged admin setting with its own trust
  choice, and a separate ADR keeps that choice in front of its reviewer.

## Consequences

- **boxd's behavior changes.** A boxd machine made after this change has
  no boxd CLI, git credentials, integrations or default network unless its
  driver has `accountInGuest`. `disco-vm create` on boxd without `--bare`
  used to give all of them.
- **The seam shrinks.** `Capabilities`, `InstanceSpec`, the engine's
  `CreateOptions`, the served request and the CLI each lose a field.
  `Instance` swaps `Bare` for `AccountInGuest`. boxd gains one privileged
  configuration field. Every driver, fake, `machinetest`, `internal/e2e`,
  the served protocol and the CLI change in one PR, with the `DESIGN.md` and
  `REVIEW.md` files named in §10.
- **boxd's tests that pass `Bare: true`** (`keys_test.go`, `boxd_test.go`,
  `service_test.go`, `service_integration_test.go`) pass nothing, and gain
  the cases of §§2, 3 and 5.
- **discobox changes with its pin**, at the places named in the Context:
  - `PoolFencing` stops requiring `Capabilities.Bare.Strips()`, since a
    driver that reports a fence makes only bare machines (§5), and
    `createOptions` stops passing `Bare`.
  - The server's `stripped` check reads `AccountInGuest`, and
    `hostCredential`'s `MachineToken` comes from the server's own driver
    configuration instead of `BareStrip`.
  - The server sets `accountInGuest` on its own boxd engine, which makes
    the pool machine, and keeps it out of the configuration it copies into
    the pool machine's bootstrap, as it handles `inMachine`. If it leaked
    there, every box's create would be refused by §5, so the mistake fails
    closed.
- **daytona's fences go until a run clears §4** (§5), which ADR
  26-12-17-180 §7 already takes from it for boxes.
- **#368's Boat driver** sets `AccountInGuest` and reports no fence until
  proven (§§4 and 5), and
  whichever of the two lands second drops its `Bare` handling.
