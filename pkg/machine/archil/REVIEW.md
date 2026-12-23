# pkg/machine/archil review notes

- **Every Archil listing is read to its last page.** `GET /api/disks` pages
  by `nextCursor`, and a listing read short is a failed one that reads as
  success: an inventory that ends early misses retained disks. `GET /api/sandboxes` is followed the same way,
  though Archil sends every sandbox at once today, and a cursor that comes
  back again fails the listing rather than end it. The fake API pages both
  two at a time under the conformance suite. A lookup of one name uses
  Archil's `?name=` filter instead of a listing.
- **Asking about a VM changes nothing about it.** `Engine.State` reads
  every VM a listing shows (State), so neither State nor Attach resumes a
  paused sandbox or starts a watcher; only Start resumes it (an Attach of
  one is `machine.ErrPaused`, so no guest operation reaches it), and only
  `Done`/`Err`/`Kill` watch. A poller started by Start, or a resume by
  `ps`, ran for as long as an embedder kept the VM.
- **A stop's outcome is judged by the call that asked it, on its ctx.** The
  machine's watcher keeps its first answer and ends only when the sandbox
  does. Judging a restart there made a second `Kill` repeat the first one's
  error, and a `Shutdown` that started the watcher left it polling after it
  gave up (vm#403). Anything a stop reads from Archil, the token listing
  included, takes the caller's ctx.
- **One `stopped` read does not mean a sandbox with a port token stays
  stopped.** The polls a caller of the machine relies on need two, the
  watcher's as well as `stopEnded`'s. `stopAndWait`, for the driver's own
  stops, still takes one. In `Destroy` the tokens are revoked first. A stop
  after a failed `Start` or refence has no such revoke. The watcher closed `Done` on one read, so
  `Booted.Shutdown` could report success before the restart (a review of
  vm#403 found it).
- **A `running_at` read from a `pending` sandbox is no baseline for a
  restart.** Archil sends null (seen 2026-12-23), so the start under way
  reads as a restart once it ends. A stop waits for the start first
  (`startEnded`).
  Archil was seen to accept a stop of a pending sandbox, so the fake's 409
  hides this unless the test sets `takePendingStop`.
- **Output waits for its reader, and a kill ends the wait.** A process's
  unread output is bounded (`pipeLimit`), so the WebSocket reader blocks
  behind a slow writer, and `Kill` aborts the buffers so a reader that has
  gone away never holds the connection's goroutine.
- **The fake process API sends frames as Archil does.** An output frame's
  offset counts both streams together, one cursor for the process (the
  SDK's `SandboxProcess._cursor`). A fake with an offset per stream passed a
  driver that kept a cursor per stream, a protocol Archil does not speak.
- **Archil drops process output that outruns its connection.** It keeps a
  bounded buffer per process and skips ahead, so a 16 MB burst read at full
  speed arrived with 6 MB missing and exit 0. Bulk data out of a guest goes
  a requested chunk at a time (`execcopy.CopyOutScript`, as the
  SDK downloads a file), in an exact process (`ExactOutput`), and fails at
  the first gap a later frame shows, since it would
  otherwise wait for bytes that never come (a chunk whose tail was dropped
  shows none, and still waits: a chunk is kept well under the buffer Archil
  overran, about 1 MB, for that reason); a process whose connection ended
  without an exit is still killed in the guest; an exec whose output has a gap fails once it exits
  rather than pass a short stream as whole. The fake that serves the
  copy out drops part of a chunk to prove it (`TestCopyFrom`).
- **A fork is always sent its labels.** Archil copies a source's labels to
  a fork given none, so a fork would carry its source's VM name and pool.
  The fake copies them as Archil does, so a fork sent none shows.
- **A label is what a VM is; a name never is.** Every listing, lookup, and
  Destroy finds a VM's sandboxes by its labels and picks the VM with `vms`
  (ADR 26-11-24-905 §3), so a new path that reads a sandbox's name to find a
  VM, or picks one of several by anything else, reports an older release's
  upgrade leftover or a lost race as the VM.
- **Every name sent to Archil is checked against its OpenAPI limit.** A
  sandbox's is 63 characters, a disk's 100; a name past one fails with
  Archil's raw 400 after the checks passed it.
- **A guest script runs on BusyBox as well as GNU.** A base without apt
  and without systemd (Alpine) is refused at Create now, but one with
  systemd may still carry BusyBox's tools. Alpine was the case that showed
  it: copy-in passed GNU tar's `--no-overwrite-dir`,
  and every Alpine VM failed to start, since Start writes the service file
  with it. A chunk read from a pipe with BusyBox's `head` takes more than it
  asked for (stdio), so copy out reads a regular file with `dd`. Run a
  changed script under BusyBox's `sh`, `tar`, `head`, and `dd`, beside
  util-linux (`busybox sh` on a Debian base with `busybox` installed).
- **A copy in never hands tar a directory entry.** GNU tar, as root, sets
  an existing directory an entry names to `0700` while it extracts and
  restores it only when it finishes, so a copy killed with SIGKILL (Archil's
  kill) left `/opt` at `0700` for good (vm#259). `execcopy.Filter`
  takes the directories out and `execcopy.CopyInScript` makes the missing
  ones itself; a change to either keeps `execcopy`'s kill test passing,
  with BusyBox too.
- **A data disk is its VM's by the sandbox, never by name alone** (ADR
  26-12-09-454). Ask `ownedDisk` of the sandbox that is the VM: a root-only
  one has none, whatever disks are named like it, and a disk with no sandbox
  is kept. A new sandbox an older release's upgrade left for a VM that has
  one lacks the root-only label, and is still that VM's.
- **A delete that failed may have been taken.** Archil can delete a sandbox
  though the call errors (a dropped connection, a cancel). Anything that is
  found only through that sandbox, such as its data disk, is read back and
  finished there (Destroy): a retry finds no VM and reports success.
- **A data disk is mounted by one sandbox.** Mount it only on the sandbox that
  is the VM (`vms`), never on an older release's upgrade leftover while the
  old root lives.
- **Nothing replaces a VM's root** (ADR 26-12-17-654). A change that gives a
  VM a new sandbox and keeps its name or its data disk is `Upgrade` again,
  and the ADR rejected that. Disks come back only through a new ADR.
- **The gated tests build the driver too.** A change to how the fake's
  driver is made (`fakeAPI.driver`), or to what `Create` accepts, is run
  through `go tool task test:archil:container` as well: CI skips
  `TestSystemdInAContainer` and `TestSystemdServiceEndsAtItsStopSignal`, and
  ADR 26-11-28-860's first version broke both with a green `ci`.
- **The fake API (`fakeapi_test.go`) answers as Archil was seen to.** A
  name taken is `sandbox_name_conflict`, a fork boots at once with its
  source's mounts and policy and takes no mounts of its own, a sandbox with
  forks is `sandbox_has_forks`, a policy is set only on a running sandbox, a
  disk's create answers the disk of its name with 200 (201 when it made it),
  a disk is deleted even while a running sandbox mounts it (seen
  2026-11-24), and a policy that denies by default allows
  `mount.*.archil.com` and `data.*.archil.com` while the sandbox has
  mounts, whatever policy is set (`mountedPolicy`; seen 2026-11-26). A behavior added to the driver is added to the fake
  from what Archil does, checked on Archil, not from what the driver
  expects.
- **The fake reads the driver's command lines with sh, not a Go parser.**
  `parseLine` gives the line to `sh` with its `exec` made a `printf` of
  each word, so a word the driver quotes wrong reaches the fake as a guest's
  shell would run it. A parser written from the driver's own idea of the
  line agrees with the driver's mistakes, as boxd's fake did (the root
  `REVIEW.md`); `TestCommandLinesAreWhatShRuns` round-trips words that need
  quoting.
- **The fake writes an executable it runs once, in `TestMain`, never per
  call.** A fork elsewhere in the test process can hold the file's write
  descriptor as it is run, and the exec fails with ETXTBSY ("Text file
  busy", vm#343). `fakeClient` is the services client, written that way.
- **Keep port 7302 token-only.** Create sets `enable_service_ingress: false`
  and exposes no port. A request without a token must neither reach the
  guest nor wake it. A change that exposes a port, or mints a token
  anywhere but `Service` and `hostname`, opens the machine to the internet.
  `hostname` mints one on a fence's target only to learn its hostname. That
  token is never used or returned, is revoked at once, and lasts a minute
  (`lookupLife`), so its revoke may fail without failing the call (ADR
  26-12-17-180 §5).
- **A labeled sandbox is never booted open.** A fork's labels, which name its
  fence's target, are written before its policy, so a `Create` cut short
  between them leaves a sandbox that names a target and reaches everything.
  Start refuses it while it is stopped or paused. Start fences one that runs,
  which is what the cut leaves, and stops it if the fence is refused.
  A check that takes an open policy for "not our fence" starts it open: a
  review found that.
- **The driver keeps no token.** A token's secret is returned once; a
  driver that cached one would keep state (ADR 26-10-23-417). Every path that deletes,
  freezes, or forks a sandbox revokes its tokens first, and a revoke that
  fails fails the call.
- **The fake keeps tokens worse than Archil does, on purpose.** They outlive
  their sandbox and a fork copies its source's, where Archil was seen to do
  neither (2026-11-18), so a revoke the driver drops shows as a token left
  honored. The fake's comment says so.
- **The fake refuses a stop of a `pending` sandbox with a 409, and Archil was
  seen to accept one** (once, 2026-12-22). The fake refuses it so that tests
  cover a refused stop (vm#256). Don't take the fake's 409 as proof of what
  Archil does. The tokens above and this 409 are the two places where the fake
  departs from what Archil was seen to do.
- **Every line a guest operation sends enters systemd's namespaces.** A
  process the driver starts runs in Archil's, where `systemctl` reaches no
  systemd and `/run` is not systemd's; only `ensureScript`, which makes
  systemd run, `haltScript`, which kills it, `supervisorScript`, which asks
  Archil's supervisor why systemd is gone and so must answer without it,
  and the readiness `true` may run there. A new guest script
  goes through `command`, and the fake refuses a line that does not.
- **Create and Start don't wait for systemd's boot, so nothing after them
  may assume it is done.** They return once systemd's process can be
  entered. Whatever needs a unit, or `systemctl`, waits for it by asking
  `systemctl is-system-running` again, not with `--wait`, which sent early
  in a boot returns at once with `offline` or a bus error, or hangs (seen
  on boxd, 2026-11-16).
- **Nothing installs at a boot.** systemd is installed at Create, under the
  fence, and the boot service only runs it: a VM fenced from its mirror
  needs a base with systemd, and a boot must not depend on the network.
- **The fake container harness stands in for Archil's supervisor.**
  `fakeArchilClient` and `fakeInit` (`container_test.go`) play what vm#86
  saw of `archil-client services`; a change to how the driver uses it is
  checked on Archil, not against the stand-in alone. A stand-in command a
  test needs plays what Archil was seen to do, not what suits the test:
  its `services stop` disables the service, as Archil's does, so no
  later boot of that VM, or of a copy of it, runs systemd (vm#294).
- **Exit 1 from `services get` does not prove the service is missing.**
  Archil's client also exits 1 when it cannot reach the supervisor (vm#383).
  `machine.ErrGuestInitMissing` tells a caller that the root does not boot as
  it is, so only the client's `service not found` may lead to it
  (`serviceMissing`). The error does not say that the root's data is gone. A
  caller keeps the root for repair and does not discard it on this error.
- **A command entered into systemd's namespaces stays in its nsenter's
  process group.** Archil's kill SIGKILLs the group (seen 2026-11-21: no
  trap ran, and nothing was left), and that is what ends a killed command
  in there; `nsenter` forwards nothing. Don't `setsid` or change the group
  on that path. `setpriv --pdeathsig TERM`, set again under `runuser`
  (whose fork and change of account clear it), covers `nsenter` dying
  alone. So no guest operation (`command`'s scripts) cleans up in a trap,
  which that SIGKILL never runs: a file it makes is unlinked once open, as
  copy out's tar is (vm#198). A claim that a killed one leaves nothing
  behind is proved with Archil's own kill, on Archil: the 2026-11-03 run
  claimed it of a trap that kill never ran.
- **The exec and copy watchdog owns only its process group.** Archil keeps
  processes after disconnect. Their renewable lease keeps no linked file
  once the command starts. A renewal checks the token on an open file
  descriptor before touching it, and requires a response from the command
  socket when its reader can read a pong. Keep watchdog output and the lease marker out of command streams.
- **No stop waits on the guest.** Archil's stop gives each service of its
  supervisor a grace of about 30 s after TERM, so a service that ignores
  TERM holds every stop that long (vm#217). The systemd service ends at
  TERM, and every stop the driver asks of a running sandbox runs
  `haltScript` first; a new path that stops one goes through `stopAndWait`
  or the machine's `Shutdown` or `Kill`. The container fake's stop plays
  that grace and fails the test where a service outlives it.
- **No error or debug line holds a signed URL's query.** The query is a
  token. An error from the HTTP or WebSocket client quotes the whole URL, so
  a new call to a signed URL passes its error through `withoutQuery` before
  it wraps, logs, or returns the error. `withoutQuery` cleans only the
  request's own URL, not the cause, so the call also uses `refuseRedirects`:
  Go's client puts a malformed `Location`, which may repeat the token, in the
  cause.
- **A lost connection says nothing of the command.** It is
  `errConnectionLost` (`machine.ErrUnavailable`), and only what is safe to
  run again, though an earlier try still runs, goes through `rerunLost`.
  Never add a request's command, or `ensureScript` (two `apt-get`s).
- **A 409 on stop is not a stop.** A 409 is a sandbox Archil will not stop
  as it is, or one that changed under the call. The driver once took every
  409 as success, which can leave `Kill` waiting on a stop that was never
  accepted. One such hang, whatever its cause, lasted 47 minutes
  (vm#256). A stop goes through
  `stopAccepted`, which reads the sandbox again, and every wait for a state
  is bounded (`waitFor`, `Kill`'s `killLimit`), never a bare wait on the
  watcher: a caller may pass `context.Background()`.
- **A wait on a `pausing` sandbox also ends at `running`.** Archil can give
  a pause up, and a wait that named only `paused` held `Start` for its
  caller's 10 minutes (vm#387). A stop waits through `pauseEnded` before it
  decides whether to run `haltScript`, since the guest may be running again.
- **`State` and `Attach` never answer that a `pending` sandbox is stopped.**
  `Engine.Stop` reports success on that answer, and the sandbox then runs
  (vm#362). Both read the sandbox through `settledSandbox`. When you change
  what `State` answers, check every caller of `Engine.State`: `Start`,
  `Remove`, and `Commit` each decide by it.
- **A stop the driver waits on is bounded by `stopLimit`, not `waitLimit`.**
  A sandbox that took its stop and runs on held a create in "starting" for
  minutes (vm#295). A new wait for a stop the driver asked goes through
  `stopAndWait`, which asks again at `stopLimit` and fails at the second
  with Archil's status. Don't make it one ask, or shorten it: a stop on
  Archil itself took a minute, and a one-minute bound failed a create whose
  sandbox stopped just after it (2026-12-09).
- **A failed create says what it left.** `made.undo` returns why a sandbox
  it could not delete is left, and Create's error carries it; a dropped
  undo error once read "may still be running" of a sandbox it had removed,
  and said nothing of one it left (vm#295).
- **A flush before a stop comes after the kill.** Archil's client loses
  writes it has not sent when the machine stops, so `haltScript` kills
  systemd before it runs `sync` and `archil sync`: a flush taken while the
  guest's units still run leaves their next writes unflushed. Don't stop the
  service with `services stop` to keep the supervisor from running it again:
  that disables it, and the next boot would start no systemd.
- **The fake runs a command through `runWithStdin`, never `cmd.Stdin` set to
  the fake's `io.Pipe`.** `exec.Cmd.Wait` waits for the copy of such a stdin,
  which ends only when the pipe is closed, so a command that exits with its
  stdin open was never reported (vm#327); the helper copies in a goroutine
  `Wait` doesn't wait for. `fakeProc.kill` still closes the pipe, to end that
  goroutine. A test
  of ending a process waits until the command has printed, so it has
  started (`halt_stdin_test.go`).
