# 26-12-09-731 — A process's Close says whether the guest process is gone, and every driver confirms its kill

- **Status**: Accepted
- **Date**: 2026-12-09
- Accepted with #296

## Context

`machine.Process.Close` returned an error whose meaning was each driver's
(vm#292). Exec has no signals and no terminal (ADR 26-12-03-648), so `Close`
is the only way a caller stops a command, and discobox's pool console
reports a command stopped on Ctrl-C from its error.

- **archil** asks Archil's process API to kill the process, and returns
  its answer: nil if the process had exited, else Archil's `killed` or its
  error. A second `Close` returned nil even when the first failed.
- **daytona** sends SIGKILL through the toolbox, and an exited or unknown
  process is nil. A second `Close` returned nil too.
- **The agent's client** (vz, hcs, libkrun, docker, fake, and a shim's
  relay of any driver) closed its own connection and returned that. The
  agent killed the process when it saw the connection go and dropped
  `Kill`'s error; the relay dropped its machine's `Close` error. A nil
  proved nothing.
- **boxd** cancelled its Exec stream and returned nil. boxd's API has no
  kill: `ExecChunk` carries no kill message and nothing acknowledges a
  cancel.

## Decision

1. **The contract.** `Close` returns nil when the process was killed or
   had already exited in the guest, and an error when it may still be
   running. Every `Close` after the first returns the first's answer. The
   answer is of the process `Exec` started; whether a process it started
   and left in the background dies with it is still each driver's (archil
   kills the group, boxd everything that carries its token, the agent the
   process alone).
2. **The agent's protocol gains a kill and its answer, additively.**
   `FrameKill` (host to guest, 3) asks the agent to kill the process;
   `FrameKilled` (guest to host, 14) answers it, empty for the process
   gone and a message (with a sentinel's code, as `FrameError` carries)
   for why it may still run. The agent answers with `os.Process.Kill`'s
   result, a process that already exited being gone, and says on its 101
   that it answers (`Disco-Vm-Exec-Kill: 1`). `FrameExit` and
   `FrameError` now also promise that the process no longer runs, so a
   `Close` after the session ended is nil without a kill. The client's
   `Close` sends `FrameKill` and waits for the answer, or the session's
   last frame, up to 45 seconds (longer than archil's and daytona's own
   30-second kill calls, so a relayed answer comes inside it), and that
   bound covers sending the kill too, which waits its turn behind a stdin
   `Write`; a stream that broke first, or no answer in time, is an error.
   A kill whose send fails, as it does to a guest that sent the process's
   exit and hung up, still reads what came, and an exit read is nil.
3. **The relay passes its machine's answer on.** A shim's `guest.Relay`
   answers `FrameKill` with its machine's `Close`. When the machine's
   `Wait` fails, it closes the process before its `FrameError` and sends
   a `FrameKilled` with the error if that close failed, so the
   `FrameError`'s promise holds.
4. **`guest.Protocol` stays 1.** An agent or a shim from before the frames
   sends no `Disco-Vm-Exec-Kill`, and still kills on the connection
   closing, so it works with a new host except that `Close` reports at
   once, without a kill sent, that the kill is not confirmed. A new agent's
   unknown-frame rule already covered a new host.
5. **boxd finds the command again and kills it.** Each Exec's command line
   gives the process a random token in `DISCO_VM_EXEC`, after the
   request's own variables. `Close` of a process whose stream did not end
   with an exit code cancels the stream, as before, then runs a second
   Exec as root: a script that SIGKILLs every process whose environment
   or argv holds `DISCO_VM_EXEC=<token>` as a whole word (the command, its
   sudo and env, and whatever inherits the variable), and exits 0 once a
   pass of `/proc` finds none, or 3 after about ten seconds (not 1, which
   sudo and sh give for their own failures). `Close` is nil on 0 and an
   error otherwise, or when the second Exec fails or takes over 30
   seconds. The driver's own boot, settle, and shutdown commands, and a
   copy out, whose reader stops at the tar's end before the stream ends,
   only cancel their stream: their end need not be confirmed.
6. **archil and daytona keep their kills** and return the first `Close`'s
   answer to every later one.

## Alternatives rejected

- **Bump `guest.Protocol`.** vz's and libkrun's Linux guests get the
  host's agent at every boot, but a running instance's shim from before
  would be refused as stale until it restarts, and an installed macOS or
  Windows agent still reports 1. A `Close` against an old agent that says
  at once it cannot confirm the kill costs less than refusing the agent.
- **Wait the full bound for an agent from before the frames.** Seen in a
  docker VM made by the previous build: every `Close` took 45 seconds and
  then said what it knew from the start.
- **Half-close the exec connection as the kill.** An old agent already
  kills on reading the end of the connection, but not every connection a
  driver dials can half-close, and the agent would have no way to answer.
- **boxd: `Close` errs unless the stream ended with an exit code.** The
  cheapest, and true, but it reports every cancel of a running command as
  possibly still running, which makes the error useless to the pool
  console.
- **boxd: the wrapper prints its PID first, as archil's lease does (ADR
  26-12-08-279).** `Wait` would have to strip the PID from stdout, and a
  `Close` before anything was read would have to read the stream itself.
  A token chosen by the host needs neither, and PID reuse cannot mislead
  it.
- **boxd: a kill message in boxd's API.** That is boxd's to add. If it
  comes with an acknowledgement, it replaces the sweep.

## Consequences

- A caller can trust `Close`'s nil and act on its error.
- `Close` blocks until the guest answers: milliseconds for an agent (at
  once for one from before this change), a second Exec's round trip for
  boxd, and up to 45 seconds for a guest that stops answering.
  `machine.Run`'s `Close` after a cancel waits with it, and `Run` then
  fails with the cancel's error joined with `Close`'s, so `disco-vm
  exec`'s first Ctrl-C waits too, and says when the process may still be
  running; a second ends it at once,
  saying the process may still be running. Only exec: the engine's own
  cleanup after a cancel is never cut short by a second signal.
- A process that does not read its stdin while the caller still writes it
  stops the agent reading the session, so its kill does not arrive: `Close`
  says, after the wait, that it may still be running, as it may.
- A boxd process sees `DISCO_VM_EXEC` in its environment, and each `Close`
  of a running one costs a second Exec.
- The agent kills the process alone, as it did when its connection closed;
  a child that leaves the process behind outlives it, and `Close` does not
  look for it.
- Windows refuses to terminate a process that exited and was not reaped
  yet, and Go makes a kill of one reaped an error there, so the agent
  answers nil for a process its session reaped, or reaps within a second
  of a kill failing, and, when a kill fails,
  asks the process's handle whether it exited before it answers with the
  error.

## Deferred

- A kill in boxd's API, when boxd adds one with an acknowledgement:
  replace the sweep with it.
