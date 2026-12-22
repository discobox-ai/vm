# 26-12-22-116 — A resume whose guest never answers is stopped, and Start says its memory was lost

- **Status**: Proposed
- **Date**: 2026-12-22

## Context

The daytona driver reaches a guest through Daytona's toolbox, an HTTP service
that runs processes in the sandbox. After some starts and resumes the toolbox
never answers. Every call to it hangs, and none is refused. Daytona still
reports the sandbox as `running`, with no error. This ADR calls that sandbox
deaf, as the driver's code does.

vm#336 asks what `Start` does when a VM it resumes from a pause is deaf. A
resume is meant to keep the guest's processes (ADR 26-11-21-438).

vm#335 measured deaf sandboxes on Daytona on 2026-12-11. The results are in
`pkg/machine/daytona/DESIGN.md`:

- 12 of 84 starts and resumes went deaf. 10 were boots and 2 were resumes. The
  notes don't say how many of the 84 were resumes, so the failure rate of a
  resume alone is not known.
- A healthy toolbox answered within 2 seconds. A deaf one stayed silent for
  9 minutes in the longest watch.
- Pausing and resuming a deaf sandbox did not bring it back, in 5 of 5 tries.
  All 5 came from one run, and some of those sandboxes had gone deaf at a boot
  and not at a resume. The notes record no try after a long pause.
- A restart brought back 4 of 6 within 15 seconds. The other 2 were still deaf
  after 3 minutes.
- Several sandboxes went deaf in the same second, so the cause may be a
  Daytona runner or proxy that they share.

Today, at `2a8adac`:

- **A deaf boot is repaired.** `ready` in `pkg/machine/daytona/guest.go`
  restarts the sandbox, then stops and starts it if it is still deaf. A boot
  has no earlier processes to lose.
- **A deaf resume is paused again.** `Start` in
  `pkg/machine/daytona/daytona.go` waits one minute, pauses the sandbox, and
  returns an error. `TestARunningOrResumedVMIsNotRestarted` checks this.
- **The VM can then be stuck.** The next `Start` resumes the same memory, which
  did not bring back a deaf sandbox in any of the 5 tries. `Engine.Stop` in
  `pkg/engine/engine.go` resumes a paused VM before it shuts it down, so it
  fails too. The only command left that works is `disco-vm rm --force`, which
  deletes the disk.
- **docker already gives up the memory in the same situation.** When a
  container is unpaused and its agent does not answer, docker's `Start` stops
  the container. The error says to start it again. `Engine.Start` does the same
  on every driver when it can't write the service file after a resume. Both say
  so only in the error's text, so a program can't tell this error from others.

## Decision

### 1. `Start` stops a deaf resume and returns an error

When the daytona driver resumes a paused VM and finds it deaf, `Start` stops
the sandbox, waits until Daytona reports it `stopped`, and returns an error.
The guest's memory and processes are lost. Its disk is kept.

`Start` does not boot the VM again in the same call. The caller's next `Start`
finds a stopped VM and boots it, with the repair a deaf boot already gets.

The driver skips the flush it normally runs in the guest before a stop, because
that flush goes through the toolbox. File writes that the guest had not yet
written to its disk may be lost, as in a power failure.

### 2. The sandbox is stopped only when it is known to be deaf

All of these must be true before the driver gives up the guest's memory:

- This call to `Start` resumed the sandbox.
- The driver's own wait for the toolbox ran out. The wait stays at one minute.
- The toolbox was silent for the whole wait. A refused connection, a failed
  name lookup, or any HTTP response is not silence.
- After the wait, Daytona's API answers and reports the sandbox `running`.

If any of these is false, the driver does not stop the sandbox. If this call
resumed the sandbox and it still runs, `Start` pauses it again, as it does
today, which keeps its memory.

The daytona driver's `Start` therefore never stops a sandbox because its caller
cancelled, or because the caller's own deadline passed. That promise covers this
one method only. docker's `Start` stops a container it unpaused when the caller
cancels before the agent answers. `Engine.Start` stops a VM it resumed, on every
driver, when the caller cancels before the service file is written. This ADR
does not change when those two stop a VM.

A sandbox can also stop by itself after the resume, before `Start` returns. Its
memory is already gone, so there is nothing to pause. When Daytona reports the
resumed sandbox `stopped`, `Start` returns `ErrMemoryLost` (§3).

