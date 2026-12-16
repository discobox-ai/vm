# 26-12-16-612 — Every driver copies with its own methods, and one without a copy API streams the copy over its exec with a shared helper

- **Status**: Accepted (supersedes in part:
  [26-12-10-283](26-12-10-283-copy-is-a-capability-and-the-core-copies-over-exec-for-a-driver-without-it.md)
  §1, `Capabilities.Copy` and the `ErrUnsupported` pair; §3, the fallback
  as the exported functions `machine.CopyTo` and `machine.CopyFrom`, and its
  spool on the host; §4, every caller going through those functions; §8, a
  served client reporting `Copy`; and §9's refusal check; and
  [26-12-03-849](26-12-03-849-a-driver-with-no-agent-makes-the-directories-a-copy-in-names-before-tar-runs-and-tar-never-sees-one.md),
  its tar spooled on the host before the guest sees any of it)
- **Date**: 2026-12-16
- Accepted by merging #358, 2026-12-16

## Context

ADR 26-12-10-283 made copying a capability. A driver without
`Capabilities.Copy` (archil, boxd, daytona) returns `ErrUnsupported` from
`Guest.CopyTo` and `CopyFrom` (`pkg/machine/boxd/guest.go:294`,
`pkg/machine/archil/guest.go:138`, `pkg/machine/daytona/guest.go:131`). A
caller has to call the package functions `machine.CopyTo(ctx, caps, g, …)`
and `machine.CopyFrom` instead (`pkg/machine/copy.go:147`, `:467`), which
check `caps.Copy` and otherwise run the copy over `g.Exec`. The CLI
(`internal/cli/cp.go:59`), `guest.SetService` (`pkg/guest/serviceaddr.go:55`),
`guest.Relay` (`pkg/guest/relay.go:41`), and `machinetest` all do.

That contract leaks into every caller. discobox's pool agent called the
method, as `Guest` reads, and new boxd and Archil pools failed on discobox
main (discobox-ai/discobox#2538). The owner, on 2026-12-16 (#357): a driver
without a file copy API should implement `CopyTo` and `CopyFrom` with a
shared helper that assumes `tar` is in the guest, and the variant must not
reach the caller.

ADR 26-12-10-283 rejected exactly that, a driver delegating to a shared
helper, for four reasons:

- Every driver then claims a contract it meets only through exec.
- A new driver has to know to write the delegation.
- Nothing tells a caller or the suite which path a driver takes.
- The suite couldn't run the fallback against an agent driver (libkrun,
  docker), where it needs no provider account.

The first and third are the point of the change: how a driver meets the
contract is its own business. The second and fourth are answered in the
decision below, by the suite and by where the helper lives.

The copy in also spools on the caller's host. `machine.CopyInStream`
(`copy.go:615`) reads the whole tar into `os.CreateTemp` before the guest
sees any of it. In discobox's pool agent that file is on tmpfs, and a box's
tree can be as large as its disk. The spool exists for ADR 26-12-03-849:
`tar` must never see a directory entry, or a copy cut short can leave a
directory that was already there at mode `0700`. So the host strips the
directory entries out and sends their list first, and the guest makes the
missing directories before `tar -x` runs. The list is known only at the end
of the stream, and has to reach the guest before the tar. Before ADR
26-12-10-283, archil, boxd, and daytona spooled too (`87acc74`,
2026-12-03), so plain streaming isn't a return to an earlier design. It is
the bug ADR 26-12-03-849 fixed.

ADR 26-12-11-517 already stages a copy in larger than `CopyPart` (8 MiB) in
the guest: each part is a file of its own in a stage in `/var/tmp`, each
call is tried again on `ErrUnavailable`, and `CopyUnpackScript` feeds the
parts to `CopyInScript` in the order it is given them.

A served client reports `Copy` when its server allows `OpCopy`
(`served/server.go:158`). When the server refuses `copy` but allows `exec`,
the client's `machine.CopyTo` copies over the remote `Exec`
(`served/client.go:409`, ADR 26-12-10-283 §8).

## Decision

