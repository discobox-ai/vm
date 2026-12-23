# pkg/machine/archil

A VM is the live sandbox its labels name, and nothing else is kept (ADR
26-11-24-905, ADR 26-11-03-606). See
[docs/drivers/archil.md](../../../docs/drivers/archil.md).

Archil's sandboxes are Firecracker microVMs behind a REST API, beside disks
the provider mounts in them. A sandbox's name and labels never change, and
its labels are all a VM needs. The driver has no agent in the guest and
nothing on the host, and the guest runs systemd (ADR 26-11-20-447):

- **A driver is one region's**, its configuration's `region`, which is
  required, as boxd's is: each region is its own control plane, with its
  own sandboxes and disks, so a pool sees only its region's VMs, and a
  default that changed would lose sight of VMs still billed in the old one.
  `aws-us-east-1` is where a pool made before it was required keeps its
  VMs, and the refusal says so.
- **A VM is the live sandbox labeled with its pool and its name**
  (`ai.discobox.vm.pool`, `ai.discobox.vm.instance`; `names.go`), found by
  Archil's label filters, which AND: a pool's with one, a VM's with both. A
  sandbox's name is never read for what it is, and one with neither label is
  no VM. Each sandbox also carries `ai.discobox.vm.from` for a copy, which
  is how a listing reports `From`, since Archil keeps nothing of it. Archil
  sets labels only when it makes a sandbox, and a fork given none copies its
  source's, so a fork is always given its own. The guest sees none of them
  (seen 2026-11-21: not in its environment, its kernel command line, or its
  disk). The ingress mark stays in the network policy.
- **One sandbox is each VM** (`vms`, ADR 26-11-24-905 §3): a new sandbox an
  older release's upgrade made is labeled `ai.discobox.vm.replaces` with the
  old one's ID, and is not the VM while that one lives. Nothing makes such
  a sandbox now, and the driver still reads one an older release left (ADR
  26-12-17-654 §4). Of the rest, the oldest is the VM, then the lowest ID. A create names its sandbox `dvm-<pool>--<name>`, so Archil
  refuses most races (`sandbox_name_conflict`, `machine.ErrExists`), and one
  that finds an older sandbox of the VM once its own is made removes its own
  and is `ErrExists`. A sandbox's name is at most 63 characters, so a pool
  and a name are at most 57 together.
- **A new VM keeps its workspace on its root** (ADR 26-12-09-169). A fresh
  create or fork labels its sandbox root-only. No create mounts or deletes
  a disk found by name.
- **A VM that has a data disk keeps it until it is destroyed** (ADRs
  26-12-09-454 and 26-12-17-654): the VM's sandbox lacks the root-only label
  and the disk `dvm-<pool>--<name>--data` exists. Each cold start mounts it
  at `/.discobox/data`, and Service and the guest's operations
  are as any VM's. Nothing gives it a new root. An older release's upgrade
  stopped after it deleted the old root left a new sandbox without the
  root-only label and without the mount; it is the VM, and its next cold
  start mounts the disk (`startMounts`). Destroy deletes the disk after the
  sandboxes, so a destroy refused for forks keeps it, and with no sandbox
  left it is kept. Once Destroy has deleted the VM's sandbox it deletes the
  disk though its caller gives up, since no retry would find it.
  Commit and being the source of a VM are refused. A sandbox that records a mount and has lost its disk is not cold
  started. The `dataDisk` setting of a configuration made before is retired (ADR 26-12-10-516):
  accepted, and ignored.
- **A fresh VM** is a sandbox of `Config.Base`, an OCI image, or of
  Archil's default image. **A VM created from another** is a fork of its
  sandbox, which must be stopped and have no mounts, since a fork boots with
  its source's. A fork keeps its source's size: another is refused. Either
  way Create sets the spec's fence and ingress mark and reads them back,
  exposes no port, and stops the sandbox, or, asked to, leaves it running;
  a fork has every token it carried revoked first.
- **Commit** revokes the stopped sandbox's port tokens and leaves its root
  intact. Nothing records the commit; the caller never starts it again.
- **Copies chain.** A fork pins its source, so Destroy of a VM with forks is
  `machine.ErrInUse`, as hcs's chain is.
