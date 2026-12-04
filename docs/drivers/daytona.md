# daytona driver (any host, Linux guest in Daytona's cloud)

**Scope:** `pkg/machine/daytona`. No agent of disco-vm's runs in a daytona
guest: its operations (`machine.Guest`) are command lines over Daytona's
toolbox sessions.

**Done means:**

1. `machinetest.Run` passes against Daytona itself: `TestConformance` with
   `DAYTONA_API_KEY`, `DAYTONA_REGION` and `DISCO_VM_BASE` set (`go tool
   task test:daytona`), and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=daytona`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: a first version, not yet run against Daytona. See
[pkg/machine/daytona/DESIGN.md](../../pkg/machine/daytona/DESIGN.md) for what
it does and what is not done yet, and the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table.

## Environment

The command line and `go tool task test:daytona` read these. A program that
embeds the driver passes the same values in `machine.Config` instead (ADR
26-11-11-215).

| Variable | Flag | Required | What it is |
|---|---|---|---|
| `DAYTONA_API_KEY` | | yes | A Daytona API key, sent as a bearer token. Never commit it. |
| `DAYTONA_REGION` | `--daytona-region` | yes | Where sandboxes are made: `us` or `eu`. |
| `DISCO_VM_BASE` | | for a fresh VM | A Daytona snapshot of a Linux VM with systemd, available in `DAYTONA_REGION`. With none, a fresh VM is refused. |
| `DAYTONA_BASE_URL` | `--daytona-base-url` | no | Another API in place of Daytona's, for a test. It is sent the key. |

`test:daytona` checks the first three before it runs, and `TestConformance`
skips unless all three are set.

Make the base yourself: a snapshot of class `linux-vm`, available in the
driver's region (`POST /api/snapshots` with `sandboxClass: linux-vm` and
`regionId`, which needs a key that may write snapshots). Daytona's shared VM
snapshots (`daytona-vm` and its sizes) were refused as "not available in
region" in every region tried on Dec 4, 2026, and a VM snapshot of the
organization's own was refused for want of VM runners in its regions: the
organization needs Daytona to give it Linux VM runners first.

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
