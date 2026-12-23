# pkg/machine/local review

- **A shim client made per call keeps no connection.** `openShim` runs on
  every Attach, stop, and kill, so its `http.Transport` disables keep-alives:
  one kept idle would hold a descriptor in the caller and a goroutine in the
  shim per call, without end in an embedder that runs for days. A review
  found the leak once.
- **A boot holds its admission until its machine is done.** Every path that
  runs a guest goes through `admit`: `boot`, and `Install`, since vz's
  install runs its installer and the installed system. A new one must too,
  or the cap is exceeded deep in the hypervisor with no `ErrCapacity`. A
  machine `boot` returns is wrapped so its `Done` closes, and its `Kill`
  returns, after the release (a review found `Kill` returning first), and it
  passes `local.HostListener` through: anything the shim asserts on a
  machine must reach the hypervisor's.
- **Legacy storage records and files must survive.** Boot, clone,
  Commit and Destroy refuse records with a legacy data or cache field
  or an unfinished root replacement. The same guard protects old
  `machine.next`, `machine.old` and `next.ready` files.
- **Whether a process still runs is asked of a lock it holds, never of its
  PID alone.** A process ID is reused, within minutes on Windows and after
  any reboot, so a PID check alone takes a dead install for a live one:
  hidden from `ls`, refused by `rm`, its name taken for good. An install
  holds `install.lock` for its whole run, and is in progress only while
  that is held and its PID alive (`readInstalling`); a check that creates
  the lock file is not one (`fsutil.Held`). A review found the PID check
  standing alone.
- **A shim outlives the binary that started it, so a new route has a plan
  for an old shim.** An instance started before an upgrade keeps its shim
  until it stops. `/kill` falls back to a stop; `/display` turns the old
  shim's 404 (`errNoRoute`) into "restart the instance". A review found a
  new route with no plan twice.
- **A nil `*shimMachine` is never returned as a `machine.Machine`.** The
  interface holding a nil pointer is not nil, so a caller that checks
  `m != nil` calls into it. Return an untyped nil with the error, as
  `Attach` does.
- **The relay to a target cannot refuse.** The shim's listener has accepted the
  guest's connection before it can know the target is stopped, so the guest
  connects and reads EOF. Write it that way wherever it is described.
- **The driver finds the target itself, whatever the engine checked.** The
  shim dials the target with the owner's privileges, so `Create` resolves the
  name, and refuses another pool's to an issued key, before it writes the
  record. A target taken on trust from a served client would let one pool
  reach another's.
- **A record field that restricts a VM is never dropped, only read as
  stricter.** `egress` and `forwards` are still read from the records an
  earlier release wrote, because a VM whose fence this build no longer knows
  would otherwise boot open.
- **A shim's protocol moves with what it serves.** A change a shim of
  another build would misread, to `/guest` or `/dial` or what they carry,
  raises `shimProtocol`; a change to `guest.Protocol` reaches the relay by
  itself. The part of a shim that lasts (`shimState`'s PID, socket, address,
  token, and service, and `/status`, `/stop`, and `/kill`) never changes, or
  an engine could not stop a shim of another build.
- **Keep inherited fields on clone and commit.** Fill missing old
  fields from the hypervisor where it can still read them.
  `TestInstallRecordsItsRelease` checks the release copied from an install.
- **Every way out of `Start` after the shim is spawned settles it.** Only an
  attached shim is told it is started (`startedShim.started`); every other
  return abandons it (`startedShim.abandon`), or a shim booting slower than
  its caller waits holds a guest and its slot behind an instance that reads
  as stopped. A review found a deadline that left one running (#130).
- **Killing a shim's process does not stop its VM.** An HCS VM belongs to
  vmcompute, and a fake guest is a child of the shim; only a vz or libkrun
  VM dies with it. A shim is ended through its boot (its lifeline, its
  context) or its control API, never by killing its process, or the guest
  runs on with no shim, no `shim.json`, and its slot released. A review
  found a give-up that killed the shim (#130).
- **A removal's kill has its own deadline.** `Engine.Remove` with force
  calls `Destroy` after a stop that failed, with no deadline, and vz's and
  libkrun's `Kill` ignore their context. An unbounded `/kill` hung `rm -f`
  (a review of vm#403 found it).
- **A removal waits for every process that holds the instance's files,
  not only for its machine.** A shim lets go of `boot.lock` and `shim.json`
  before it exits and holds `shim.log` to the end, so `Destroy` waits on
  `shim.lock`, which the shim holds until the operating system releases it
  at exit, and `Start` waits on it before spawning the next shim. Whatever
  else a shim opens in the instance's directory is held under that lock
  too; a lock released before exit reopens the gap, and so does an unlock
  func dropped, since the garbage collector closes an unreachable
  `*os.File` and with it the lock (a review found that one; the test runs
  the shim under `GOGC=1`). Linux unlinks an open file, so only Windows CI
  shows it (vm#166).
