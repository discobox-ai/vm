# pkg/machine/daytona

A VM is the sandbox its labels name, and the guest is reached through the
toolbox's sessions. See [docs/drivers/daytona.md](../../../docs/drivers/daytona.md).

Daytona's sandboxes sit behind a REST API (`https://app.daytona.io/api`,
its OpenAPI document), with an in-guest API per sandbox, the toolbox, at the
proxy URL Daytona reports for it (`toolboxProxyUrl`). The driver calls both
with a client written from the OpenAPI documents, not Daytona's SDK. It has
no agent in the guest and nothing on the host.

This is a first version. The conformance suite passes against Daytona
itself (`TestConformance`, Dec 4, 2026: container sandboxes of Daytona's
default snapshot in `us`, 14 subtests passed and 18 skipped for
capabilities not reported), and against the fake in `daytona_test.go` and
`fakeguest_test.go`, whose sandboxes run their commands on the host
(`TestConformanceFakeAPI`).

- **A driver makes its sandboxes in one region**, its configuration's
  `region`, Daytona's `target` (`us`, `eu`), which is required, as archil's
  and boxd's are. The region does not scope a pool: Daytona's API and its
  sandbox names are the organization's, so a pool lists its VMs wherever
  they are.
- **A VM is the sandbox labeled with its pool and its name**
  (`ai.discobox.vm.pool`, `ai.discobox.vm.instance`; `names.go`), named
  `dvm-<pool>--<name>` when it is made, so a second create of the name is
  refused (409, `machine.ErrExists`). Listing filters by the pool's label.
- **A fresh VM** is a container sandbox of `Config.Base`, a Daytona
  snapshot named in Daytona, or of Daytona's default snapshot
  (`daytonaio/sandbox`) where it is empty (ADR 26-12-03-271 §1). Its size
  is its snapshot's: Daytona refuses `cpu` and `memory` on a create from a
  snapshot, so the driver reports no `Sizes` and sends none. Daytona
  starts what it makes, so a create not
  asked to start stops the sandbox again; one that fails after the sandbox
  is made deletes it. Every sandbox is made with auto-stop off
  (`autoStopInterval: 0`, against Daytona's default of 15 minutes),
  auto-pause off (`autoPauseInterval: 0`, against the 60 minutes a Linux VM
  gets when neither is given), auto-delete off (`-1`), and `public: false`.
- **A commit is a snapshot, as boxd's is.** `Commit` snapshots the stopped
  sandbox under the VM's own name (`POST /api/sandbox/{id}/snapshot`,
  `dvm-<pool>--<name>`), waits for it to be active (`commitLimit`, 30
  minutes), and deletes the sandbox: the snapshot is the committed VM.
  Snapshots have no labels, so a pool's committed VMs are its active
  snapshots of that prefix. A VM from one is a sandbox of the snapshot,
  labeled with its source (`ai.discobox.vm.from`, `Instance.From`). A
  committed VM reads stopped, attaches as `ErrNotRunning`, and refuses a
  start (`ErrCommitted`). `Destroy` deletes its snapshot, and a sandbox's
  `Destroy` deletes a snapshot of its name that isn't active yet, its own
  commit in flight. A VM from another pool's committed VM is refused.
- **Only a container.** A sandbox whose class (`sandboxClass`) isn't
  `container` (a Linux VM, Windows), or that reports none, is deleted and
  refused, naming its class, since the driver's capabilities are a
  container's (ADR 26-12-03-271 §1). A container runs no systemd, and the
  driver starts nothing in it.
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
[26-12-03-271](../../../docs/adr/26-12-03-271-a-daytona-vm-is-a-container-sandbox-and-a-commit-is-a-snapshot-of-it.md)
(Proposed) decides which come next and how:

- **Pause.** Daytona pauses only Linux VM sandboxes (`POST .../pause`), so
  a container VM never pauses: it comes with Linux VM sandboxes, once the
  organization has runners for them (ADR 26-12-03-271, Deferred).
