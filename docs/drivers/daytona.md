# daytona driver (any host, Linux guest in Daytona's cloud)

**Scope:** `pkg/machine/daytona`. No agent of disco-vm's runs in a daytona
guest: its operations (`machine.Guest`) are command lines over Daytona's
toolbox sessions.

**Done means:**

1. `machinetest.Run` passes against Daytona itself: `TestConformance` with
   `DAYTONA_API_KEY` and `DAYTONA_REGION` set (`go tool task test:daytona`),
   and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=daytona`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: a first version, not yet run against Daytona. See
[pkg/machine/daytona/DESIGN.md](../../pkg/machine/daytona/DESIGN.md) for what
it does and what is not done yet, and the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table.

## What Daytona is

Daytona (https://daytona.io, docs at https://www.daytona.io/docs) runs
sandboxes of three classes: containers (the default), Linux VMs, and
Windows. Its control plane is a REST API (`https://app.daytona.io/api`),
authenticated with an API key (`DAYTONA_API_KEY`) as a bearer token; an
OpenAPI document describes it (`https://www.daytona.io/docs/openapi.json`).
Each sandbox has an in-guest API, the toolbox, at the proxy URL Daytona
reports for it, with its own OpenAPI document
(`https://www.daytona.io/docs/toolbox-openapi.json`): sessions that run
commands, a PTY API, and file upload and download.

A sandbox is made from a Daytona snapshot (the driver's base,
`$DISCO_VM_BASE`), which must be one of a Linux VM with systemd. With no
base a fresh VM is refused, since Daytona's default snapshot is a
container. It is made in a region
(`target`, the configuration's `region`: `--daytona-region`,
`$DAYTONA_REGION`, required), with labels, CPUs, memory, and disk. Linux VM
sandboxes can also pause with their memory kept and fork; containers can't.
A test points the driver at another API with the configuration's `baseUrl`
(`--daytona-base-url`, `$DAYTONA_BASE_URL`), which is sent the key, so it is
`https`, or `http` to a loopback address.

Exec's output is for text. Daytona's toolbox marks stdout and stderr in its
output stream with the bytes `01 01 01` and `02 02 02`, so binary output
that holds either run is cut wrongly. Copy files out with `disco-vm cp`,
which carries any bytes, not with `exec ... cat`.

These facts are from Daytona's documents, read 2026-12-03, and are not yet
seen on Daytona itself.
