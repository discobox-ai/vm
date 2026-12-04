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
- **A fresh VM** is a sandbox of `Config.Base`, a Daytona snapshot of a
  Linux VM with systemd, named in Daytona, at the spec's CPUs and memory
  (whole GiB, rounded up). Daytona starts what it makes, so a create not
  asked to start stops the sandbox again; one that fails after the sandbox
  is made deletes it. Every sandbox is made with auto-stop off
  (`autoStopInterval: 0`, against Daytona's default of 15 minutes),
  auto-pause off (`autoPauseInterval: 0`, against the 60 minutes a Linux VM
  gets when neither is given), auto-delete off (`-1`), and `public: false`.
- **No base, no fresh VM, and only a Linux VM.** Daytona's default
  snapshot is a container, with no systemd, so a create with no base is
  refused (`machine.ErrUnsupported`, naming the fix) rather than made from
  it. A sandbox whose class (`sandboxClass`) isn't `linux-vm`, or that
  reports none, is deleted and refused, naming its class (ADR 26-12-03-271
  §1).
- **Power is Daytona's.** `started` reads running, `paused` and `pausing`
  read paused, which Start resumes; anything else reads stopped. A start or
  resume already under way is waited for, not asked again. Kill is a
  forced stop (SIGKILL); Shutdown runs `sync` and then a stop. A machine's
  watch reads the sandbox until it is no longer running or moving between
  running states (`unknown` counts as running), and gives it up after a
  minute of Daytona not answering.
- **The guest's operations are toolbox sessions** (`guest.go`): one session
  per process, the command started with `runAsync`. The command line is
  boxd's: `sudo -n -H -u USER -- env -C DIR -- K=V... ARGV...`, every word
  quoted, reading its stdin from a guest file.
- **Every toolbox call names the toolbox release the client is written
  against** (`X-Daytona-SDK-Version: 0.190.0`, `toolboxVersion`). To a
  client that names none, the toolbox records a command's output with
  stdout and stderr merged, and answers its logs as plain text; from
  0.167.0 it answers JSON with the two apart. Logs in plain text fail the
  exec (`TestLogsInPlainTextFail`) rather than pass merged output off as
  stdout.
- **Output streams, and is made whole at the end.** While the command
  runs, `Wait` follows its log over a WebSocket (`.../logs?follow=true`):
  binary messages of the log as written, each run of stdout or stderr after
  a marker (`01 01 01`, `02 02 02`) that may be split across messages
  (`demux`). Meanwhile it reads the command until it has an exit code, then
  gives the stream `followGrace` (3 s) to end, closes it, and writes from
  the command's full logs whatever the stream did not give. Daytona's
  toolbox closes the stream about a second after a command ends, but not
  always (two readers share its end-of-log signal), so the stream alone is
  never trusted to be whole (`TestAStalledStreamLosesNothing`). The logs are
  JSON strings, which carry a byte that isn't UTF-8 only as U+FFFD, so they
  make text whole and nothing else: binary output comes through the stream
  as it is, and a stream that stops early in it fails the exec rather than
  end it with replacements (`REVIEW.md`).
- **Exec's output is for text; files go through `cp`.** The stream marks
  each run of stdout or stderr in-band, with `01 01 01` or `02 02 02`, so
  output that holds either run is split at it as if it were a marker, and
  those three bytes are lost. Text never holds them; binary data may (an
  ELF file can). Daytona's toolbox frames its log that way, so the driver
  can't tell the two apart. `CopyFrom` reads a file through the files API,
  which carries any bytes.
- **Stdin is staged, and a command starts once it is closed.** What a
  caller writes is uploaded to `/var/tmp/dvm-stdin-*` as it is written;
  `CloseStdin` starts the command reading it (or `/dev/null` where nothing
  was written), and `Close` removes it. `machine.Run` always closes stdin,
  so every caller through it gets its input, but a command sees none of it
  until all of it has come, which an interactive program fed a line at a
  time can't use. The toolbox's own input call (`.../command/{id}/input`)
  takes text, and gives no end of input.
- **Copies are a tar file in the guest's `/var/tmp`,** uploaded and
  extracted, or made and downloaded, since the toolbox takes no binary
  stdin. Info is `uname -m` and `hostname`.
- **What is staged touches the guest's disk.** Stdin and a copy's tar sit
  in `/var/tmp` until the command or the copy is done. A copy out's tar is
  made with `umask 077`, so only its owner reads it. Staged stdin and a
  copy in's tar are written by the toolbox's upload, with whatever mode it
  gives them, so another user of the guest may read them meanwhile. A
  directory of the driver's own (mode 0700) would close that, at the cost of
  one more command before each upload; it isn't done.
- **The key goes only where the definition's sends say**: the API below
  `/api/`, and the toolbox below `https://proxy.app.daytona.io/toolbox/`, or
  below `baseUrl`'s `/api/` and `/toolbox/` wherever `baseUrl` is set, even
  to Daytona's own URL. A sandbox that reports any other toolbox URL is
  refused, not called (`TestTheKeyGoesWhereTheDefinitionSays`,
  `TestTheToolboxKeyGoesWhereTheDefinitionSays`).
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
- **The service's URLs.** A preview URL (`https://{port}-{id}.{domain}`)
  answers a token in `x-daytona-preview-token` that is one per sandbox and
  never expires, which 26-11-17-311 §4 refuses. A signed preview URL
  expires and can be expired early, but its secret is in its hostname,
  which `Service.Credential` does not describe (ADR 26-12-03-271 §4).
- **The egress fence.** `networkBlockAll`, `domainAllowList`, or
  `networkAllowList`, one at a time; per-sandbox rules need Daytona's Tier 3
  or 4, and Daytona's "essential services" are always reachable.

## Seen on Daytona

From a first look with a key on Dec 4, 2026, by hand, not yet by the
conformance suite:

- `GET /api/sandbox` answers `{items, nextCursor}`.
- A sandbox reports `sandboxClass`, and its `toolboxProxyUrl` in `us` is
  `https://proxy.app.daytona.io/toolbox`.
- A create with no snapshot makes a `container` sandbox, of
  `daytonaio/sandbox:0.11.0`, which is why the driver refuses no base.
- A delete was answered 200, and the sandbox read 404 at once after.
- Daytona's shared Linux VM snapshots (`daytona-vm`, `daytona-vm-small`,
  `-medium`, `-large`) were refused at create as "not available in region"
  (400) in `us`, `eu` and `us-west-4`, and the driver passes that error on
  and leaves nothing. A `linux-vm` snapshot of the organization's own was
  refused too: "No runners are configured in region 'us' for sandbox
  class 'linux-vm'" (400), the same in `us-west-4`, and `eu` "is not
  available to the organization" (403). An organization runs Linux VMs
  only where Daytona has given it VM runners, which a key can't change.