- **The service's URLs.** A preview URL (`https://{port}-{id}.{domain}`)
  answers a token in `x-daytona-preview-token` that is one per sandbox and
  never expires, which 26-11-17-311 §4 refuses. A signed preview URL
  expires and can be expired early, but its secret is in its hostname,
  which `Service.Credential` does not describe (ADR 26-12-03-271 §5);
  26-12-04-945 (Proposed, #270) proposes the `Credential` that would.
- **The egress fence.** `networkBlockAll`, `domainAllowList`, or
  `networkAllowList`, one at a time; per-sandbox rules need Daytona's Tier 3
  or 4, and Daytona's "essential services" are always reachable.
- **Issued keys.** ADR 26-12-03-271 §6 plans a key per request (`POST
  /api/api-keys`, expiring, without `manage:api_keys`); until it's built,
  `IssueKey` is `ErrCannotIssue` and `Capabilities.Keys` reports none.
- **Systemd.** A container's PID 1 is Daytona's agent, so systemd doesn't
  run; started in namespaces of its own it reached `degraded` (Seen on
  Daytona), archil's route, which the driver doesn't take yet.

## Seen on Daytona

On Dec 4, 2026, by hand and then by the conformance suite
(`go tool task test:daytona`, which passed):

- The suite's runs: create, find by name (and a missing name not found),
  list, start, stop, kill, destroy, exec as root and as another user, in a
  directory, with variables, stdin, stdout and stderr apart, and exit
  codes, and copies in and out, isolated and concurrent; and commit: a
  write seen in VMs made from the committed VM, a copy of a copy, and the
  committed VM listed and its name taken (17 subtests passed).
- A commit is slow: the suite's first took about 7½ minutes to an active
  snapshot and its VMs, a later one about 1½.
- `sudo -n` and `env -C` work in Daytona's default snapshot, and the
  toolbox proxy passes the driver's requests through.
- Any OCI image makes a container snapshot (`POST /api/snapshots` with
  `imageName`): discobox's sandbox base, archil's default, built in about
  90 s and booted. Its PID 1 is Daytona's agent (`/usr/local/bin/daytona`),
  so systemd, though installed, is `offline`. The container has every
  capability (`CapEff` 000001ffffffffff, `cap_sys_admin` among them), and
  systemd started as PID 1 of new PID and mount namespaces (`unshare
  --pid --fork --mount --mount-proc`) reached `degraded`: running, with the
  kernel filesystems' mounts and journald failed. So archil's route
  (ADR 26-11-20-447) looks open here; the driver doesn't take it.
- A deleted sandbox read 404 by its ID while the listing still showed it
  half a second later, so `Destroy` waits for the listing too
  (`api.listed`, `TestDestroyWaitsForTheListing`).
- A sandbox just made read 404 by its name, while its ID found it: a VM
  made started and attached at once by `internal/e2e` was not found. Every
  call given an instance finds it by its ID first, and by its name where
  the ID finds none (`findInstance`,
  `TestAVMIsFoundByItsIDRightAfterItsCreate`).
- `GET /api/sandbox` answers `{items, nextCursor}`.
- A sandbox reports `sandboxClass`, and its `toolboxProxyUrl` in `us` is
  `https://proxy.app.daytona.io/toolbox`.
- A create with no snapshot makes a `container` sandbox, of
  `daytonaio/sandbox:0.11.0`: the driver's default.
- A create from a snapshot with `cpu` or `memory` is refused: "Cannot
  specify Sandbox resources when using a snapshot" (400). A container
  takes `autoStopInterval: 0`, `autoPauseInterval: 0` and
  `autoDeleteInterval: -1`, and reads them back.
- The toolbox downloads a guest file as the sandbox's own user, and
  answers 403 "permission denied" for one that user can't open, so a copy
  out's tar is given to it (`SUDO_USER`).
- A delete was answered 200, and the sandbox read 404 at once after.
- Daytona's shared Linux VM snapshots (`daytona-vm`, `daytona-vm-small`,
  `-medium`, `-large`) were refused at create as "not available in region"
  (400) in `us`, `eu` and `us-west-4`, and the driver passes that error on
  and leaves nothing. A `linux-vm` snapshot of the organization's own was
  refused too: "No runners are configured in region 'us' for sandbox
  class 'linux-vm'" (400), the same in `us-west-4`, and `eu` "is not
  available to the organization" (403). An organization runs Linux VMs
  only where Daytona has given it VM runners, which a key can't change.

Not understood yet: twice in `internal/e2e` (Dec 4, 2026), a VM a `run`
had just made was not found by the next command (`stop`), neither by its
name nor in the pool's listing. Each time it was `e2e-base`, made again
under the name of a committed VM the previous test had removed. The same
sequence by hand, four times, found it every time, and the conformance
suite, which makes and finds VMs in one process, passed alongside it.

## Not checked against Daytona

Each is read from Daytona's OpenAPI documents or from its last public
source (v0.190.0, June 2026, after which its development went private), or
assumed. Only the conformance suite against Daytona itself (`go tool task
test:daytona`) will settle it:

- `POST /api/sandbox` answers 409 to a name taken (the driver finds the
  name first, so the suite didn't reach it).
- A sandbox's name is at most 63 characters (`maxSandboxName`).
- A snapshot of a Linux VM makes a `linux-vm` sandbox (no organization
  could make one to see).
- The mode the toolbox's upload gives a file (`POST /files/upload-v2`).
- `autoPauseInterval: 0` is accepted on a `linux-vm` snapshot's create.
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
- A base of the pool's own has `sudo` without a password and coreutils'
  `env -C`, as Daytona's default snapshot does: every command runs
  through them.
- `POST .../start` resumes a paused sandbox.
- A stop of a stopped sandbox is refused with an error, not accepted.
- A toolbox's `toolboxProxyUrl` is `https://proxy.app.daytona.io/toolbox`
  in every region (seen in `us`).
