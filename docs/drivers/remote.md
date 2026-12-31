# Remote drivers (any host, VMs in a provider's cloud)

**Scope:** what boxd, archil, and daytona share: drivers whose VMs run in a
provider's cloud, behind its API, so the host runs no hypervisor and any
host OS will do (ADR 26-11-03-676). Each driver's own page says what its
provider is and what it does:
[boxd.md](boxd.md), [archil.md](archil.md), [daytona.md](daytona.md).

## Choosing one

| Flag | Environment | What it is |
|---|---|---|
| `--driver` | `DISCO_VM_DRIVER` | The driver, such as `boxd`, `archil`, or `daytona`. `disco-vm drivers` lists those in the build. |
| `--pool` | `DISCO_VM_POOL` | The pool, which scopes every VM and everything the driver makes for it: its resources are named `dvm-<pool>--<name>`. Default `default`. |
| | `DISCO_VM_BASE` | What a fresh VM starts from (`machine.Config.Base`): an image of the provider's, or an OCI image where the driver takes one. Empty is the provider's default. |
| `--debug` | `DISCO_VM_DEBUG` | One line on stderr for every call to the provider's API, and how long it took. |

## Configuration

Each driver declares its configuration (`machine.Definition`, ADR
26-11-11-215): a region, which every remote driver requires, so where a VM
is billed is never a default that changed, and fields for a test, such as
another API's URL. The command line reads each field from its environment
variable, or from its flag, `--<driver>-<field>` (`disco-vm
--help=archil` lists them), or reads the whole configuration as JSON from
`--driver-config`, and then no environment variable. The driver itself never
reads the environment.

A field marked privileged, such as a base URL, is sent the key, so a
program that embeds the engine shouldn't take it from someone it doesn't
trust.

## Keys

The provider's key is a secret of the driver's (`machine.SecretField`): the
command line takes it from the driver's variable (`BOXD_API_KEY` or
`BOXD_TOKEN`, `ARCHIL_API_KEY`, `DAYTONA_API_KEY`), and a program that
embeds the engine gives a `machine.KeySource` instead
(`machine.Config.Keys`), asked on each call.
The definition says where each key is sent (`machine.SecretSends`): which
hosts, which paths, in which header. A driver sends it nowhere else, and
each driver's tests hold it to that. Never commit a key, nor put one in a
GitHub secret: the provider runs below are run where the key is held.

## No fact about a VM is kept on the host

A remote driver keeps every fact about a VM in its provider: names,
labels, and what the API reports (ADR 26-10-23-417). Every host with the
key and the pool sees the same VMs, and a host can be thrown away.

