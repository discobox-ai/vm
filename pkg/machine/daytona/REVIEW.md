# pkg/machine/daytona review notes

- **Output made whole from a command's log is text only.** The toolbox
  gives a command's output twice: streamed as raw bytes over a WebSocket,
  and as its logs, JSON strings in which `encoding/json` writes every byte
  that isn't UTF-8 as U+FFFD (3 bytes). The first version topped up a
  stream that stopped early by offsetting the streamed byte count into the
  logs. For binary output (`cat /bin/ls`, a `tar` to stdout) the two
  lengths differ, so it appended replacement characters after output that
  was already whole, or cut the tail at the wrong place, and exited 0.
  `streamed` now follows the stream in the log's form (each invalid byte a
  U+FFFD, a rune split across messages held until it is whole) and keeps a
  hash of it. The log is used only past what the stream gave, only where it
  agrees with it, and only for text. A rest after output that wasn't UTF-8,
  or one with U+FFFD in it, fails the exec instead
  (`TestBinaryOutputIsWholeOrAnError`).
- **The listing shows every sandbox of the pool, to its last page.** It is
  how `Check` and `Instances` see the pool, and the only way a reaper finds
  a VM to remove. Daytona leaves a sandbox in `error` out of
  `GET /api/sandbox` unless asked (`includeErroredDeleted`), so a VM whose
  sandbox failed was found by its name but never listed, and never
  removed. The driver asks for it. A cursor that comes back again fails the
  listing, since each page has a timeout but the loop didn't, as archil's
  does. The fake pages two at a time under the conformance suite, and hides
  errored sandboxes as Daytona does (`TestListingReadsEveryPage`).
- **The fake reads command lines with sh, and runs the driver's scripts.**
  The first fake split each line with a Go parser and acted the info and
  copy scripts out in Go, so none of the three scripts the driver sends had
  run in a test, and a quoting mistake would have been agreed with (the root
  `REVIEW.md`, from boxd's fake). `parseCommand` now gives the line to `sh`
  (`TestCommandLinesAreWhatShRuns` round-trips words that need quoting),
  and `runScript` runs each script with `sh`, its paths resolved below the
  guest's root and a `hostname` stub first on `PATH`; breaking any of the
  three scripts fails `TestConformanceFakeAPI`. `sudo -n` and `env -C`,
  which wrap every line, are read but not run, since the test's host has no
  root to give: DESIGN.md lists them as not checked against Daytona.
- **Exec's output can't carry the toolbox's marker runs.** The stream marks
  stdout and stderr in-band (`01 01 01`, `02 02 02`), so binary output that
  holds either run is split at it. The toolbox's logs come from the same
  framed log, so they likely agree and the exec ends 0 (an inference, not
  seen on Daytona). This is Daytona's framing, not the
  driver's: DESIGN.md and docs/drivers/daytona.md say exec's output is for
  text and files go through `cp` (the files API). A change that sends
  binary data through exec, rather than `CopyFrom`, brings this back.
- **A create sends every idle interval, by name.** Daytona stops a sandbox
  idle for 15 minutes, and pauses an idle linux-vm one after 60 when
  neither interval is given, so a VM left running would stop or pause
  behind its caller's back. `createSandbox` always sends
  `autoStopInterval: 0`, `autoPauseInterval: 0` and `autoDeleteInterval: -1`,
  without `omitempty` (`TestASandboxIsMadeToKeepItsPower`). A field added
  with `omitempty`, or dropped, brings Daytona's default back.
- **A copy out's tar is private, and the toolbox's.** It is made as root
  under `umask 077` (a copy of a root-only path stays so), then given to
  the user sudo was run by (`SUDO_USER`), since the toolbox downloads as
  that user: root's alone, Daytona answered 403 "permission denied" and the
  copy failed, on the first real run. A tar that can't be given is removed
  (`TestCopyOutGivesTheTarToTheToolbox`). That 403 is `fs.ErrPermission`,
  not a refused key (`TestStatusErrors`).
- **Destroy waits for the listing, not only the read.** Daytona's listing
  lags its reads: on a run against Daytona (Dec 4, 2026), a deleted
  sandbox read 404 by its ID and was still listed half a second later, and
  the suite's sweep failed the run for a VM left behind. `waitGone` now
  waits until `api.listed` no longer shows the sandbox
  (`TestDestroyWaitsForTheListing`, whose fake keeps a deleted sandbox in
  its listings). A path that deletes a sandbox and returns at the 404
  brings the leftover back.
- **A committed VM is found by its snapshot's name, nothing else.**
  Daytona's snapshots take no labels, so `Instances` and `findCommitted`
  read the pool's prefix (`dvm-<pool>--`), and only active snapshots: a
  pending one is a commit in flight, which its sandbox still stands for,
  and which that sandbox's `Destroy` deletes. Daytona's name filter matches
  anywhere in a name, so `api.snapshots` checks the prefix itself. A change
  that lists a snapshot not yet active, or trusts the filter, lists a VM
  twice or another pool's.
- **A VM is found by its ID first.** Daytona's lookup by name lagged a
  create, and `internal/e2e` failed a VM made started and attached at once
  as not found. `findInstance` reads the instance's ID, checks the labels
  are the pool's and the name's, and only where the ID finds nothing falls
  back to the name (a committed VM's ID is its snapshot's). `Instance(name)`
  has only a name, so a lookup of a VM made a moment before can still miss
  it there.
