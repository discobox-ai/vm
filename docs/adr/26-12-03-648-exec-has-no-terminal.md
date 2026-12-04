# 26-12-03-648 — Exec has no terminal: a guest runs commands with pipes, and copies files

- **Status**: Accepted (supersedes in part 0001 §1, its exec's TTY and
  its resizes; [26-11-03-676](26-11-03-676-an-archil-driver-puts-nothing-in-its-guests-and-makes-a-vm-a-sandbox-named-for-it.md) §4, its exec's terminal; and
  [26-11-20-447](26-11-20-447-an-archil-guest-runs-systemd-which-the-driver-has-archils-supervisor-start-and-every-guest-operation-enters.md) §3, its terminals)
- **Date**: 2026-12-03

Accepted by the owner by merging #264, 2026-12-04 ("yes, dropping exec -t
is acceptable").

## Context

0001 made a terminal part of exec: `ExecRequest.TTY` with `Rows` and `Cols`,
`Process.Resize`, and a resize frame in the agent's protocol. Every guest
pays for it:

- The agent starts a pty on Unix (`creack/pty`), and on Windows a ConPTY,
  plus a console host (`disco-vm console-host`) for a session as another
  account, since a console the SYSTEM agent makes can't be read back by
  another account.
- boxd sends `tty`, `rows`, `cols` and `window_change`; archil sends a
  `terminal` and a `resize` control message.
- The CLI's `exec -t` puts the local terminal in raw mode, and never sent a
  resize (it was left as a TODO).

Not every provider can give one. Daytona's PTY API starts the sandbox's
login shell and takes no command, so a `TTY` exec there could only be faked
by typing the command into that shell (#263).

The owner ruled on Dec 3, 2026 that nothing needs a command run under a
pty: for VMs to work, a guest only has to run commands, without a pty, and
copy files.

## Decision

1. **`machine.ExecRequest` has no `TTY`, `Rows` or `Cols`, and
   `machine.Process` has no `Resize`.** A process has stdin, stdout and
   stderr as pipes, kept apart, and an exit code.
2. **The CLI's `exec` has no `-t`.** `-i` still sends stdin.
3. **The agent runs every command with pipes.** Its pty, ConPTY and console
   host code goes, and so does the `console-host` command. Frame type 2 (the
   resize) is retired, not reused; the agent already ignores a frame type it
   does not know. A request that still asks for a terminal (`"tty": true`)
   is refused with `machine.ErrUnsupported`, not run with pipes.
4. **boxd and archil ask their providers for no terminal.**

This supersedes 0001 §1 in part: its exec's "a TTY and its resizes".

## Alternatives rejected

- **A terminal as an optional capability.** Drivers that can't give one
  would refuse it, as Daytona would. But it keeps the per-OS terminal code
  in the agent and in every driver for a feature the owner says nothing
  needs.
- **Keep the field and ignore it.** A caller asking for a terminal would get
  pipes without being told, which `Capabilities` exists to prevent.

## Consequences

- The change removes about 850 lines, nearly half of them Windows-only
  (`pty_windows.go`, `consolehost_windows.go`), and `creack/pty` leaves
  `go.mod`.
- Hosts and agents of either side still work together, so `guest.Protocol`
  stays 1. An agent built before this serves a host built after it, which
  sends no `tty` and no resize frame. A host built before it gets every
  exec from a new agent but one with a terminal, which is refused as
  unsupported.
- discobox asks for a terminal in its pool console
  (`server/providers/discovm/poolmachine.go`, `openConsole`: `TTY` when no
  command is given, with `Rows` and `Cols`, and a `Resize`). It no longer
  builds against disco-vm once it bumps past this change, and the console
  has to run its shell without a pty, or move off exec.
- An interactive program (a shell prompt, `vim`, `top`) can't be run
  through `exec`. Piped commands and scripts run as before.
