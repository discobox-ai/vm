# 26-12-17-886 — Every machine is bare, and a boxd driver configured to gives its machines the account

- **Status**: Proposed (would supersede in part, since it has shipped:
  26-11-17-311 §1's `Bare` half, `Capabilities.Bare`, `BareReach`,
  `InstanceSpec.Bare` and `Instance.Bare`; §5's bare conformance check; and
  §6's `FieldBare`)
- **Date**: 2026-12-17
- **Issue**: #374, which depends on #373
- **Relates to**: 26-11-17-311 (the fence at a provider's edge),
  26-11-11-215 and 26-11-12-461 (a driver declares its configuration and
  its privileged fields), and #373's ADR, which removes `Networks` and
  replaces the egress allowlist with a fence to one instance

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
  (`Create`). boxd's `isolated` removes the in-VM boxd CLI and its token,
  the git credential helper, the integrations, the default network and its
  peers, and the metadata adapter on the default gateway
  (`docs/drivers/boxd.md`, "A bare machine, and networks", and "Keys").
  `isolated` is immutable, and a restore from a snapshot of an isolated
  machine is isolated. `Instance.Bare` is `GetIsolated()`
  (`pkg/machine/boxd/store.go`).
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
  (`pkg/machine/daytona/DESIGN.md`, "Bare").
- **The wire and the CLI carry it.** `served.FieldBare` and the request's
  `Bare` (`pkg/machine/served/served.go`), the server's capability
  narrowing (`server.go`), and the client's `Bare` that skips a
  `BareAlways` driver (`client.go`). The flag is `create --bare`
  (`internal/cli/instances.go`). `machinetest` has a bare check
  (`machinetest.go`), and `pkg/machine/drivers` checks that a driver which
  cannot strip refuses it (`refusals_test.go`).
- **boxd's `isolated` also changes networking.** An isolated machine is on
  no default network and peers only with non-isolated machines on the
  networks it names. boxd's restore takes no networks, so the driver
  refuses networks on a restore that is not bare and sets them with
  `SetVmNetworks` afterwards (`boxd.go`, `Create`). A strict pool URL with
  ingress off and no networks is refused, because peers reach such a
  machine at its ingress URL alone. #373 removes `Networks`, the pool URL
  and that restore case. Until it does, a caller that uses `Networks` on
  boxd depends on a non-isolated peer, so this change has to come after it.
- **In-machine auth needs a machine that is not isolated.** boxd's
  privileged `inMachine` setting (`pkg/machine/boxd/config.go`,
  `vmtoken.go`) authenticates the driver as the boxd machine it runs on,
  through the metadata adapter on the default gateway. An isolated machine
  has no adapter, and its calls fail with "no credentials". The token is
  the machine owner's `member` credential, and it reaches every machine of
  the owner's in the org. ADR 26-12-07-520's context records that discobox
  picks in-machine auth for a pool's host on boxd.
- **A driver's configuration is the admin's.** Each driver declares its
  fields in its `Definition` (ADR 26-11-11-215). A `Privileged` field
  (`pkg/machine/config.go`) is one an embedder lets no one set who could not
  be handed the key and the host. boxd's are `addr`, `tokenUrl` and
  `inMachine` (`pkg/machine/config_test.go`, `TestPrivileged`). A boolean
  field such as `inMachine` defaults to off, and `pkg/machine/REVIEW.md`
  says every way a driver acts as its host does.

## Decision

### 1. Bare is the contract of every machine, not a request

Every machine a driver makes holds nothing of its provider's account: no
credential of the account, no in-guest tool that acts as it, no integration
it set up, and no peer on a default network of the account's. That is
`BareReach`'s definition today, and it moves to the doc of
`machine.Driver.Create` as a rule every driver keeps. §3 is the one way
out, and it is a driver's configuration, never a caller's request.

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

### 2. boxd creates every machine isolated

With its default configuration, boxd sets `Isolated: true` on every
`CreateVm` and every `CreateVmFromSnapshot`.

A restore of a snapshot taken from a machine that was not isolated may come
back not isolated. The driver checks: once a restore is made, it reads the
machine's `isolated`. If the driver is bare and the machine is not
isolated, it destroys the machine and refuses the create with
`ErrUnsupported`, naming the committed VM as one made from a machine that
held the account. A caller that needs it creates a fresh VM instead, or
uses a driver configured as §3 says.

### 3. boxd's `accountInGuest` gives its machines the account

boxd's `Config` gains one field:

```go
// AccountInGuest makes every machine the driver creates without boxd's
// isolated: it holds the account as boxd gives it, the in-VM CLI and its
// token, the git credential helper, the integrations, the default network
// and its peers, and the metadata adapter that mints the owner's token.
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
- **Off, the default, every machine is bare** (§2). On, both creates pass
  `Isolated: false`, and a restore is not checked.

### 4. `Instance.AccountInGuest` reports a machine that holds the account

`Instance.Bare` becomes `Instance.AccountInGuest bool`
(`json:"accountInGuest,omitempty"`): the provider reports that the machine
holds something of the account. boxd sets it to `!GetIsolated()` for a
machine, and for a committed VM where boxd reports the snapshot's
isolation. Every other driver leaves it false. It is carried on the wire
in `Instance`'s JSON, and `disco-vm inspect`, which prints that JSON, shows
it.

The zero value is the contract. A driver that never sets the field is
claiming nothing beyond §1, which every driver claims anyway.

### 5. A fenced create needs a bare machine

A boxd driver with `accountInGuest` refuses a create that asks for an
egress fence, with `ErrUnsupported`. A machine that is not isolated peers
on the default network and holds the metadata adapter, and neither passes
through boxd's egress allowlist, so the fence's promise would not hold. The
fence is the one #373's ADR defines, a box that reaches one instance and
nothing else.

So a box, which is fenced, is always made by a bare driver. A pool machine,
whose egress is open, may be made by a driver with `accountInGuest` when
the admin chooses.

### 6. In-machine auth runs on a machine made with `accountInGuest`

A disco-vm boxd driver that authenticates with `inMachine` needs the
metadata adapter, which only a machine that is not isolated has. So a
machine meant to run such a driver is made by a boxd driver with
`accountInGuest`. Made by a bare driver, its in-machine calls fail with "no
credentials", as on an isolated machine today. `inMachine`'s description
and `docs/drivers/boxd.md` say so.

### 7. Machines made before this change keep working

A boxd machine created before this change without `isolated` keeps its
account. The driver reports it with `AccountInGuest`, starts and stops it,
and never destroys it on its own. The embedder sees the field and replaces
the machine when it chooses. Restoring a committed VM made from such a
machine is §2's case.

### 8. It lands after #373

The implementing PR merges after #373's implementation. By then
`InstanceSpec.Networks`, `SetVmNetworks`, the restore case that refuses
networks on a machine that is not bare, and the strict pool URL check in
boxd's `Create` are gone, so this change touches none of them. If any is
still there, this waits.

### 9. Docs and the proof table follow

- `DESIGN.md`'s proof table loses the row "a bare machine and networks at
  create". #373 removes its networks half. It gains a row: every machine
  holds nothing of the account, and boxd's `accountInGuest` gives it back
  and refuses a fence. boxd's column holds the fake API (both creates
  isolated by default, a restore that comes back not isolated destroyed and
  refused, `accountInGuest` creating machines that are not isolated and
  refusing a fence) and a run on boxd itself. archil's column keeps its
  proof from Archil itself. fake, hcs, vz, docker and libkrun are `n/a` (no
  account to give). daytona's is ⬜ until a run on Daytona shows its guest
  holds no credential of the account.
- `pkg/machine/DESIGN.md` drops the bare column of its capability table
  and the `Bare` paragraph. `pkg/machine/boxd/DESIGN.md`,
  `pkg/machine/archil/DESIGN.md`, `pkg/machine/daytona/DESIGN.md`,
  `pkg/machine/served/DESIGN.md`, `pkg/engine/DESIGN.md` and
  `pkg/machine/docker/REVIEW.md` lose their `Bare` lines.
- `docs/drivers/boxd.md` replaces "A bare machine, and networks" with a
  section on `isolated` and `accountInGuest`. It says that `isolated` is
  immutable, that a restore inherits it, and what §2 does with a restore
  that comes back not isolated. `docs/drivers/archil.md`'s bare row says
  every machine is bare, as every driver's is.

### 10. Left to implementation

- **Whether boxd makes a restore isolated** when asked with `Isolated: true`
  of a snapshot whose machine was not. boxd's fake API assumes it does
  (`fakeapi_test.go`), and the issue assumes it does not. Check it on boxd
  itself. §2 checks either way, so the answer changes only
  `docs/drivers/boxd.md`.
- **Whether `ListSnapshots` or `GetSnapshot` reports a snapshot's
  isolation**, so a committed VM can report `AccountInGuest`. If not, a
  committed VM reports false, and §2 still catches its restore.
- **How daytona proves §1**: which files, environment variables and daemon
  endpoints of its guest a run on Daytona inspects. If its guest holds a
  credential of the account, file an issue to strip it.
- **Whether discobox uses** the in-guest boxd CLI, git credentials or
  integrations in any machine, and whether its pool host on boxd still uses
  `inMachine`. Neither could be checked from this repository. A machine
  that needs them is made by a driver with `accountInGuest` (§§3, 6), and a
  box never is (§5).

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
- **Keep `Capabilities.Bare` with every driver at `BareAlways`.** A field
  with one value tells a caller nothing.
- **Keep `Instance.Bare`, true on every machine.** Every driver would have
  to set it, and one that forgot would report a bare machine as holding the
  account. `AccountInGuest` is false wherever no driver sets it, which is
  the contract.
- **Allow a fence with `accountInGuest` and document the gap.** The fence
  says a box reaches one instance and nothing else. A machine on the
  default network with the metadata adapter reaches more, and the caller
  would not see it.
- **Accept a restore that comes back not isolated.** A bare driver would
  then make a machine that holds the account, with nothing to say so but
  the field. Refusing keeps §1 true.
- **Refuse to start a machine made before this change.** A pool's existing
  machines would stop working on the day disco-vm is updated. The embedder
  reads `AccountInGuest` and replaces them on its own schedule.
- **Fold this into #373's ADR**, as the triage allowed. #373's ADR already
  rewrites the fence, the networks and the pool URL across every driver.
  This decision adds a privileged admin setting with its own trust choice,
  and a separate ADR keeps that choice in front of its reviewer.

## Consequences

- **boxd's behavior changes.** A boxd machine made after this change has
  no boxd CLI, git credentials, integrations or default network unless the
  admin sets `accountInGuest`. `disco-vm create` on boxd without `--bare`
  used to give all of them.
- **The seam shrinks.** `Capabilities`, `InstanceSpec`, the engine's
  `CreateOptions`, the served request and the CLI each lose a field.
  `Instance` swaps `Bare` for `AccountInGuest`. boxd gains one privileged
  configuration field. Every driver, fake, `machinetest`, `internal/e2e`,
  the served protocol and the CLI change in one PR, with the `DESIGN.md` and
  `REVIEW.md` files named in §9.
- **boxd's tests that pass `Bare: true`** (`keys_test.go`, `boxd_test.go`,
  `service_test.go`, `service_integration_test.go`) pass nothing, and gain
  the `accountInGuest` cases of §§2, 3 and 5.
- **An embedder with both kinds of machine on boxd** opens two drivers, one
  bare for boxes and one with `accountInGuest` for the machines that need
  the account or in-machine auth.
- **#368's Boat driver** declares no bare support and adds a column to the
  bare row. Whichever of the two lands second drops its `Bare` handling and
  fills the new row.
- discobox moves its pin, and stops passing `Bare` and reading
  `Capabilities.Bare`.
