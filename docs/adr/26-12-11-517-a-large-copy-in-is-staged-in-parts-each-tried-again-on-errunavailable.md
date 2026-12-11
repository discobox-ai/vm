# 26-12-11-517 — A large copy in over exec is staged in parts, each call tried again on ErrUnavailable

- **Status**: Proposed (supersedes in part
  [26-12-10-283](26-12-10-283-copy-is-a-capability-and-the-core-copies-over-exec-for-a-driver-without-it.md):
  §3, a copy in as one process; and §7, the fallback's guest requirements)
- **Date**: 2026-12-11

## Context

ADR 26-12-10-283 §3 has the core's fallback copy in over `Exec` as one
process, its stdin written 512 KiB at a time (`CopyChunk`). A stdin write
that fails can't be sent again: nothing says whether the guest got it, so
the driver fails the process. On Dec 10, 2026, a discobox pool bundle's copy
into Daytona (about 170 MB, some 450 writes) failed whole after 13 minutes on
one 502 from Daytona's gateway (discobox-ai/discobox#2353). Every driver
without `Copy` (archil, boxd, daytona) runs this fallback, so all of them
carry the risk, on any provider whose API answers a call 502, 503 or 504
now and then (`ErrUnavailable`).

`ErrUnavailable` says only that the call may not have been done. A call
answered so may still run later, at any point.

## Decision

1. **A copy in of more than `CopyPart` (8 MiB) is staged.** One byte read
   past `CopyPart` tells the two apart. A copy that fits is one process, as
   §3 had it.
2. **Each part is written by a process of its own to a new file** in a
   stage made by `mktemp -d` in `/var/tmp` (`CopyStageScript`), under
   `set -C`, and its SHA-256 is read back (`CopyPartScript`). Each part has a
   buffer of its own.
3. **Every call of a staged copy is tried again on `ErrUnavailable`**, up
   to four tries with a growing wait: the stage, each part (to another file,
   never the failed try's), the unpack, and the clean. Any other error ends
   the tries.
4. **The unpack and the clean claim the stage by `mv` before acting**
   (`CopyUnpackScript`, `CopyCleanScript`), so of any two that run, late or
   not, only one acts. The unpack feeds only the tries read back right, in
   order, to `CopyInScript`, and removes the stage it claimed whatever the
   outcome.
5. **A stage claimed by a process the driver killed is the copy's to
   remove.** When the unpack's process started and did not end on its own
   (the context ended, or its stream failed), and the driver confirmed the
   kill (`Process.Close` returned nil), the clean removes `$stage.unpack`
   too, and the unpack is not tried again. An unpack whose start failed may
   still run late, and keeps its claim.
6. **Stages a day old are swept** by the next staged copy's
   `CopyStageScript`, for a copy whose host was killed outright.
7. **The fallback's guest requirements** are §7's, plus `find`,
   `sha256sum` and `mv`, and room in `/var/tmp` for a staged copy whole on
   top of what it unpacks. `CopyStageScript`, `CopyPartScript` and
   `CopyUnpackScript` check for their tools as §7's scripts do.
8. **The fakes play the staged scripts.** `copyin.Play` answers every
   fallback script under a fake guest's root, and the archil, boxd and
   daytona fakes call it.

## Alternatives rejected

- **Retry a failed stdin write.** The guest may have got the bytes, so a
  retry can duplicate them, and a lost write can't be told from a slow
  one. A process whose stdin may be wrong must fail.
- **Retry the whole copy.** One 502 in 450 calls makes a large copy
  likely to fail again, and each try sends it all again: 13 minutes each on
  the copy that started this.
- **A smaller `CopyChunk`.** More calls, each as likely to be answered 502,
  so a large copy fails more often, not less.
- **A copy API of each provider's.** Daytona, archil and boxd offer none
  that keeps a tar's modes and links (ADR 26-12-10-283), and the fallback
  is the one path all three share.

## Consequences

- A copy in survives an `ErrUnavailable` on any one call, as long as a
  later try of that call gets through.
- A large copy needs twice its size free in the guest while it unpacks, and
  three more tools.
- A staged copy runs at least one process per 8 MiB part, plus three: the
  stage, the unpack, and on a failure the clean.
- A host killed outright mid-copy can leave a stage for up to a day.