The command line keeps one thing for a remote driver: the token that boxd
exchanges an API key for. Without it, each command would exchange the key
again, and boxd allows 30 exchanges a minute from one address. The token is in
`cache/cli/tokens` under `--root` (or `$DISCO_VM_ROOT`, or the per-OS data
directory), in a file that only the user who ran the command can open, for at
most the hour the token lives. The API key is never written. When the
directory can't be kept private, the command line warns and keeps the token in
memory. A program that embeds the engine writes no file, unless it gives a
`machine.TokenCache` that does ([Embedding](#embedding)).

## The account is shared

Many hosts and pools use one provider workspace, beside whatever else it
holds. A remote driver makes, lists and removes only what carries its
pool's labels (`ai.discobox.vm.pool`, and `ai.discobox.vm.region` where it
has one), named `dvm-<pool>--<name>`; it finds something by that name alone
only where the provider labels nothing for the call that made it. It
changes no account-wide setting.

## Embedding

A program that embeds the engine builds the driver with `machine.New`, and
a `machine.Config`: `Pool`, `Base`, `Keys`, and `DriverConfig`, the
configuration's JSON; `Dial`, a dialer every connection to the provider goes
through; and `RootCAs`, what it trusts in place of the system's roots. A
program whose processes share an API key can also give `Tokens`, a
`machine.TokenCache` they share. Without it, each driver exchanges the key
once an hour and keeps the token in memory.

## Running against the real provider

Each remote driver has a task that runs its conformance suite
(`TestConformance`, in pool `conformance`) and `internal/e2e` (in pool
`e2e`, or `DISCO_VM_E2E_POOL`'s) against the provider itself, from any host.
They make billable VMs and remove them. CI doesn't run them, since it holds
no key; they are for a scheduled run where the key is held.

| Task | Needs | Optional |
|---|---|---|
| `go tool task test:boxd` | `BOXD_API_KEY` (or `BOXD_TOKEN`), `BOXD_REGION` | `DISCO_VM_BOXD_FROM`, `DISCO_VM_E2E_IMAGE` |
| `go tool task test:archil` | `ARCHIL_API_KEY`, `ARCHIL_REGION`, `DISCO_VM_ARCHIL_IMAGE` (a base with systemd and curl, such as `ghcr.io/discobox-ai/discobox-sandbox-base:v0.19.5`) | `DISCO_VM_E2E_IMAGE` |
| `go tool task test:daytona` | `DAYTONA_API_KEY`, `DAYTONA_REGION`, `DISCO_VM_BASE` (a base with systemd) | `DISCO_VM_E2E_IMAGE` |

`DISCO_VM_BOXD_FROM` names a committed VM in pool `conformance`. Make it with
`BOXD_ACCOUNT_IN_GUEST=true`, because the suite restores its fence targets
from it, and boxd restores a VM committed from an isolated one as isolated.

Each task checks what it needs before it runs, and its comment in
`Taskfile.yml` says what each variable is. A run cleans up after itself:
`TestConformance` fails if it left anything, while `internal/e2e` sweeps
its pool but doesn't fail on leftovers. One that is interrupted can leave VMs in those
pools, named for the run (`conformance-<hex>`, `e2e`'s by test): list them
with `disco-vm --driver <driver> --pool conformance ls -a`, and the same for
`e2e`, and remove them with `rm -f`, only the names of your run in
`conformance`: another host's may be running beside it. `internal/e2e`
removes every VM of its pool, so these tasks are run in a workspace no one
else runs them in at the time, or with `DISCO_VM_E2E_POOL` set to a pool of
their own; `test:driver` gives each run one, `e2e-<hex>`.

## Adding one

A new remote driver needs a brief in `docs/drivers`, a definition whose
secret says where its key is sent, a fake of its provider's API for
`TestConformanceFakeAPI` in CI, a `TestConformance` that skips without a key,
a `test:<driver>` task, and a row here and in the root `DESIGN.md`'s proof
table. The skill in `.agents/skills/new-driver` walks through writing one,
and `go tool task test:driver DRIVER=<driver>` runs the harness it is held
to, with `go tool task ci`, each stage counting only the driver's own tests: offline, its
registration (what `TestEveryRemoteDriverIsRegisteredEverywhere` checks is
marked in the skill's `registration.md`), its refusals, its entries in
`pkg/machine`'s definition tables, and its fake API; with `LIVE=1` and its
key, the conformance suite and `internal/e2e` against the provider too.
`internal/e2e` takes a driver with no case of its own only with
`DISCO_VM_E2E_REMOTE=1`, and holds it to the remote drivers' checks.

A remote provider hands back a machine running, so its driver's `Create`
is asked to start it (`spec.Start`). Once `Create` or `Start` returns, the
VM must read running and attach for any caller, with no retry (see `Start`
in `pkg/machine/machine.go`). Providers schedule a machine before they boot
it, and their reads can lag their own start: Daytona answered a sandbox
`assigned` a moment after it had answered it `running`. Wait those out on the
provider's state, never with a sleep, and give the fake the same lag, as
daytona's does (`staleStarts`), so the suite's `staysRunning` reads catch a
driver that doesn't.