- **Every guest runs systemd** (`systemd.go`), as PID 1 of a PID and mount
  namespace of its own below Archil's init, which runs nothing of the
  image's. While Create's sandbox runs, under its fence, `ensureScript`
  installs systemd with apt where the base has none, and registers it once
  as the service `disco-vm-systemd` of Archil's supervisor in the guest
  (`archil-client services`), which starts it at every boot, however the VM
  was started, and again when it exits. A base with no `apt-get`, or one
  fenced from its mirror, fails Create naming `/lib/systemd/systemd`. A fork
  carries the root and the service. Create and Start each return once
  systemd's process runs, so a guest operation can enter its namespaces, and
  not once its boot is done: as on any machine, systemd may still be booting
  when the guest is reached, and a caller that needs a unit waits for that
  unit. A Create not asked to start then stops the sandbox with
  systemd's first boot perhaps not done, as any stop may find it: systemd commits the machine ID only
  once a first boot completes, so the next boot, of the VM or of a copy, is
  a first boot again and does what was left. Only Create registers, where
  `services get` says there is none (exit 1; any other exit code fails, rather
  than risk a second systemd): Start installs and registers nothing, and
  leaves a VM whose systemd is not launched within a minute stopped. Once
  that minute has passed, and before the stop, Start asks the supervisor for
  the service. A caller that gave up sooner gets no such answer, since the
  supervisor may not have read its services yet. If the supervisor
  does not have it, Start's error wraps `machine.ErrGuestInitMissing`:
  Archil lost the root and booted a blank one, something in the guest deleted
  the service, or Create was cut short before it registered the service. No VM from before
  this exists to migrate. The guest's root is made shared and
  systemd's mounts its slaves, so a disk Archil mounts after systemd starts
  reaches its units.