`Start` of a VM that was already running does not change. If its toolbox is
silent, `Start` fails and leaves the VM running.

### 3. `machine.ErrMemoryLost` tells the caller

`pkg/machine` gains an error value, `ErrMemoryLost`. It means that `Start`
resumed a paused VM and that the VM is now stopped, because `Start` stopped it
or because it stopped by itself. The guest's memory and processes are gone, and
another `Start` boots the VM from its disk.

- **It is returned only after the provider confirms that the VM is stopped.** If
  the stop fails, the error says that the VM may still be running, and does not
  wrap `ErrMemoryLost`.
- **An error without it does not promise that the memory was kept.** A caller
  that needs to know reads `Driver.State`. `paused` means that the memory was
  kept. `stopped` means that it was lost. `running` means that the VM could not
  be paused or stopped, and it may still stop later. If it does, the next
  `Start` boots the VM and succeeds, and no `ErrMemoryLost` reports the loss,
  because disco-vm keeps no record of the earlier call.
- **Every driver uses it for this outcome.** docker's `Start` and
  `Engine.Start` return it in the two cases described in Context. Any other
  driver whose `Start` resumes a VM and then stops it returns it too. archil's
  `Start` can do so, and ignores an error from that stop today. It has to check
  the stop first.
- **It crosses the wire.** `pkg/machine/errors.go` gives it a code, so a client
  of a served driver sees the same error. The code takes precedence over any
  other machine error in the same chain.
- **The message is for a person.** It says that the VM resumed, why it
  could not be used, that it is now stopped, that its running processes were
  lost, and that starting it again boots it. The daytona error also names the sandbox ID and
  what Daytona reported, so that it can be passed on to Daytona.

`Capabilities.Pause` stays a yes or no. Its comment, and the comment on
`Driver.Start`, say that a resume either keeps every process or returns an
error, that `ErrMemoryLost` means the processes are gone, and that any other
error leaves the caller to read `Driver.State`.

### 4. `Engine.Stop` of a paused VM that is deaf ends with the VM stopped

`Engine.Stop` still resumes a paused VM first, so that its guest can write out
its data. If that resume returns `ErrMemoryLost`, the VM is already stopped.
`Engine.Stop` returns an error that wraps `ErrMemoryLost` and says that the VM
is stopped but was not shut down in order. It already reports a VM that it had
to force off as an error, for the same reason.

ADR 26-11-21-438 §6 says that when the resume fails, the VM stays paused. That
is replaced. After `ErrMemoryLost` the VM is stopped. After any other error it is
usually still paused, but it may be running or stopped, as §3 says.
`Engine.Stop` then reads the state, and its error says which one it found.

### 5. A person reports the hang to Daytona, once

The hang is a fault in Daytona's service, so we report it. The driver never
sends a report itself.

- **Who.** Someone the owner names sends it.
- **What.** The report gives the region, the sandbox IDs, the UTC time of each
  resume, the calls that hung, the status Daytona reported, and the counts from
  Context. It asks whether a deaf sandbox can be detected through the API, and
  whether it can be brought back with its memory.
- **When.** The live runs in §6 collect sandbox IDs and times. The report goes
  out with those, because the runs of 2026-12-11 recorded none in the
  repository.
- **Record.** The date of the report, and any reply, go in
  `pkg/machine/daytona/DESIGN.md`. Sandbox IDs stay out of the public
  repository and its issues.

### 6. How it is proven

**Against the fake Daytona, in CI.** Its toolbox can already be made to hang.
Tests cover:

- a deaf resume, which returns `ErrMemoryLost`, leaves the VM stopped, and
  boots on the next `Start` with its disk intact;
- each condition in §2 being false while the sandbox runs, which pauses it again;
- a sandbox that stops by itself after the resume, which returns
  `ErrMemoryLost`;
- a stop that fails, which does not return `ErrMemoryLost`;
- `Engine.Stop` and `Engine.Remove` with force on a deaf paused VM;
- the error crossing a served driver.

**In the conformance suite.** `machinetest` gains a setting that says why a
driver's provider may lose a guest's memory on a resume. Only the run against
Daytona itself sets it. A driver without the setting fails on `ErrMemoryLost`.

With the setting, a resume in `pause-and-resume` or `paused-read-and-resumed`
that returns `ErrMemoryLost` is checked: the VM reads stopped, a file written
before the pause is still there after the next `Start`, and the earlier process
is gone. The suite logs the loss and runs the subtest again on a new VM, at
most three times in all. The subtest passes only if one run keeps its process
through every resume. A driver that always loses memory therefore fails.

