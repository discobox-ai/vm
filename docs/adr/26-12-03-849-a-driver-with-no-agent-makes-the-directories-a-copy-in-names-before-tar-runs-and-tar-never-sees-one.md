# 26-12-03-849 — A driver with no agent makes the directories a copy in names before tar runs, and tar never sees one

- **Status**: Proposed (its copy in run by each driver with no agent
  superseded by
  [26-12-10-283](26-12-10-283-copy-is-a-capability-and-the-core-copies-over-exec-for-a-driver-without-it.md);
  its tar spooled on the host before the guest sees any of it, superseded by [26-12-16-612](26-12-16-612-every-driver-copies-with-its-own-methods-and-one-without-a-copy-api-streams-the-copy-over-its-exec-with-a-shared-helper.md))
- **Date**: 2026-12-03

## Context

boxd and archil have no agent in the guest. Their `CopyTo` runs a shell
script as root that extracts the caller's tar from stdin
(`pkg/machine/boxd/guest.go` and `pkg/machine/archil/guest.go`,
`copyInScript`):
`tar -x -f - --no-same-owner --no-overwrite-dir -C "$1"`. archil falls back
to `tar -x -o` when tar has no `--no-overwrite-dir` (BusyBox). The contract
the boxd brief states, and that the agent keeps (`pkg/guest/tar.go`,
`Unpack`: `MkdirAll` of a directory entry), is that a directory already
there keeps its mode.