## Not checked against Daytona

Each is read from Daytona's OpenAPI documents or from its last public
source (v0.190.0, June 2026, after which its development went private), or
assumed. Only the conformance suite against Daytona itself (`go tool task
test:daytona`) will settle it:

- `GET /api/sandbox/{idOrName}` finds a sandbox by its name, and a 404 is
  a name with none; `POST /api/sandbox` answers 409 to a name taken.
- A sandbox's name is at most 63 characters (`maxSandboxName`).
- A sandbox reports its `sandboxClass` (optional in the OpenAPI
  document), and a snapshot of a Linux VM makes a `linux-vm` one.
- The mode the toolbox's upload gives a file (`POST /files/upload-v2`).
- `autoPauseInterval: 0` is accepted for every class of sandbox, so a base
  of a container is still refused by its class, not by a 400 at create.
- `GET /api/sandbox` answers `{items, nextCursor}`, pages by `cursor` and
  `limit` (at most 200), and leaves out a sandbox in `error` unless asked
  with `includeErroredDeleted` (OpenAPI `listSandboxes`, read Dec 4, 2026).
  The fake pages two at a time under the conformance suite.
- A command's `exitCode` is absent while it runs (in v0.190.0's source,
  `*int` with `omitempty`).
- The toolbox still behaves as v0.190.0's source does: the logs' JSON from
  `X-Daytona-SDK-Version` 0.167.0, the stream's markers, and its close.
- Daytona's toolbox proxy passes `X-Daytona-SDK-Version` and the WebSocket
  upgrade through to the toolbox.
- The snapshot's user has `sudo` without a password, and its coreutils
  `env -C`: every command runs through them.
- `POST .../start` resumes a paused sandbox.
- A stop of a stopped sandbox is refused with an error, not accepted.
- A toolbox's `toolboxProxyUrl` is `https://proxy.app.daytona.io/toolbox`
  in every region.