**Against Daytona itself.** `TestConformance/pause-and-resume` passes 20 times
in a row. The runs count resumes and deaf resumes separately, which gives the
rate that Context lacks. If no resume goes deaf in those runs, a loop of pauses
and resumes continues until one does, up to 200 resumes. The proof table in the
root `DESIGN.md` records the counts. If no deaf resume was seen, it says that
this outcome is proven only on the fake.

**A long pause is tried before the change ships.** A probe that calls Daytona's
API directly takes a sandbox that went deaf at a resume, keeps it paused for at
least an hour, and resumes it. If its toolbox then answers with its processes
still running, §1 is wrong to discard the memory, and this ADR is revised before
the code merges. If no deaf resume turns up to try this on, the implementing PR
says so.

The 20 runs, the loop, and the probe use the company's Daytona account. The
owner agrees to that use before they start, and the implementing PR links to the
agreement.

### Left to implementation, open

- The name of the `machinetest` setting.
- How the driver tells silence from the other failures in §2. Its `errDeaf`
  can't be the only test, because a cancelled caller gets it too.
- What `Engine.Start` returns when it could not read the state before it called
  the driver, and so does not know that the VM was paused.
- How `TestPause` in `internal/e2e` handles `ErrMemoryLost` against Daytona. It
  requires two resumes to succeed, so a deaf resume fails it today.
- The timeout of the live conformance run. It must be long enough for the
  driver's full repair of a deaf boot, which 5 minutes may not be.
- How the report reaches Daytona. We found no documented address for one.

## Alternatives rejected

- **Fail and pause again, as now.** This keeps memory that nothing we tried can
  reach. The VM can't be started or stopped, and the user's way out deletes the
  disk, which holds more of their work than the processes do.
- **Restart the sandbox and return success.** The caller asked for a resume and
  would get a boot. `Start` returns either a machine or an error, so a success
  has no place to say that the processes ended. A flag in `Capabilities` can't
  say it either, because it describes the driver and not one resume.
- **Restart the sandbox and return an error with the VM running.** A caller
  reads an error from `Start` as a VM that did not start. discobox stops a
  machine whose start failed and which still runs. The restarted VM would also
  run without the service file that `Engine.Start` writes at every start,
  because it writes the file only after the driver's `Start` succeeds.
- **Pause and resume once more before giving up.** It never worked in 5 tries,
  and it makes a failing `Start` more than a minute longer.
- **Wait longer.** A healthy toolbox answers within 2 seconds, and a deaf one
  was still silent after 9 minutes.
- **Keep the VM paused, and add an option that discards its memory.** The user
  would decide when the memory goes. But every program that calls `Start`
  would need to handle a stuck VM, and the only useful choice would be to
  discard. This becomes the better design if Daytona gives us a way to bring
  the memory back.
- **An error of the daytona driver's own.** docker and `Engine.Start` already
  end a resumed VM this way. A caller should not need to know the driver to
  learn that its processes are gone.
- **Accept `ErrMemoryLost` from every driver in the conformance suite.** A
  driver that broke its resume would then pass.

## Consequences

- A deaf resume no longer leaves a VM stuck. The user sees one failed start,
  and the next start boots the VM.
- A resume on Daytona can lose the guest's processes. `docs/drivers/daytona.md`
  says so.
- A fault in Daytona's network that keeps the toolbox silent for a full minute
  looks the same as a deaf sandbox. A VM resumed during that fault loses its
  memory, even if a later resume would have worked.
- Callers of docker's `Start` and of `Engine.Start` can detect a lost memory
  without reading the error's text.
- discobox freezes sleeping sandboxes on drivers that can pause. Before it
  uses the daytona driver, it should handle `ErrMemoryLost` by starting the
  machine again as a new boot. discobox-ai/discobox#2362, which links the
  daytona driver into discobox's pools, is where discobox does that.
- When this is accepted, the status of ADR 26-11-21-438 notes that §4 here
  replaces part of its §6, and that §6 here lets a live run against Daytona
  repeat the check in its §8 that a process survives a resume.

## Deferred

- **Keeping the memory of a deaf resume.** Revisit §1 if Daytona fixes the
  hang, or gives a way to detect it or to reconnect to the sandbox without
  ending its processes.
