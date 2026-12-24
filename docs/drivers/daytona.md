# daytona driver (any host, Linux guest in Daytona's cloud)

**Scope:** `pkg/machine/daytona`. No agent of disco-vm's runs in a daytona
guest: its operations (`machine.Guest`) are processes of Daytona's toolbox,
each entering the guest's systemd.

**Done means:**

1. `machinetest.Run` passes against Daytona itself: `TestConformance` with
   `DAYTONA_API_KEY`, `DAYTONA_REGION`, and `DISCO_VM_BASE` set (`go tool
   task test:daytona`), and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=daytona`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: rewritten on Daytona's v2 platform on Dec 5, 2026, where every Linux
sandbox is a Firecracker VM: systemd runs as on archil, and pause and
credentialed URLs are done. A VM cannot be fenced to another. A list reports no fence; a lookup of one VM reports an older release's. The conformance suite and
`internal/e2e` pass against Daytona itself (Dec 5, 2026). See
[pkg/machine/daytona/DESIGN.md](../../pkg/machine/daytona/DESIGN.md) for what
it does, what was seen on Daytona, and what is not done, and the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table.

## Environment

The command line and `go tool task test:daytona` read these. A program that
embeds the driver passes the same values in `machine.Config` instead (ADR
26-11-11-215).

| Variable | Flag | Required | What it is |
|---|---|---|---|
| `DAYTONA_API_KEY` | | yes | A Daytona project API key with the sandboxes and images permissions, sent as a bearer token to Daytona's API alone. Never commit it. |
| `DAYTONA_REGION` | `--daytona-region` | yes | Where sandboxes are made: a Daytona region such as `us-east`, `us`, or `earth` (anywhere). `GET /regions` lists them. |
| `DISCO_VM_BASE` | | no | The public OCI image a fresh VM runs, such as `debian:sid` or discobox's sandbox base, pulled into the project once. Empty is Daytona's default image. |
| `DAYTONA_BASE_URL` | `--daytona-base-url` | no | Another API in place of Daytona's, for a test. It is sent the key. |

`test:daytona` checks the key, the region, and the base before it runs,
and `TestConformance` skips unless the key and the region are set. A run of the whole suite takes
tens of minutes: every create, commit, and destroy waits for Daytona's
listing to catch up.

## What Daytona is

Daytona (https://daytona.com, docs at https://www.daytona.com/docs, index at
https://www.daytona.com/llms.txt) has two platforms. Its v2 platform, which
the driver calls, is a REST API at `https://api.daytona.com`, authenticated
with a project API key as a bearer token; on it every Linux sandbox is a
Firecracker microVM with its own kernel. Its v0 platform (`app.daytona.io`)
runs containers unless the organization has Linux VM runners, and the
driver doesn't call it. A key made in an organization's default project is
copied to v0 too, unless that is turned off.

A VM is a **persistent sandbox** (ADR 26-12-03-271), made from the driver's
base, an OCI image Daytona pulls into the project (`POST /images`), sized as
asked, labeled with its pool and its name. Its PID 1 is Daytona's agent, so
the driver runs systemd in namespaces of its own, as on archil, and installs
it with apt where the base has none. Each sandbox has an in-guest API, the
toolbox, at a URL Daytona gives per region, which runs processes and serves
files; the driver calls it with a token minted for that sandbox, never with
the key.

Daytona pauses a running VM after 24 h, its plan's longest timeout; `start`
resumes it. `--egress-to` is refused: a VM's URL changes each time it is
asked for, so Daytona's network policy has no lasting host to allow. A VM's service is reached at a signed preview URL, which `url` gives: the URL
itself holds the token and is the secret, in its hostname, and lasts an hour.
A program that holds one driver gets a URL a little shorter, never under 50
minutes, where two of its calls for a VM would get the same one. Separate
drivers, as two `disco-vm url` commands are, get the same URL when they ask
within one second.
No one URL can be revoked.

A test points the driver at another API with the configuration's `baseUrl`
(`--daytona-base-url`, `$DAYTONA_BASE_URL`), which is sent the key, so it is
`https`, or `http` to a loopback address.

These facts are from Daytona's documents and from Daytona itself, read and
seen on 2026-12-05. The details are in
[pkg/machine/daytona/DESIGN.md](../../pkg/machine/daytona/DESIGN.md).