1. **`Guest.CopyTo` and `CopyFrom` work on every driver.** A caller copies
   by calling them, and nothing else. `machine.CopyTo`, `machine.CopyFrom`,
   and `Capabilities.Copy` are removed. `Guest`'s copy contract (ADR
   26-12-10-283 §2) is unchanged, and every driver meets it:
   - hcs, vz, libkrun, docker, and fake through the disco-vm agent, as
     today.
   - archil, boxd, and daytona, which have no copy API that keeps a tar's
     modes and links, by calling the shared helper over their own `Exec`.
   - Any later driver whose provider has such an API, through it. One
     without, such as boat (#303), calls the helper.
2. **The helper lives in `pkg/machine/internal/execcopy`.** Go's `internal`
   rule lets every package under `pkg/machine` import it (the drivers,
   `served`, `copyin`, and `machinetest`) and keeps it out of discobox and
   any other caller. It holds what `copy.go` holds today: the scripts
   (`CopyInScript`, `CopyOutScript`, and the staged copy's), `CopyChunk`,
   `CopyPart`, the retries, and the copy out's chunked protocol. Its two
   entry points take a `machine.Guest` and use only its `Exec`. `pkg/machine`
   keeps the seam's types, `ExecRequest.ExactOutput` among them, and no
   copy code.
3. **A copy in streams, and the host writes nothing to disk.** The helper
   reads the caller's tar once, in order, and never holds more than a part
   of it:
   - It filters as it reads, as `spool` does today. Every entry but a
     directory goes into the tar it sends. Each directory becomes a line
     of the list (`dirLine`).
   - The filtered tar and the list each fill a buffer of up to `CopyPart`.
     A full buffer is written to the guest as a part of a stage, by
     `CopyPartScript`, with ADR 26-12-11-517's tries, and a new buffer
     takes its place.
   - At the end of the stream, the list's empty line ends it, and what is
     left of both buffers is written as their last parts.
   - The unpack is given the list's parts first and then the tar's, each in
     the order written. `CopyUnpackScript` already concatenates its files in
     the order given, so `CopyInScript` reads the whole list before any of
     the tar, as it does today. The scripts don't change.
   - A copy whose filtered tar and list together fit in `CopyPart`, with no
     part yet written, is one process, its list and then its tar on stdin,
     held in memory. No stage is made for it, as for a small copy today.

   The guest still sees no tar until the stream has ended and every part is
   staged. A copy cut short before the unpack changes nothing in the
   destination, and one cut short during it keeps ADR 26-12-03-849's
   guarantees.
4. **The copy out is unchanged.** It is ADR 26-12-10-283 §3's chunked
   script with `ExactOutput`, run by the helper rather than by
   `machine.CopyFrom`.
5. **`guest.SetService` and `guest.Relay` drop their `Capabilities`
   parameter** and call the guest's methods. The engine, the served server,
   and the CLI stop passing capabilities for copying. `SetService` is still
   retried on `ErrUnreachable`, because the helper fails with an exec's
   `ErrUnreachable` as the fallback does now.
6. **A served client copies through its server where the allow-list allows
   `copy`, and over its remote `Exec` where it allows only `exec`.** The
   served driver's `CopyTo` and `CopyFrom` call the server's `/v1/files`
   when the server allows `OpCopy`. The server's `Relay` calls its driver's
   methods, so a served archil, boxd, or daytona copies there, over the
   server's exec, as the allow-list's `copy`. When the server refuses
   `copy` and allows `exec`, the client runs the helper over its own remote
   `Exec`, as `machine.CopyTo` does for it today. A client that may exec as
   the guest's administrator can already write any file. When the server
   refuses both, the copy fails with `refused(OpCopy)`. served's exact
   version check means no client and server of different versions disagree
   about any of this.
7. **The suite calls the methods, and runs the helper on every real Linux
   guest.** `machinetest`'s copies call `Guest.CopyTo` and `CopyFrom` on
   every driver, so a new driver that leaves them unimplemented fails
   conformance. The check that a driver without `Copy` refuses both goes
   away. The helper's round trip, missing path, and cancel midway (ADR
   26-12-10-283 §9) run by calling `execcopy` directly against every
   running guest that is Linux and not the fake's, agent drivers included.
   The helper is then still proven on libkrun, docker, and vz's Linux
   guests, with no provider account. The fakes of archil, boxd, and daytona
   keep playing the scripts in Go (`copyin.Play`), and the offline suite
   proves their methods with them. A test in `execcopy` checks that a copy
   in leaves nothing in the host's temporary directory.
8. **ADR 26-12-10-283's remaining parts stand:** the copy contract (§2),
   `ExactOutput` (§5), `machine.Run`'s handling of a failed stdin read
   (§6), and the guest requirements (§7, as ADR 26-12-11-517 §7 extended
   them).

Open, for implementation:

- The helper's exported names, and whether `copyin` moves under
  `pkg/machine/internal` too.
- Whether a small copy's buffers are kept in memory as the parts are, or
  written as they fill. Either way they stay bounded by `CopyPart`.

## Alternatives rejected

- **Keep the capability and the package functions, and document them
  better.** discobox-ai/discobox#2538 is what a correct-looking call to the method
  costs. Every caller, in this repository and outside it, has to know that
  `Guest` has two ways in and pick the right one. The driver is the one
  place that knows which path it takes.
- **Export the helper from `pkg/machine`, as `machine.ExecCopyTo` and
  `ExecCopyFrom`.** Callers would see it next to `Guest`, and the owner
  asked that the variant not reach them. Nothing outside `pkg/machine` has
  a reason to call it. See Deferred for a driver outside this module.
- **Stream the caller's tar straight into one `tar -x` process.** `tar`
  would then see directory entries, and a copy cut short could leave a
  directory that was already there at `0700`, the bug ADR 26-12-03-849
  fixed. One process also loses ADR 26-12-11-517's tries, so one 502 fails
  a large copy whole again.
- **Send the raw tar to the guest and have the guest list its
  directories**, with `tar -t -v` before `tar -x`. GNU tar and BusyBox tar
  print modes and names differently, a name can hold a newline, and the
  guest would read the tar twice. The host already parses the tar with Go's
  `archive/tar`, which reads every format the same way.
- **Spool on the host as today, to a directory the caller names.** It moves
  the problem rather than removing it: the pool machine still needs a free
  disk as large as the largest box tree, and every embedder has to
  configure it.
- **A served client refuses a copy the allow-list refuses, even where it
  allows `exec`.** That takes away copies served clients have today, and
  protects nothing: a client that can exec as the administrator can write
  the same files with `sh` and `tar`.
- **An `engine.Guest` wrapper that resolves the copy.** ADR 26-12-10-283
  rejected it, and `CLAUDE.md` rules out wrappers that exist to avoid
  touching callers. Here the drivers change, and the callers become simpler.

## Consequences

- A caller copies with `Guest`'s methods on every driver. discobox's pool
  agent goes back to calling them, and its `TMPDIR` workaround goes, once
  its pin of disco-vm moves past this change. discobox code that calls
  `machine.CopyTo` or `CopyFrom` stops compiling at that pin, so it changes
  in the same discobox change.
- A copy in uses no disk on the caller's host. It holds at most two
  `CopyPart` buffers, plus one for each part still in flight. A copy larger
  than `CopyPart` is always staged in the guest, which needs room in
  `/var/tmp` for the whole copy on top of what it unpacks, as ADR
  26-12-11-517 already requires.
- A copy whose filtered tar and list fit in 8 MiB is one process, as
  today. A copy that used to fit only because its directory list was small
  is unchanged, since the list counts toward the same 8 MiB.
- archil, boxd, and daytona each gain a two-line `CopyTo` and `CopyFrom`
  that call `execcopy`. Whichever of this change and boat (#303) lands
  second gives boat the same pair.
- `served` loses `Capabilities.Copy` from its capability narrowing, and its
  client gains the `exec`-only fallback (§6).
- These are updated with the code: `Guest`'s doc (`pkg/machine/guest.go`),
  `Capabilities`' (`machine.go`), `DESIGN.md` (the seam's description and
  the proof table's copy rows), `AGENTS.md`'s description of `copyin`,
  `pkg/machine/DESIGN.md`'s capability table, the `DESIGN.md` files of
  `pkg/engine`, `served`, `archil`, `boxd`, and `daytona`,
  `docs/drivers/boxd.md`, and `.agents/skills/new-driver/SKILL.md`, which
  tells a new driver without a copy API to call `execcopy`.
- The live runs that prove it need boxd, Archil, and Daytona keys, and KVM
  and Docker for libkrun and docker.

## Deferred

- **A driver outside this module.** `internal` keeps the helper from a
  driver written in another module. None exists. If one does, export the
  helper from its own package (`pkg/machine/execcopy`), not from
  `pkg/machine`, so callers of `Guest` still don't see it next to the
  interface.
