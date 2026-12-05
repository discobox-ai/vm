# daytona driver (any host, Linux guest in Daytona's cloud)

**Scope:** `pkg/machine/daytona`. No agent of disco-vm's runs in a daytona
guest: its operations (`machine.Guest`) are command lines over Daytona's
toolbox sessions.

**Done means:**

1. `machinetest.Run` passes against Daytona itself: `TestConformance` with
   `DAYTONA_API_KEY` and `DAYTONA_REGION` set (`go tool task
   test:daytona`), and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=daytona`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: a first version. The conformance suite passes against Daytona
itself on container sandboxes, commit included, and so does `internal/e2e`,
but for an intermittent failure in its setup that isn't understood yet
(Dec 4, 2026; DESIGN.md); pause, URLs, the egress fence and issued keys are
not done yet. See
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
| `DISCO_VM_BASE` | | no | A Daytona snapshot of a container, by name. Empty is Daytona's default snapshot. |
| `DAYTONA_BASE_URL` | `--daytona-base-url` | no | Another API in place of Daytona's, for a test. It is sent the key. |

`test:daytona` checks the key and the region before it runs, and
`TestConformance` skips unless both are set.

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

A VM is a **container** sandbox (ADR 26-12-03-271), made from a Daytona
snapshot of a container (the driver's base, `$DISCO_VM_BASE`), or from
Daytona's default snapshot (`daytonaio/sandbox`) where the base is empty. A
snapshot of another class (a Linux VM, Windows) is refused. It is made in a
region (`target`, the configuration's `region`: `--daytona-region`,
`$DAYTONA_REGION`, required), with labels. Its size is its snapshot's:
Daytona refuses CPUs or memory on a create from a snapshot, so a size given
to `create` is ignored. A container doesn't pause, and runs no systemd.
A test points the driver at another API with the configuration's `baseUrl`
(`--daytona-base-url`, `$DAYTONA_BASE_URL`), which is sent the key, so it is
`https`, or `http` to a loopback address.

Exec's output is for text. Daytona's toolbox marks stdout and stderr in its
output stream with the bytes `01 01 01` and `02 02 02`, so binary output
that holds either run is cut wrongly. Copy files out with `disco-vm cp`,
which carries any bytes, not with `exec ... cat`.

These facts are from Daytona's documents, read 2026-12-03 and 04. What has
been seen on Daytona itself is in
[pkg/machine/daytona/DESIGN.md](../../pkg/machine/daytona/DESIGN.md).