- **Every guest operation enters systemd's namespaces** (`enterScript`):
  the line finds the process whose PID in its namespace is 1 and runs the
  request through `nsenter --all`, `cd` to its directory and `runuser` for
  another account. Archil's kill SIGKILLs the process's whole group, which
  the command stays in, so it ends in there too (seen 2026-11-21); should
  `nsenter` alone die, `setpriv --pdeathsig TERM` (set again under
  `runuser`, whose fork and change of account clear it) sends the command
  TERM. Once in systemd's namespaces, before anything of the request's, it
  writes a marker to stdout that the driver cuts out (`enteredMarker`,
  `process.output`), holding what comes before it (a terminal's echo). A
  process that exits without it never ran a shell in systemd's namespaces
  (systemd not running, which the line says, or exited before `nsenter`
  entered it, or `nsenter`, `setpriv` or `sh` failing there), and fails with
  `machine.ErrGuestNotRunning` and what it said, whatever its exit status:
  a command can exit 125 itself, so the status cannot tell them apart. One
  killed, or whose output Archil dropped, fails as before.
- **The report says why systemd is gone** (`Driver.Report`, `report.go`):
  while the sandbox runs, one `machine.ComponentGuestInit` component,
  `disco-vm-systemd`, whose details are `archil-client services get`, and
  `services events` and `services logs` with `--lines 1000` (their default
  is 20; neither follows without `-f`), each run with `supervisorScript` in
  Archil's own namespaces, as `ensureScript` and `haltScript` are, never
  through `enterScript`, so they answer once systemd has exited. The
  script keeps the last `machine.ReportDetailLimit` bytes of each, stdout
  and stderr together, in the guest, so a long log crosses the process API
  bounded, and exits the command's own status; a nonzero one is the
  detail's `Error`. Text cut at the bound starts at its first whole line,
  and a detail is of its JSON type only as the supervisor answers a
  service it has, all of it JSON; otherwise `text/plain`. They run at once, each within `supervisorWait`. The
  health is `get`'s `state.status`: `active` ok, `activating` degraded,
  anything else down, unreadable unknown. A service the supervisor does not
  have is down with the reason `machine.ReasonInitMissing`. A report read while
  Create installs systemd says so too, since the sandbox runs and Create
  registers the service last. Archil's client
  exits 1 both for a missing service and when it cannot reach the supervisor,
  so `serviceMissing` also requires the client's `service not found`. Any
  other exit 1 is unreadable.
- **The guest's operations are Archil's process API** (`process.go`,
  `guest.go`), ported from Archil's MIT TypeScript SDK, since the protocol is
  not in its OpenAPI document: a WebSocket per process, stdin as binary
  frames, output as framed stdout and stderr with offsets, kill and resize on
  a connection of their own. Each stream's unread output is held to 4 MiB,
  so a slow reader slows the process rather than the host filling up, and a
  kill drops the rest. A process's Close is Archil's kill, nil for one that
  exited or that Archil answers `killed`, and every Close after the first
  returns its answer (ADR 26-12-09-731). Exec is one quoted command line with the
  request's directory, variables, and terminal, and `runuser` (util-linux:
  Alpine has none, so `-u` fails there) for another
  account. Archil has no copy that meets `Guest`'s contract, so `CopyTo` and
  `CopyFrom` copy over Exec (`internal/execcopy`, ADR 26-12-16-612), a
  copy out a 512 KiB chunk at a time as the host asks, since Archil drops
  output that outruns its connection. A copy's processes ask for
  `ExactOutput`, which Exec passes as its exact process: one fails at the
  first output Archil drops, and is killed. Any other exec whose output
  Archil drops runs to its end and fails once it exits. The copy out's tar
  is written whole to the guest's `/var/tmp` first, so it needs that much
  free space on the root disk, and is silent until tar is done; it is
  unlinked once open, so a copy killed midway leaves nothing in the guest
  (vm#198). A reboot is refused.
- **Exec and both copies have a guest-side lease** (ADR 26-12-08-279).
  Archil leaves stdin open and keeps the process after disconnect. A shell
  wrapping the command holds an unlinked lease file and watches it in
  Archil's process group. The client confirms the command socket responds
  when its reader can read a pong and renews through a separate process
  API connection every 15 seconds. Renewal needs an available attached
  exec slot during the lease window.
  Six consecutive checks with no change kill the group. The lease and its
  startup marker are separate from command data and stdin EOF. An explicit
  close still asks Archil to kill the group immediately.
- **A stop is a kill, a flush, and Archil's stop, and no shutdown**
  (vm#217): a discobox has no shutdown to run. Archil's stop sends each
  service of its supervisor TERM and kills it only after a grace (about
  30 s); `unshare` ignores TERM while it waits, and systemd as PID 1 does
  not exit at it, so every stop of a guest running systemd waited out the
  grace. So `systemdScript` ends at TERM by killing `unshare`, and systemd
  and all under it with it, which makes a stop Archil makes alone (its
  console's) prompt too, for a VM registered since. Before every stop it
  asks of a running sandbox, the driver runs `haltScript` in Archil's
  namespaces: SIGKILL to systemd, so nothing in the guest writes after the
  flush, then `sync`, and `archil sync` of the data volume where it is
  mounted (Archil's client sends writes about once a second and loses those
  unsent when the machine stops). A flush that fails fails `Shutdown` and
  asks no stop, and the engine's fallback is `Kill`, which flushes no data
  volume; the driver's own stops (Create's, Destroy's, a start's
  whose systemd was not launched) flush it where it is mounted and stop the sandbox
  whether or not the guest answered, within `haltLimit`. A VM registered
  before this keeps its service's old argv, since only Create registers:
  the kill makes the driver's stops of it prompt, and a stop Archil makes
  alone still waits out the grace.
- **A stop Archil refuses is an error, and no wait for a stop is
  unbounded** (vm#256). A 409 from Archil's stop is read again: a sandbox
  stopping, stopped, or ended (failed, deleting, deleted) is waited out; in
  any other state (running, paused, pending, pausing) the stop was refused,
  and `Shutdown`, `Kill`, and the driver's own stops fail with the 409.
  Whether Archil ever answers 409 to a stop of a running sandbox has not
  been seen; the fake injects one (`refuseStop`). Every wait has a limit, `waitLimit` (10 min):
  the driver's own through `waitFor`, and `Kill`'s through `stopEnded`, since the
  engine may kill with no deadline of its own. The driver's own stops
  (`stopAndWait`: Create's, Destroy's, a start's, an undo's) are
  bounded by `stopLimit` (1 min) instead, twice: Archil's stop mostly ends
  in seconds, but was seen to take a minute (2026-12-09), and once to be
  taken and not carried out for minutes, where a stop asked later was
  (vm#295). So a sandbox not stopped `stopLimit` after Archil took the
  stop is asked to stop again, the nearest Archil has to forcing a guest
  off, and given as long once more; one found stopped at either bound is
  stopped, and one still not is `errNotStopped`, failing the call with
  the status Archil reports. A failed create's undo does not ask such a
  sandbox to stop again, which would only wait as long once more: Archil
  deletes no sandbox that runs (the fake's delete answers 409, as
  Archil's state errors do), so it is left, labeled as the VM, which
  Destroy removes once Archil stops it, and the create's error says a sandbox is left. A
  create's stop so ends within `haltLimit`, two `stopLimit`s, and the
  reads and second ask between them (about 2.5 min), not `waitLimit`. The fake injects a stop taken and not carried out
  (`hangStops`). `Kill` is bounded as a whole by `killLimit`
  (`waitLimit`): its halt, its stop, and its polling until the stop ends. The
  driver reports `Capabilities.KillLimit` a minute past that, so the engine
  does not abandon a kill Archil is still carrying out. Archil's stop
  regularly takes more than the engine's default minute (2 min on
  2026-12-18), and an engine that gave up first left the sandbox running
  (vm#385). A `Kill` that runs out says
  the machine may still be running, with the status it last read
  from Archil; the driver has no logger, and that error is how a sandbox
  stuck in a state shows.
- **A pending sandbox is not a stopped one** (vm#362). Archil reports
  `pending` while a start or a resume is under way. `State` and `Attach` read
  a pending sandbox again until it runs, pauses, or stops, and then answer for
  that status (`settledSandbox`). They wait up to `pendingLimit` (1 min). A
  sandbox that by then neither runs, is paused, nor has stopped is
  `machine.ErrUnavailable`. The driver used to
  answer that a pending sandbox was not running. `Engine.Stop` takes that
  answer as already stopped, so it reported success, and the sandbox went on
  to run. `State` waits as well as `Attach` because the served client's
  `Attach` goes by the server's `State`. `Attach` takes the time it waited off
  the machine's `killLimit`, so a stop made in the driver's own process holds
  its caller no longer than before. The served client's wait is added to its
  stop, a minute at most. `Destroy` does not wait: it asks Archil to stop a
  pending sandbox at once. `Engine.Remove` with force reads `State`, stops the
  VM, and reads `State` again before it calls `Destroy`, so for a sandbox that
  never leaves `pending` it reaches `Destroy` after about 3 minutes.
  `Engine.Start` of a pending sandbox that goes on to run fails with "already
  running", as it does for any VM that `State` reads as running.
- **Power is Archil's.** Start resumes a sandbox Archil paused at its 24-hour
  limit, or that `Pause` paused: Archil's caller pause (`POST .../pause`),
  which snapshots its memory and processes and is waited out to `paused`
  (`Capabilities.Pause`), reported since that pause was seen on Archil
  itself (2026-11-21: `machinetest`'s pause-and-resume, and by hand): a
  process Archil restores keeps its PID, and the guest's clock is current at
  resume. Archil can give a pause up, the sandbox going from `pausing` back
  to `running` (seen 2026-12-19, vm#387). Its docs say a sandbox whose pause
  it has taken reports `pausing` until it is `paused`, so `running` after
  that is a pause given up: `Pause` fails saying so, `Start` returns the
  running machine, and a stop halts and flushes the guest before it asks
  Archil to stop. The fake injects one (`abandonPause`). Archil's docs count
  `max_ttl_seconds` against a powered-on session only; whether Archil stops a
  sandbox left paused, and after how long, is neither documented nor seen. A
  process a guest operation starts in the background is killed with the operation's process
  group, unless it leaves the group (`setsid`). A request to 7302 carrying a port token starts a stopped sandbox or
  resumes a paused one (seen 2026-11-16 of an exposed port: a stopped VM ran
  2.8 s after a `GET` of its URL), so a VM stopped by the engine can be
  running at its next listing; one without a token is refused and wakes
  nothing. State reads a paused (or pausing) sandbox as paused, and wakes
  nothing, so a listing wakes none; Start resumes it, and nothing else
  does. Attach and Boot of a paused one
  are `machine.ErrPaused`, and leave it paused (discobox-ai/vm ADR
  26-11-21-438 §5); Destroy stops it as it is. A session limit of its
  own (`max_ttl_seconds`, `on_timeout`) is not set. A guest that powers itself off halts its VM, which
  Archil goes on reporting `running`: unsupported, as on boxd.
- **A 502, 503, or 504 is `machine.ErrUnavailable`,** from the REST API or
  the process API's WebSocket handshake: Archil, or its gateway, not
  serving for now. From the REST API, a 401, or a 403 with no code, is
  `machine.ErrUnauthorized`, and any other answer, a 500 or a 429 included,
  is Archil's own error.
- **A refused handshake is signed and dialed again** (`dialProcess`,
  vm#345): Archil was seen, every few hours, to answer 401 or 404 to a URL
  it had just signed. The key is not what was refused, since it just signed
  the URL (a refused key fails there, as `machine.ErrUnauthorized`). Each of
  `dialTries` tries signs a new URL, with a growing wait, and the last
  refusal is `machine.ErrUnavailable`. Nothing was sent on a connection that
  was never made, so every process and kill is safe to dial again.
- **A failed dial's error leaves out the signed URL's query**
  (`withoutQuery`, vm#392). The query holds a token that opens the sandbox's
  process API to anyone who has it, and callers log the errors they get. The
  error keeps the rest of the URL, and wraps the cause. The dial follows no
  redirect (`refuseRedirects`): Go's client sends the signed URL to the new
  address as the `Referer`, and quotes a malformed `Location` in its error.
- **A process whose connection is lost is unknown, not failed**
  (`errConnectionLost`, vm#345): a connection that ends before "started" or
  "exit" says nothing of the command, which may have run, in part or whole,
  or still be running, so it is `machine.ErrUnavailable`. The driver runs
  again, `lostTries` times in all (`rerunLost`), only what is safe to run
  twice: `Info`, `haltScript`, and the supervisor's report probes; the
  readiness waits of Create and Start ask again anyway. A request's command
  and `ensureScript` run once. The core's staged copy tries its own calls
  again on `ErrUnavailable` (ADR 26-12-11-517), so a part, the unpack, or
  the clean that lost its connection is run again. The driver does not reattach to a process:
  the protocol it ports has no attach message, and the lease (below) stops
  renewing with the connection.
- **The machine is fenced at Archil's edge** (ADR 26-11-17-311), where the
  guest's root reaches nothing (`edge.go`):
  - **No port is exposed**, and every sandbox is made with
    `enable_service_ingress: false`, which a fork keeps.
  - **Its service is reached only with a port token** at 7302's hostname,
    which Archil gives only with a minted token. `Service` mints one each
    call, for `tokenLife` (a day), and returns it as `Credential` with
    `X-Archil-Token`; the driver never keeps it, and Archil never returns it
    again. The hostname is both URLs, the same across stop and start; the
    ingress URL is withheld where it was asked off.
  - **One token is revoked by its handle** (ADR 26-12-08-286): a credential's
    `ID` is `<sandbox>:<token>`, and `RevokeCredential` deletes that token
    alone, on the VM's sandbox. A sandbox that is not the pool's is
    refused; one gone is nothing to do.
  - **A token never outlives its machine:** Destroy and Commit
    revoke the sandbox's tokens before they delete or freeze it, and a fork's
    are revoked at Create (and by a failed Create's undo), since Archil documents
    neither that a delete revokes them nor that a fork copies none (it was
    seen to do both, 2026-11-18). Destroy revokes them before it stops the
    sandbox too. A request with a token starts a stopped sandbox, and while
    nothing in the guest listens on the port, Archil starts it again within a
    second of every stop, after the client has gone, until the token is
    revoked (seen 2026-12-22). Such a sandbox reads `stopping`, then `pending`
    with a null `running_at` 0.7 s later, then `running` with a later
    `running_at` 1.4 s after the stop (seen 2026-12-23). `Kill` and `Shutdown`
    revoke nothing, so a stop of such a sandbox does not last, and they report
    it (below). Archil
    shows a sandbox's forks only by refusing its delete, and lists no tokens
    of a sandbox deleted, so the revoke comes first (ADR 26-11-17-311 §4): a
    destroy refused for forks leaves the VM as it was but for its
    tokens, which their holders renew with `Service`. Stop revokes nothing: a holder's
    request starts the VM, as Archil does.
  - **A stop that did not last is an error** (vm#403). A stop reads the
    sandbox's `running_at` before it asks Archil, trying three times, and
    asks nothing when it cannot read it. A sandbox still `pending` is waited
    for first, up to `pendingLimit`, so that the start under way is not taken
    for a restart. One still `pending` after that is asked to stop all the
    same, and has no `running_at` to compare with. Once it reads `running`,
    the stop is asked again, with that `running_at` to compare with. `Kill`
    then polls the sandbox and
    fails with "running again after its stop" when it reads `running` with a
    later `running_at`. A stop that is only slow keeps the same `running_at`.
    A poll can read `stopped` in the second before Archil starts the sandbox
    again, so a sandbox that holds a port token is taken for stopped only when
    the next poll, 2 s later, finds it stopped too. For such a sandbox
    `Shutdown` polls the same way, up to its ctx, and closes `Done` once it
    finds the sandbox stopped. The machine's watcher reads a sandbox with a
    port token stopped twice too before it closes `Done`. A `Shutdown` whose
    ctx ends between its own two reads therefore leaves `Done` open while the
    request may still start the sandbox. A server of the served
    driver only asks a stop and watches nothing, so without that wait its
    client would learn of the restart after its whole stop timeout. Each call
    judges the stop it asked. The watcher's answer does not decide a stop's
    outcome, since the watcher outlives the call and keeps its first answer. `Engine.Remove` with force
    goes on to `Destroy`, which revokes the tokens before it stops the
    sandbox.
  - **Ingress off is a mark in the network policy:** the denied address
    `ingressOff` (TEST-NET-1). It is read back with the fence, set or cleared
    on a fork
    as the spec asks, and changes no traffic; an address, not a name,
    since any domain rule has Archil terminate the guest's TLS on 443.
  - **A fence to one VM is a policy that allows one hostname** (ADR
    26-12-17-180 §5): it denies by default, allows the hostname of the target's
    port 7302, and denies 8.8.8.8 and 1.1.1.1, the resolvers `resolv.conf`
    names, which an allow-list alone leaves open on 53. No name
    resolves in the guest.
  - **A fenced guest dials its target by name, at any address.** Archil
    connects the guest by the server name in its TLS handshake and ignores the
    address it dialed. The guest opens TLS to port 443 of any address but the
    two denied ones, with the hostname as the server name, and sends a port
    token, which its caller mints with the target's `Service`
    (`curl --connect-to HOST::203.0.113.1:`). Another VM's hostname as the
    server name is refused. Another VM's hostname in a `Host` header, under the
    target's server name, is answered by the target, or `401` with the other
    VM's token (seen 2026-12-22).
  - **The target is found by name, in any pool of the account**, at Create and
    at every Start. Labels (`labelEgress`, `labelEgressPool`) keep its name
    and pool. Archil gives a hostname only with a port token, so finding it
    mints one that lasts a minute (`lookupLife`) and revokes it at once. Start
    rewrites the policy where the target made again has another hostname, and
    allows nothing where the target is gone. If the rewrite fails, Start stops
    a sandbox it started. It leaves one it resumed or found running, under the
    fence that sandbox had. It stops that one too if it had no fence, or if the
    policy read back is not the one written (`errNotFenced`). If that stop
    fails too, the error says that the VM may still be running without that fence.
  - **A labeled sandbox never boots open.** Archil sets a policy on a running
    sandbox alone, and a fork takes its labels before its policy. A `Create`
    cut short between them leaves a sandbox that names a target and is open.
    Start refuses it while it is stopped or paused. Start fences one that
    runs, and stops it if Archil refuses the fence.
  - **The policy is read back at Create**, and a VM that does not hold exactly
    it is removed. `Instance.Egress` names the target only where the policy is
    exactly the driver's and the labels are there. Any other policy that denies
    by default, such as an older release's allowlist, reads as fenced to
    nothing, and Start leaves it alone.
  - **Archil adds hosts of its own for a mount.** A sandbox with a data disk
    has `mount.*.archil.com` and `data.*.archil.com` in its allowed hosts
    while mounted (seen 2026-11-26). Only a VM an older release made has a
    disk, and its fence names no target, so it reads as fenced to nothing.
    Whether those hosts let its guest reach another account is open (vm#238).
  - **Every machine is bare** (`BareAlways`): nothing of the account is in
    the guest. Nor is a data disk's mount token, as far as the guest's
    processes can see: Archil's client mounts the disk from outside the
    namespaces systemd and every guest operation run in, seeded with a
    handshake Archil's host side bakes into it, and root there finds no token
    in a file or the environment, none in `archil status`, and no token verb
    that prints one; a mount from the guest of its own disk, or of another
    VM's, is refused (vm#216). Those namespaces are the driver's PID and mount
    namespaces, not a user namespace, so this is not proof that root could
    not reach the client itself; whether a token it holds replays from
    outside Archil stays open, as ADR 26-11-17-311 §1 left it. Observed with
    Archil client version 1006 on `debian:sid`, 2026-11; another base, or an
    image from an older client, may differ.

## Pool resources

`PoolResources` lists the configured pool's sandboxes and data disks
separately. It follows both listings to the last page and includes
replacement sandboxes and disks left before sandbox creation.