GNU tar (1.35) keeps that contract only once it finishes. When it runs as
root it implies `--same-permissions`, and with `--no-overwrite-dir` it sets
each existing directory the archive names to its owner bits alone (`0700`)
while it extracts, so that it can write into it. It restores the old mode
in its final pass. Its fatal-error path makes the same pass, so a stream cut
off on its end still restores (tried: `Unexpected EOF in archive`, `/opt`
back to `0755`). A SIGKILL can't be caught, though. Archil ends a killed
process's group with SIGKILL, and that is exactly what a cancelled
`CopyTo` does. The directory is then left at `0700`, and every later copy
keeps that mode, since `--no-overwrite-dir` keeps an existing directory's
mode. On discobox this left `/opt` at `drwx------` on a relaunched archil
box (discobox-ai/discobox#1990, vm#259).

No set of GNU tar's options both overwrites files and leaves existing
directories alone throughout:

- `--no-overwrite-dir` makes the temporary chmod.
- The default restores a directory's mode at the end, but sets it to the
  archive's mode.
- `--skip-old-files` and `--keep-old-files` leave directories alone, but
  they skip or refuse existing files too.
- `--no-same-permissions` narrows the temporary mode to
  `mode & 0777 | 0300`. That still drops a sticky or setgid bit (`/tmp`
  becomes `0777` until the end), and it strips files' setuid and setgid
  bits.

A shell script can't edit the stream either. It can't split a pipe at a byte
count without a tool that reads more than it is asked for (BusyBox's
`head`, `pkg/machine/archil/REVIEW.md`), and GNU tar drains its pipe when it
closes.

## Decision

1. **tar never sees a directory entry.** A driver with no agent reads the
   caller's tar to its end on the host before it starts the guest's script.
   It writes every entry except directories into a tar of its own, which it
   spools to a temporary file that it removes once the copy ends. It keeps
   each directory entry's path and mode in a list. A directory entry naming
   the destination itself (`.`) is dropped, since the script makes the
   destination. The read is bounded by the copy's context, so a canceled
   copy stops spooling and leaves no file. The shared code is
   `pkg/machine/copyin`: `Stream` makes what the script reads, and `Script`
   is the script.
2. **The script reads the list first, then execs tar on the rest of
   stdin.** The stream is one line per directory, `MODE PATH`, where MODE is
   five octal digits. A path holding a newline is escaped for
   `printf %b`, and its mode carries an `e` in front. An empty line ends the
   list, and the filtered tar follows. sh's `read` consumes one line at a
   time from a pipe, so tar gets the rest of stdin whole. For each listed
   path, the script works from the destination it made and entered:
   - a directory already there, or a symlink to one, is left alone;
   - anything else at the path is removed, as tar would replace it;
   - a missing directory is made with `mkdir -p` and then given its mode
     with `chmod`. The extra leading zero lets GNU `chmod` clear setgid bits
     inherited from the parent.

   Missing directories are made in batches, in the list's order: a run of up
   to 256 that share a mode is one `mkdir -p` and one `chmod`. Two processes
   per directory would make a new tree far slower than tar: 10,000 new
   directories took 8.4 s that way, and take 0.2 s in batches, under dash.
   The list keeps the archive's order. An archive lists a directory before
   its contents, as tar and the agent's `Pack` write one. A parent listed
   only after a child whose batch has already run is left as `mkdir -p`
   made it.

   Then it runs `exec tar -x -o -f -`.
3. **One script for GNU and BusyBox.** With no directory entry in the
   stream, `--no-overwrite-dir` has nothing left to do. `-o` is
   `--no-same-owner` to both tars, so archil's GNU check goes. tar still
   makes a parent that no entry names, as it does today.
4. **A copy cut short at any point changes no existing directory's mode.**
   Nothing in the script chmods an existing directory, and tar is given
   none. A directory the copy makes gets the archive's mode once its
   batch's `chmod` has run. A copy killed between a batch's `mkdir` and its
   `chmod` leaves that batch at the guest's default mode, along with any
   setgid bit it inherited, as does a parent `mkdir -p` makes for an entry
   listed before it. A directory's mtime is not set, as with the agent.
5. **The fakes play the script in Go** (`copyin.Unpack`: the list, then
   `guest.Unpack` on the rest). A test in `pkg/machine/copyin` runs the real
   script as root in a user namespace, with GNU's tools and, where `busybox`
   is installed, with BusyBox's. It kills one copy midway and checks the
   existing directory's mode, and checks the modes of a complete copy.

## Alternatives rejected

- **`--no-same-permissions` with `umask 0`, and the special bits restored
  afterwards.** An existing directory is still chmodded while tar extracts.
  `/tmp`'s sticky bit or a shared directory's setgid bit is gone until the
  end, and gone for good after a SIGKILL. The issue asks that a cut-short
  copy change no existing directory's mode.
- **A record of the old modes, kept in the guest and restored by the next
  copy in, or by the driver after a failed `CopyTo`.** A SIGKILL can't run
  a trap. Until whatever restores the record runs, the directory stays
  `0700`, and a driver process that dies never runs it. The script also
  can't know which directories the archive names before tar reads it.
- **Running tar outside the group Archil kills (`setsid`), so it sees the
  end of its stdin and restores the modes itself.** That depends on Archil
  and boxd closing a killed process's stdin, which hasn't been checked on
  either. A tar that is itself SIGKILLed still leaves `0700`. It also goes
  against archil's rule that a command in systemd's namespaces stays in the
  group the kill ends (`pkg/machine/archil/REVIEW.md`).
- **Extracting into a staging directory and merging it with `mv`.** A cut
  short copy leaves the staging directory inside the caller's destination
  (`/` itself, for discobox). The merge also has to follow tar's rules for
  replacing entries, in sh, on GNU and BusyBox alike.
- **Streaming with directory entries stripped, then a second guest operation
  that sets the modes of the directories tar made** (they were found by a
  marker mode, `0000` under `umask 0777`). That takes two guest operations
  per copy, and an existing `0000` directory would be taken as new. A
  directory the copy made would also stay `0000` until a later copy fixed
  it.
- **Asking the guest about each directory as the stream passes.** That is
  one round trip per directory, which is minutes for a large tree, and a
  shell has no framing to hand tar only part of its stdin.

## Consequences

- `CopyTo` on boxd and archil reads the caller's tar whole before the guest
  sees any of it. Copies are no longer streamed, and the host needs
  temporary space for the tar's files. A canceled copy stops at its next
  read, but a copy into a guest that is gone finds out only once the spool
  is done. The tar is written again, so a sparse file arrives whole and a
  `GNU.sparse` record is dropped.
- A tar that doesn't parse fails on the host, before the guest is touched.
- A directory the copy makes gets its mode before its contents are
  extracted. Root writes into it anyway, and no existing directory is ever
  given a temporary mode.
- archil's GNU/BusyBox branch goes. Both drivers run `copyin.Script`, and
  both fakes run `copyin.Unpack`.
