# 26-12-10-283 — Copy is a capability a driver reports, and the core copies over exec for a driver without it

- **Status**: Accepted (supersedes in part
  [26-12-03-849](26-12-03-849-a-driver-with-no-agent-makes-the-directories-a-copy-in-names-before-tar-runs-and-tar-never-sees-one.md),
  its copy in run by each driver with no agent;
  [0001](0001-a-driver-runs-guest-operations-and-exposes-one-service-endpoint.md)
  §1, boxd copying itself;
  [26-11-03-676](26-11-03-676-an-archil-driver-puts-nothing-in-its-guests-and-makes-a-vm-a-sandbox-named-for-it.md),
  archil's copies; and
  [26-12-03-271](26-12-03-271-a-daytona-vm-is-a-v2-linux-sandbox-running-systemd-as-archil-does.md)
  §5, daytona's copies; §3's copy in as one process, and §7's guest
  requirements, superseded by [26-12-11-517](26-12-11-517-a-large-copy-in-is-staged-in-parts-each-tried-again-on-errunavailable.md);
  §§1, 3, 4, 8, and 9's copy capability, exported copy functions, and host spool superseded by [26-12-16-612](26-12-16-612-every-driver-copies-with-its-own-methods-and-one-without-a-copy-api-streams-the-copy-over-its-exec-with-a-shared-helper.md))
- **Date**: 2026-12-10

Accepted by the owner by merging #317, 2026-12-10.

## Context

`machine.Guest` (`pkg/machine/guest.go`) requires `CopyTo` and `CopyFrom`
of every driver, and `Capabilities` (`pkg/machine/machine.go`) says
nothing about how a driver copies. vz, hcs, libkrun, docker, and fake copy
through the disco-vm agent's `/v1/files` (`pkg/guest/client.go`). archil,
boxd, and daytona have no agent, and each copies over its own exec
channel:

- **Copy in** is the same code three times: `copyin.Stream` piped into
  `copyin.Script` by `machine.Run` (`archil/guest.go:170`,
  `boxd/guest.go:299`, `daytona/guest.go:157`). ADR 26-12-03-849 shared
  the spool and the script, but left each driver to run them. daytona
  reads the stream in 512 KiB pieces, since each of its stdin writes is a
  toolbox call and 32 KiB writes ran a copy at about 60 KB/s.
- **Copy out** is done two ways. archil and daytona run the same script
  (`copyOutScript`, `archil/guest.go:49`, `daytona/guest.go:41`): it tars
  the path to an unlinked file in `/var/tmp`, prints `R`, and then answers
  each count read on its stdin with a chunk of at most that many bytes, each
  after its size on a line. The host asks for 512 KiB at a time
  (`copyChunks`), because Archil drops output a reader didn't ask for and
  Daytona keeps only 8 MiB of it. boxd's script prints `R` and execs
  `tar -c` straight onto stdout (`boxd/guest.go:45`).
- archil's `CopyFrom` doesn't go through its `Exec`. It starts an *exact*
  process (`archil/process.go:138`), which fails at the first output
  Archil drops. Its `Exec` starts a process that isn't exact: one
  whose output was dropped runs on, and reports the loss only when it
  exits (`process.go:455`). daytona's `Exec` already fails and kills a
  process at the loss (`daytona/toolbox.go:311`, the "warning" event).
- A fourth driver (boat, #303) would add a fourth copy. Boat's file API
  (`/sandboxes/{id}/files`) takes one file per call, only under
  `/home/user` or `/tmp`, and no tar. It can't meet `Guest`'s contract,
  so for some providers exec is the only way to copy at all.

Copies reach a guest through four callers: `disco-vm cp`
(`internal/cli/cp.go`), `guest.SetService`, which writes the service file
at every start and is retried on `ErrUnreachable` (`engine.go:635`),
`guest.Relay`, which answers a served driver's `/v1/files`
(`served/server.go`, `guestOps`), and `machinetest`. discobox calls
`Guest.CopyTo` and `CopyFrom` itself, through `engine.Guest`.

`machine.Run` copies stdin into the process and closes it, and drops any
error from reading stdin (`guest.go`, `Run`). A spool that fails partway
then looks like a complete input to the guest, and a tar cut at an entry
boundary can extract as though it were whole.

`pkg/machine/copyin` imports `pkg/guest` for `Unpack` (the fakes' play of
the script), and `pkg/guest` imports `pkg/machine`. So `pkg/machine` can't
import `copyin` as it stands.

#285 asked that copy be dropped altogether. It was closed on 2026-12-08
with no change made, and this ADR goes the other way.

## Decision

1. **`Capabilities.Copy` is one flag.** It reports that the driver's
   `CopyTo` and `CopyFrom` meet `Guest`'s contract on their own, through
   its agent or a provider API. It is reported, never probed, as `Commit`
   and `Pause` are. A driver without it returns `ErrUnsupported` from both
   methods and does nothing else. No driver here copies in one direction
   only, so there are not two flags. Every driver that reports `Agent`
   reports `Copy`: hcs, vz, libkrun, docker, and fake. archil, boxd,
   daytona, and boat report neither.
2. **The contract is stated in `Guest`'s doc.** A copy in extracts a tar
   stream into any directory, creating it, keeping the stream's modes and
   links. The results are owned by the guest's administrator. A directory
   already there keeps its mode, even if the copy is cut short
   (ADR 26-12-03-849 §4). A copy out tars any path, rooted at its base name.
   A missing path is an error, not an empty stream. Neither direction has
   a size cap that a workspace would hit. A driver reports `Copy` only if
   its provider meets all of this. If the provider meets only part of it, the
   driver leaves copying to the fallback.
3. **One fallback, in `pkg/machine`.** `machine.CopyTo(ctx, caps, g, dir,
   tarStream)` and `machine.CopyFrom(ctx, caps, g, path)` call the guest's
   own method when `caps.Copy` is set. Otherwise they run the copy over
   `g.Exec`, as the guest's administrator:
   - **in**: ADR 26-12-03-849's spool and script. The spool is read on the
     host to its end, directory entries become a `MODE PATH` list, and
     the script makes the missing directories and then execs `tar -x -o`.
     The spool is written to the process in 512 KiB pieces for every
     driver (daytona's `stdinChunk`, now the core's).
   - **out**: the chunked script archil and daytona run today. The tar
     goes to an unlinked file in `/var/tmp`, then `R`, then one chunk of
     at most the count asked for, after its size, for each count the host
     writes. The host asks for 512 KiB at a time and stops at a short
     chunk. The process is bound to `ctx` until its tar has been read to
     the end, so a canceled copy kills it (through `Process.Close`) and
     fails the stream with `ctx`'s error. Closing the stream closes the
     process.

   `copyin.Stream` and `copyin.Script` move into `pkg/machine` with the
   copy-out script. `pkg/machine/copyin` keeps only what the fakes run
   (`Unpack`, the script played in Go), which breaks the import cycle.
4. **Every caller goes through the fallback.** `internal/cli/cp.go`,
   `guest.SetService`, `guest.Relay`, and `machinetest` call
   `machine.CopyTo` and `machine.CopyFrom` with the driver's
   `Capabilities`. `SetService` and `Relay` take those capabilities as a
   parameter, and the engine and the served server pass their driver's.
   An exec that fails with `ErrUnreachable` fails the fallback with it
   too, so `SetService` is still retried at start. Writing one file again
   is safe to repeat. archil, boxd, and daytona delete their `CopyTo`,
   `CopyFrom`, copy-out scripts, `copyChunks`, and `copyStream`, and keep
   only an `ErrUnsupported` pair. discobox's own calls to `Guest.CopyTo`
   and `CopyFrom` move to the `machine` functions in the change that takes
   this version of disco-vm.
5. **An exec can ask to fail at the first lost output.** The copy-out
   protocol asks for a chunk and waits for it, so output that went
   missing would leave it waiting forever. `ExecRequest` gains
   `ExactOutput bool` (`json:"exactOutput,omitempty"`), which every driver
   honours. A process started with it whose provider drops any of its
   output fails `Wait` at the first loss, with that as its error, and is
   killed. Both of the fallback's scripts run with it. Without it, a
   driver keeps what it does today: archil lets the process run to its
   end and reports the loss at exit (`process.go:455`), so its side
   effects complete. Daytona fails and kills at the loss either way,
   because a process that never ends would otherwise never report it
   (`daytona/toolbox.go:311`). archil's `Exec` passes the field as its
   `exact` parameter, and its private exact start for `CopyFrom` goes. A
   driver whose exec never drops output (boxd's stream, the agent's)
   meets the field by doing nothing. The field crosses `served` and the
   agent's protocol like `ExecRequest`'s other fields, and `served`'s
   version check keeps a client from reaching a server that would drop it.
6. **`machine.Run` doesn't close stdin after a failed read.** If reading
   the caller's stdin fails, `Run` closes the process (killing it) rather
   than closing its stdin, and returns the read error, joined with
   `Close`'s if the guest didn't confirm the kill. A spool that fails
   partway can then never pass for a complete tar.
7. **The fallback needs a Linux guest with `sh`, `tar`, `mktemp`, `dd`,
   `wc`, `cat`, `dirname`, `basename`, a writable `/var/tmp`, and
   `/proc`.** Both scripts start by checking for their tools. A guest that
   lacks one fails the copy with `ErrUnsupported` and an error that names
   the missing tools. That error never comes from tar or the shell halfway
   through the copy. Windows and macOS guests copy through the agent and
   report `Copy`.
8. **A served driver reports `Copy` when the server allows `OpCopy`.**
   The server answers `/v1/files` through `guest.Relay`, which runs
   `machine.CopyTo` with the served driver's capabilities. A remote
   driver's copies then run as the fallback on the server, and its
   allow-list governs them as `copy`, not `exec`, as it does today. A
   client the server refuses `OpCopy` sees `Copy: false`. Its
   `machine.CopyTo` then runs the fallback over the remote `Exec`, which
   works where `OpExec` is allowed. A client that may exec as root can
   already write any file.
9. **`machinetest` proves both paths.** For a driver that reports `Copy`,
   the existing copy checks call its own methods. For one that doesn't,
   `CopyTo` and `CopyFrom` must return `ErrUnsupported`, a check that
   needs no guest and runs offline beside #310's refusals. The fallback
   runs, in and out, round trip and a cancel midway, against every driver
   whose running guest is Linux and not the fake's (`GuestInfo.Fake`),
   agent drivers included. The fallback is then proven on libkrun, docker,
   and vz's Linux guests as well as on the remote drivers. The offline
   fake APIs of archil, boxd, and daytona play both of the core's scripts
   in Go.

## Alternatives rejected

- **Each driver without `Copy` keeps `CopyTo` and `CopyFrom`, delegating
  to a shared `machine.ExecCopyTo`.** That's fewer call-site changes, and
  `served` would need no change at all. But every driver still claims a
  contract it meets only through exec, a new driver has to know to write
  the delegation, and nothing tells a caller or the suite which path a
  driver takes. The suite also couldn't run the fallback against an
  agent driver, where it runs without a provider account (libkrun,
  docker).
- **Falling back when the guest's method returns `ErrUnsupported`, with
  no capability.** The functions would need no `Capabilities`, so
  `SetService` and `Relay` would keep their signatures. But the
  capabilities this repository has (`Commit`, `Pause`) are reported,
  never probed. `served` must narrow copy by its allow-list, and a probe
  can't tell a refusal by the allow-list from a driver that has no copy.
- **`engine.Guest` returning a `Guest` whose copies are already resolved.**
  Every caller, discobox included, would then be right without changing.
  But it's a wrapper type that exists only to avoid touching callers,
  which `CLAUDE.md` rules out. It would also hide from `served` and
  `machinetest` which path a copy took.
- **Two flags, `CopyIn` and `CopyOut`.** No driver or provider here has
  only one direction. Boat's API can't do either. A second flag can be
  added if a provider ever has just one.
- **Keeping boxd's streamed copy out as a second fallback**, chosen by a
  capability saying that a driver's exec never loses output. That's two
  copy-outs to test and maintain again, for one driver's throughput. The
  chunked copy costs boxd a round trip per 512 KiB and guest disk equal
  to the tar. That cost is accepted (see Deferred).
- **Every archil exec exact**, so that the fallback needs no field. That
  would kill a user's `disco-vm exec`, a package install, or a discobox
  setup script partway through whenever its output outran Archil's
  buffer, leaving the guest half-changed. Today such a process runs to its
  end, and only its caller learns that some output is gone. Losing a log
  is better than a half-done install, so only a caller that can't go on
  without every byte (the copy-out protocol) asks for an exact process.
- **An optional interface by which archil's fallback asks for an exact
  process.** `CLAUDE.md` rules out optional interfaces for behavior the
  system needs. A field on `ExecRequest` is part of the seam, honoured by
  every driver.
- **A timeout on a chunk that never comes.** A slow `tar -c` on a large
  tree looks the same as lost output until the timeout, and any bound
  either fails healthy copies or makes lost ones wait for it.
- **Dropping copy altogether (#285)**, so that callers copy with
  `exec` and `tar` themselves. Every caller would then write the fallback
  again: the CLI, the service file at every start, served, and discobox.
  ADR 26-12-03-849's guarantees (no existing directory's mode changed by
  a cut-short copy, BusyBox and GNU alike) would be each caller's job to
  keep.

## Consequences

- archil, boxd, and daytona carry no copy code. A new driver with exec
  gets copies by reporting no `Copy`. boat (#303) needs no copy code
  either. Delivering this after #303 lands removes all four copies in one
  change, and delivering it before means #303 drops its own.
- `SetService` and `Relay` take `Capabilities`, and the engine, served's
  server, and the CLI pass their driver's. discobox's direct calls to
  `Guest.CopyTo` and `CopyFrom` fail with `ErrUnsupported` on archil,
  boxd, and daytona until discobox calls the `machine` functions. So the
  discobox change has to land with the disco-vm version it takes.
- boxd's copy out stops streaming. It now spools in `/var/tmp`, and costs a
  round trip per 512 KiB. A guest with no room in `/var/tmp` for the tar
  can't be copied out of.
- A user's exec on archil is unchanged: if Archil drops its output, it
  still runs to its end and fails at its exit. Only an exec that asks for
  `ExactOutput` (the fallback's) is killed at the loss.
- A copy whose input fails to read no longer completes in the guest.
- The proof table in `DESIGN.md` gains a copy row, recording for each
  driver which path it takes and the run that proved it.
  `pkg/machine/DESIGN.md`'s capability table gains `Copy`.
- What remains of ADR 26-12-03-849 (the spool, the directory list, the
  script, and its guarantees) stands, run by the core instead of by each
  driver.

## Deferred

- **boxd's copy-out throughput.** If a boxd copy out that discobox needs
  (a workspace, a pool bundle) turns out too slow over the chunked
  protocol, measured against today's stream, raise the chunk size for
  every driver first. Revisit a second, streamed fallback only if no
  chunk size under Daytona's 8 MiB output cap is fast enough.
