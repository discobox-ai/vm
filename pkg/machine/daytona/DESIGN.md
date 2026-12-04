# pkg/machine/daytona

A VM is the sandbox its labels name, and the guest is reached through the
toolbox's sessions. See [docs/drivers/daytona.md](../../../docs/drivers/daytona.md).

Daytona's sandboxes sit behind a REST API (`https://app.daytona.io/api`,
its OpenAPI document), with an in-guest API per sandbox, the toolbox, at the
proxy URL Daytona reports for it (`toolboxProxyUrl`). The driver calls both
with a client written from the OpenAPI documents, not Daytona's SDK. It has
no agent in the guest and nothing on the host.

This is a first version. It has not run against Daytona: only against the
fake in `daytona_test.go` and `fakeguest_test.go`, whose sandboxes run
their commands on the host, which the conformance suite passes
(`TestConformanceFakeAPI`, every subtest this version's capabilities
reach).

- **A driver makes its sandboxes in one region**, its configuration's
  `region`, Daytona's `target` (`us`, `eu`), which is required, as archil's
  and boxd's are. The region does not scope a pool: Daytona's API and its
  sandbox names are the organization's, so a pool lists its VMs wherever
  they are.
- **A VM is the sandbox labeled with its pool and its name**
  (`ai.discobox.vm.pool`, `ai.discobox.vm.instance`; `names.go`), named
  `dvm-<pool>--<name>` when it is made, so a second create of the name is
  refused (409, `machine.ErrExists`). Listing filters by the pool's label.
- **A fresh VM** is a sandbox of `Config.Base`, a Daytona snapshot named in
  Daytona, or of Daytona's default snapshot, at the spec's CPUs and memory
  (whole GiB, rounded up). Daytona starts what it makes, so a create not
  asked to start stops the sandbox again; one that fails after the sandbox
  is made deletes it. Every sandbox is made with auto-stop off
  (`autoStopInterval: 0`, against Daytona's default of 15 minutes),
  auto-delete off (`-1`), and `public: false`.
- **Power is Daytona's.** `started` reads running, `paused` and `pausing`
  read paused, which Start resumes; anything else reads stopped. Kill is a
  forced stop (SIGKILL); Shutdown runs `sync` and then a stop. A machine's
  watch reads the sandbox until it is no longer running, and gives it up
  after a minute of Daytona not answering.
- **The guest's operations are toolbox sessions** (`guest.go`): one session
  per process, the command started with `runAsync` and read until it has an
  exit code, then its output. The command line is boxd's: `sudo -n -H -u
  USER -- env -C DIR -- K=V... ARGV...`, every word quoted, reading its
  stdin from a guest file.
- **Stdin is staged, and a command starts once it is closed.** What a
  caller writes is uploaded to `/var/tmp/dvm-stdin-*` as it is written;
  `CloseStdin` starts the command reading it (or `/dev/null` where nothing
  was written), and `Close` removes it. `machine.Run` always closes stdin,
  so every caller through it gets its input, but a command sees none of it
  until all of it has come, which an interactive program fed a line at a
  time can't use. The toolbox's own input call (`.../command/{id}/input`)
  takes text, and its documents give no end of input. Copies are a tar file in the guest's `/var/tmp`, uploaded and
  extracted, or made and downloaded, since the toolbox takes no binary
  stdin. Info is `uname -m` and `hostname`.
- **The key goes only where the definition's sends say**: the API below
  `/api/`, and the toolbox below `https://proxy.app.daytona.io/toolbox/`, or
  below `baseUrl`'s `/api/` and `/toolbox/` for a test. A sandbox that
  reports any other toolbox URL is refused, not called
  (`TestTheKeyGoesWhereTheDefinitionSays`).
- **A 502, 503, or 504 is `machine.ErrUnavailable`,** and a 401 or 403
  `machine.ErrUnauthorized`.

## Not done yet

Each is refused or left off in `Capabilities` rather than faked. ADR
[26-12-03-271](../../../docs/adr/26-12-03-271-a-daytona-vm-is-a-sandbox-of-a-linux-vm-snapshot-and-a-commit-is-a-snapshot-of-it.md)
(Proposed) decides which come next and how:

- **Commit and copies.** Planned as boxd's model: a snapshot of the stopped
  sandbox named for the VM (`POST /api/sandbox/{id}/snapshot`), and VMs
  created from it. On Linux VM sandboxes, `fork` is the alternative.
- **Pause.** Daytona pauses only Linux VM sandboxes (`POST .../pause`).
- **Streamed stdin and output, and a terminal.** Output streams over a
  WebSocket (`.../logs?follow=true`) whose framing the OpenAPI document does
  not give; a terminal is the PTY API, also a WebSocket. Both wait on
  reading Daytona's SDK for the framing.
- **The service's URLs.** A preview URL (`https://{port}-{id}.{domain}`) with
  a token in `x-daytona-preview-token`; the token is one per sandbox and
  can't be revoked, which `Service.Credential` does not describe.
- **The egress fence.** `networkBlockAll`, `domainAllowList`, or
  `networkAllowList`, one at a time; per-sandbox rules need Daytona's Tier 3
  or 4, and Daytona's "essential services" are always reachable.

## Not checked against Daytona

Each is read from Daytona's OpenAPI documents, or assumed, and only the
conformance suite against Daytona itself (`go tool task test:daytona`)
will settle it:

- `GET /api/sandbox/{idOrName}` finds a sandbox by its name, and a 404 is
  a name with none; `POST /api/sandbox` answers 409 to a name taken.
- A sandbox's name is at most 63 characters (`maxSandboxName`).
- A command's `exitCode` is absent while it runs.
- The snapshot's user has `sudo` without a password, and its coreutils
  `env -C`: every command runs through them.
- `POST .../start` resumes a paused sandbox.
- A stop of a stopped sandbox is refused with an error, not accepted.
- A toolbox's `toolboxProxyUrl` is `https://proxy.app.daytona.io/toolbox`
  in every region.
