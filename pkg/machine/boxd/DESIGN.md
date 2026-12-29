# pkg/machine/boxd

A committed VM is a snapshot, and the guest is reached through Exec.

boxd offers machines and snapshots of running machines, not disk images, no
labels on either, and no socket into a guest. The boxd driver maps the
seam's VMs (ADR 26-11-03-606) onto what it has, with nothing of disco-vm's
in the guest and no fact about a VM on the host: what it knows is in the
names of its machines and snapshots (the root
[DESIGN.md](../../../DESIGN.md#the-engine-keeps-no-state-and-a-driver-keeps-it-in-its-provider)). See
[docs/drivers/boxd.md](../../../docs/drivers/boxd.md).

- **A VM is a machine, and a committed VM a snapshot, of one name**,
  `dvm-<pool>--<name>`. A name is the pool's across both: Create
  refuses one a machine or a ready snapshot holds. Commit starts the stopped
  machine, because boxd only snapshots a running one, snapshots it under its
  own name, and deletes it. The snapshot is still cut from an orderly
  shutdown: its disk is the one the guest flushed. A listing that finds a
  snapshot and a machine of one name is a Commit that has not deleted the
  machine yet: it lists the committed VM, and Destroy removes both. Destroy
  of a machine judges the snapshot of its name by what it was before the
  machine was destroyed: ready is a Commit that finished, the committed VM,
  and stays, even for a caller still holding the machine; pending or failed
  is deleted first, since boxd finishes a pending snapshot of a machine it
  destroys; and one that appears meanwhile, the machine's own Commit's, is
  deleted after. That Commit then fails, since a snapshot gone once seen was
  deleted. A failed snapshot with no machine of its name (one an earlier
  Destroy left) is listed as a VM, which is refused like a committed one
  (`ErrCommitted`) and which Destroy removes.
  That a VM is committed is the caller's to record (ADR 26-11-03-606); the driver
  tells one by its kind, the ready snapshot of its name whose ID is the
  VM's, and refuses to boot, start, serve, or commit it (`ErrCommitted`),
  or to restore from a machine. There is no install.
- **A fresh VM** is made with `CreateVm` from the driver's base
  (`machine.Config.Base`), or boxd's default image (`GetConfig`) when it has
  none; **a VM from a committed one** restores its snapshot by name
  (`CreateVmFromSnapshot`). Either is made at the VM's size and stopped, so
  its first boot is a cold boot of its disk; a fresh one asked to start
  (`InstanceSpec.Start`, ADR 26-11-23-458) is left running, since the boot
  `CreateVm` made of its image is a cold one, so its `run` is one boot, and a
  restored one asked to start is stopped and then started, since a restore
  resumes its snapshot's memory. boxd does not say which snapshot a machine was restored
  from, so `Instance.From` is empty, and a restored machine outlives its
  snapshot's removal. boxd restores a snapshot only at the size it was
  captured at, and refuses a restore asked for another, so a VM from a
  committed one asked for a size is restored at the snapshot's and resized
  (`ResizeVm`) once it is stopped.
- **A NotFound for a machine just made is not a machine gone.** boxd has
  answered one for a machine `CreateVm` had just made, and does not say
  that every call sees a new machine at once, so each step of a create (the
  fence, the idle timers, the wait for it to run, the proxies,
  the power-off) is made again while it answers NotFound, until a minute
  after the create answered. A create that fails destroys its machine, and
  counts it gone only when `DestroyVm` succeeds, or answers NotFound while
  `ListVms` lists it destroying or, once a step has found it, not at all;
  otherwise it fails naming the machine as left, or as possibly left.
- **The guest's operations are Exec streams.** Each is one command line run
  as boxd's own user: `sudo -n -H -u USER -- sh -c envScript sh DIR
  DISCO_VM_EXEC=TOKEN ARGV...`, every word quoted, root unless the request
  names a user. `envScript` reads one line from stdin, the request's
  variables as quoted words (`envLine`, which `startExec` sends before any of
  the request's input), and runs `env -C DIR -- K=V... DISCO_VM_EXEC=TOKEN
  ARGV...`. The variables never reach sudo: it writes its command line
  (`COMMAND=`) and every variable it lets through (`ENV=`, so
  `--preserve-env` is no way round it) to the guest's journal. Stdin, stdout, stderr and the exit code are Exec's own; the
  driver asks for no TTY.
- **A process's Close confirms its kill** (ADR 26-12-09-731). boxd's API
  has no kill, and cancelling the stream, which ends the command, is not
  acknowledged. So each Exec gives its process a random token in
  `DISCO_VM_EXEC`, and Close of one whose stream did not end with an exit
  code cancels the stream and runs `killScript` as root: it SIGKILLs every
  process whose environment or argv holds `DISCO_VM_EXEC=TOKEN` as a whole
  word until a pass of `/proc` finds none (exit 0), or gives up after about
  ten seconds (exit 3, since sudo and sh exit 1 for their own failures).
  Close is nil on 0 alone, and an exited process is not looked for. The
  driver's own boot, settle and shutdown commands only cancel their stream
  (`abandon`). boxd has no copy of its own, so `CopyTo` and `CopyFrom` copy
  over Exec (`internal/execcopy`, ADR 26-12-16-612), a copy out a 512 KiB chunk
  at a time from a tar spooled in the guest's `/var/tmp`. boxd's stream
  never drops output, so `ExactOutput` needs nothing of it. Info is
  `uname -m` and `hostname`. Boot and
  Start return once boxd says the machine is `running`, and wait for
  nothing in the guest. boxd holds an Exec sent while the guest
  boots until it answers; one boxd answers `Unavailable` before the guest
  has answered anything is `machine.ErrUnreachable`, which the engine's
  start tries again ([engine](../../engine/DESIGN.md)). Commit waits
  until the guest is settled, so its snapshot is of one, and so does Create
  before it powers a new machine off, so the disk is one its first boot
  finished: settled is `systemctl is-system-running`, asked every 200 ms and
  each time for up to 5 s, printing `running`, `degraded` or `maintenance`,
  waited for up to 5 minutes by Commit and 2 by Create.
  Nothing in the guest waits. Early in a boot, `is-system-running --wait`
  has hung until its timeout, and returned at once with `offline` or a bus
  error while systemd was still initializing; `systemctl start
  default.target` failed at once on the bus, or returned while systemd was
  still `starting` (sandbox image, nyc, 2026-11-16). A Shutdown's flush
  waits for nothing but the Exec. boxd authenticates every stream. An image
  installed before this carries an agent that nothing reaches; it does no
  harm.
- **The ingress URL is the machine's default proxy, unless it is asked
  off.** By default, and asked on, Create pins the default proxy at
  `<machine>.<zone>` (the domain `ListProxies` reports; the zone is the
  region's, `boxd.sh` in fra) to 7302 and turns off bot protection, which would put
  a browser challenge in front of a request that wakes the machine. Pinning
  it also stops the proxy forwarding to whichever common port the guest
  listens on (80, 443, 8080, 8000, 3000, 5000, 5173). Asked off, strictly or
  not, Create closes it: boxd never deletes a default proxy, so Create locks
  it to port 0, which no guest can listen on (boxd answers `502` with
  `x-boxd-proxy: placeholder`; once every
  proxy reads back closed, Create turns bot protection off so its challenge
  does not answer in its place), removes
  every other proxy (`DeleteProxy`), and reads back the default one alone and
  closed, or destroys the machine and fails; it has no ingress URL
  (`Capabilities.URLs`: ingress when asked; ADR 26-11-12-604,
  ADR 26-11-14-610, ADR 26-11-14-454). An isolated machine has no in-VM CLI to
  open or add a proxy again.
  boxd answers `SetProxyPort` before `ListProxies` shows the lock (fra,
  2026-11-21), so a lock, pinned or closed, is read back every 500 ms and
  asked again every 5 s while it does not read back locked (seldom, since
  boxd does not say whether asking again restarts a pending lock), for up
  to 30 s, before the create fails naming what the proxy forwards to
  (vm#210).
- **A machine's power is boxd's** (ADR 26-10-15-833). Its state is `GetVm`'s
  status, polled every 200 ms while a boot or stop settles. A start reads the
  machine's fence (`vmNow`: `GetVm`, or `ListVms` for one it does not find),
  never the passed `Instance`'s, which may be from a list, then asks
  `StartVm` with nothing else read before it, since the expected machine is
  stopped and boxd answers `StartVm` OK for one starting, running or suspended (which
  it resumes); the wait then boots whatever else it finds, resizes once a machine
  it started at another size than its instance asks (a second boot), leaves
  one it found running at its size, and fails, rather than restarting it, on
  a machine that stops once it has come up. A boot call the wait makes
  (`StartVm`, `ResumeVm`, `WakeVm`) that boxd refuses `FailedPrecondition`
  is a race with boxd's own move, as a suspended machine `StartVm` is
  already resuming answers `ResumeVm` "VM is starting" while `GetVm` still
  reads it suspended: the wait reads again, and fails once a state's boot has
  been refused for `raceGrace` (10 s). A refused `StopVm`, a resize's, fails
  the wait at once. `Boot` reads `GetVm` first, and
  refuses a machine suspended, in standby, or hibernated (`ErrPaused`):
  `Start` alone resumes one. `Pause` is `SuspendVm`, waited out until boxd
  reports the machine suspended (`Capabilities.Pause`); one boxd holds
  paused already is left so. A `GetVm` answered NotFound, for a machine just
  made, reads as stopped, and the boot goes on to the fence. A VM
  is found by name (`GetSnapshot`, then `GetVm` when there is no ready
  snapshot), listing the region only when neither finds it, and a create leaves a taken
  machine name to boxd's refusal. An orderly shutdown runs `sync` in the guest, since boxd does not
  say whether `StopVm` cuts the power, then `StopVm`; a reboot is `RebootVm`,
  and Kill is `StopVm`. A guest that powers itself off from inside is not
  supported: boxd leaves it `running`, and so does disco-vm, until `disco-vm
  stop`. An image built before this has a shutdown hook that nothing reads.
- **A driver is one region's**: its configuration's `region`, a boxd region
  ID (ADR 26-11-11-215), which is required. boxd's own default, the org's
  default region, is not followed: it can change under a pool, leaving the
  pool's VMs unlisted and billed in the old one, and a credential may not be
  allowed to read it. A pool made before it was required is at `fra`.
  boxd gives each region its own API endpoint, so the region is where calls
  on machines and snapshots go: the endpoint `ListRegions` names for the
  region (the home endpoint, `boxd.sh:9443`, for the home region), asked
  there once it answers (a failure is asked again). A region boxd does not list,
  or one the key's org has not `enabled`, is an error naming why. Account and
  key calls (`Whoami`, the API keys, the key exchange) always go to the home
  endpoint. A region's endpoint lists that region's machines and snapshots
  alone, so a pool never sees another region's, and a name is the pool's in
  each region. The URL needs nothing: the proxy's domain is the region's.
- **The driver talks to boxd's public gRPC API directly**, not through the
  boxd CLI: it works from a server that embeds the engine, from any host OS,
  and with an API key rather than a browser login. The key is the one
  `machine.Config.Keys` answers, asked on every call; an API key (`bxd_`) is
  exchanged for a JWT, again whenever the key changes, and anything else is
  sent as a JWT.
- **A key is exchanged once for everything that shares `Config.Tokens`**
  (`tokens.go`, ADR 26-12-21-618). An entry is named by a SHA-256 over the
  driver, the token URL, and the key. A JWT is renewed five minutes before it
  expires, under the entry's lock, which is held for one exchange of at most
  30 seconds and never during a wait. A 429 puts a retry time in the entry
  (`Retry-After`, at most 60 seconds), and no caller exchanges the key before
  it. While a renewal is answered 429, 502, 503, or 504, or another caller
  holds the lock, a JWT that has not expired is used without waiting. A call
  with no usable JWT waits at most 90 seconds in all, under its own context,
  and fails at once when the retry time is later than that. `destroyVM` gets
  its JWT before its minute starts, so a rate limit does not use up the time
  to destroy a machine. A machine destroyed with the JWT that made it waits
  for no other JWT, unless boxd refuses that one.
- **The caller's `TokenCache` decides where a saved JWT is kept**, and gives
  one caller at a time the entry's lock. The driver decides what an entry
  holds, when it is renewed, and how long a call waits. `Load` and `Update`
  never wait and never fail: a cache that can't use its place keeps entries in
  memory. The key is never given to the cache, and a `SavedToken` prints,
  formats, and logs without its token. A nil `Config.Tokens` is
  `NewMemoryTokens`, so an embedder writes no token to disk unless it asks to.
  The command line passes `internal/tokenfile`, a directory of files. Each file
  is checked when it is opened, not by its path: this user must own it, and no
  other user may be able to open it. A directory or file that fails the check
  ends the use of files for that command, with one warning.
- **A saved JWT that boxd refuses is replaced within a unary call**, which is
  made once more: boxd did not authenticate the first, so it did not run it.
  A call pinned to the credential whose kind was read is not made again,
  because the new JWT may be of a key of the other kind. When the call that
  reads the kind is refused, the kind is read again with the new JWT. When
  `CreateVm` or `CreateVmFromSnapshot` is refused, `Create` reads the kind of
  the new JWT and sends the create once more as that kind. It checks first that
  a key of that kind may make the VM, because an `org` key fences no VM and
  gives no pool URL.
  A JWT this process exchanged itself, and any refusal on a stream, is the
  caller's error. A refused JWT is never used again by the process, even
  where the cache still has it.
- **With `inMachine` and no key, a boxd machine's own token is the
  credential** (discobox-ai/discobox#1090). The configuration's `inMachine`
  set and `machine.Config.Keys` nil, the driver asks boxd's in-machine
  metadata adapter, `GET http://<gateway>:9002/v1/auth/token` on the default
  gateway (`/proc/net/route`), which mints a JWT of the machine's owner,
  fenced to its org, that lives 15 minutes. It is a field of the
  configuration, not inferred from boxd's environment variables, which an
  embedder's process may not have and a driver does not read; and it is
  privileged, since it acts as the host machine's owner. The definition
  declares both, field and adapter (`Definition.InMachine`), so an embedder
  can keep the machine's other processes from the adapter. Unset, no key is
  `errNoCredentials` as before, and the gateway is sent nothing. The
  token is kept until a minute before its `expires_at` and dropped when boxd
  answers `Unauthenticated`. The adapter is dialed through
  `machine.Config.Dial` and never a proxy: it knows the machine by where the
  request comes from. Its `api_url` is not read; the configuration's `addr`
  is where calls go. An isolated machine has no adapter, and one that does
  not answer is `errNoCredentials`. On a private machine the token reaches
  what the owner's `member` key does in the org: every machine of the
  owner's, other pools' included, and the org's env values, but no key
  management (`ErrCannotIssue`). A shared machine's token is `org`-scoped,
  which has no `Whoami`, snapshots or egress fence, so a pool cannot run on
  one. A configured key is used as before, and the adapter never asked.
- **The key's kind decides whether machines are private or shared** (ADR
  26-12-22-440). boxd has `member` keys, which act as a person, and `org`
  keys, which act for no one and reach only machines shared with the org.
  `readKind` lists the org's secrets (`ListVars`). boxd answers a `member`
  key, and refuses an `org` key `PermissionDenied`. The refusal counts only
  when it came over gRPC, because gRPC reports a proxy's plain HTTP 403 as
  `PermissionDenied` too. Any other error says
  nothing about the kind, so the operation fails with it. A token whose
  `scope_kind` claim disagrees with the listing is an error too. The kind is
  kept for the token it was read with, never for the API key, because an
  embedder may hand the driver a stand-in and replace the real key behind it.
  `Check` always reads it. `Create` and the key operations read it when the
  token has changed, which is about once an hour with an API key. They read
  it every time when the key source answers a token instead of an API key,
  because a stand-in token keeps its text when the real token changes.
  With an `org` key `Create` sets `CreateVm`'s `shared`, reads `GetVm`'s
  `org` after a fresh create and after a restore, and destroys a machine boxd
  does not report shared. If boxd hides a private machine from the key,
  `Create` cannot destroy it and fails, naming the machine as possibly left.
  Neither was seen on boxd, which shared every machine the `org` key made.
  `CreateVm` and `CreateVmFromSnapshot` are made with the credential whose
  kind was read, even if the key is replaced meanwhile. For a token the key
  source answered, that credential may be a stand-in for another token by
  then, so `Create` reads the kind again after the create, and fails if the
  kind changed. A create that fails removes its machine with the token that
  made it, or with the current key once boxd refuses that token. If the
  machine may be left, the error names it. There is one exception: when a
  stand-in token is replaced by another person's `member` token during a
  create that fails, both have the same text and kind. The driver cannot tell
  them apart, takes the machine it no longer finds as gone, and does not name
  it. `Capabilities.Keys` is none, the key operations are
  `ErrCannotIssue`, and `Capabilities.InMachine` is false. `Capabilities`
  makes no calls, so it reports a `member` key's values until the kind is
  read. An `org` key also makes no fenced VM, and gives no pool URL (below).
  Everything else is the same for both kinds: boxd let an `org` key commit and
  pause (fra and nyc, 2026-12-22).
- **An issued key is a `member` API key** named `dvm-<pool>--<name>`,
  fenced to the engine's key's org (boxd resolves an empty org to it), with
  boxd's expiry. It reaches all its maker's machines in that org: scope
  `org`. boxd refuses key management to every API key, so an issued key
  cannot issue, and the driver issues only from a `boxd login` session; from
  an API key it is `ErrCannotIssue`. `IssuedKeys` and `RevokeKey` read
  `ListApiKeys`, keep only the caller's `member` keys named for the pool,
  and `RevokeKey` deletes nothing else (ADR 26-10-24-562).
- **Every machine is isolated**, unless the configuration's `accountInGuest`
  is on (ADR 26-12-17-886). `Create` passes `isolated` to `CreateVm` and
  `CreateVmFromSnapshot`, sets a fenced or restored machine's networks and
  egress, and then reads the machine back. It removes a machine boxd did not isolate and refuses the
  create (`checkIsolated`). boxd's restore is `snapshot.isolated || isolated`,
  so a copy of an isolated machine is isolated under either setting.
- **`accountInGuest` makes machines with the account.** Such a machine has the
  in-guest CLI, the git credential helper, the integrations, the default
  network, and the metadata adapter. The driver then reports no `EgressTo`,
  because such a machine reaches the org's default network past any fence.
  Only such a driver reports `InMachine`. `Instance.AccountInGuest` is
  `!isolated` for a machine, and false for a committed VM. A fence's target
  has to be such a machine, because boxd peers no fenced VM with an isolated
  one. So the driver that makes a target, or a VM meant to run the driver
  in-machine, has `accountInGuest`, and the driver that makes fenced VMs does
  not. Both can use one pool. The driver with `accountInGuest` still gives a
  pool URL, which is where the VMs fenced to its VM reach it.
- **A fenced machine is isolated, allowed no host, and on one network**
  (`fence.go`; ADR 26-12-17-180 §5). The network is named for the target's
  machine (`targetNetwork`). boxd has an isolated machine peer with exactly
  the machines on its networks that are not isolated, so two machines fenced
  to one target do not reach each other, and a target that is isolated is
  refused (`ErrUnsupported`). The pool URL is `http://<machine>.boxd:7302`,
  the machine's name on boxd's internal DNS, where every port the guest
  listens on is reachable.
  - **The order of the calls.** Neither create takes an allowlist, so
    `SetVmEgressAllow` with `["none"]` is the first call once `CreateVm` or
    `CreateVmFromSnapshot` answers. A restore takes no networks, so
    `SetVmNetworks` follows it. All three are read back from `GetVm`, and a
    machine that reports anything else is destroyed. An open restore's first
    call is `unfence`. The isolation is checked after these calls, so the check
    does not hold them up. After a call that had no token the isolation is
    not checked, because the check would wait for a token again while the
    machine runs unfenced. The machine is destroyed at once instead. Start
    puts a target made again under its name on the network.
  - **What boxd was seen to hold** (`TestTheFenceOnBoxd`, 2026-12-22, fra and
    nyc, before and after a stop and a start). No resolver gives a fenced
    machine an outside name. boxd's own refuses the query (`REFUSED`) in under
    a millisecond, for names it cannot have cached, where one it forwards for
    an open machine takes 10 ms or more, so the name is not sent on. Others
    time out. No machine outside its network answers it, by name or address.
    boxd accepts its connections to outside hosts on ports 80 and 443 itself,
    then answers `403` or closes the TLS handshake, so a TCP connection that
    opens does not show a leak. It accepts one to `192.0.2.1`, where no host
    is, in about a millisecond, and an open machine's times out. A web server
    outside boxd logged an open machine's request and none of a fenced one's
    (by hand, fra, 2026-12-22). Whether boxd connects to the outside host
    before it closes the handshake is not visible from a guest.
  - **A copy is on its own fence's network, or none.** boxd restores a
    snapshot onto the networks of the machine it was taken of, with no
    allowlist (seen 2026-12-22). Left there, a copy of a target is reached by
    the VMs fenced to that target, and an open copy of a fenced VM reaches that
    VM's target. The first call after the restore takes the copy off
    (`unfence`), or closes its egress, and `fence` then replaces the networks.
    The machine runs on its snapshot's networks until that call is answered,
    since boxd's restore takes no networks. The restore is `isolated` as its
    snapshot is, which no call undoes, so a copy of a fenced VM is isolated,
    and no VM can be fenced to it.
- **A target leaves its org's default network.** boxd peers the machines that
  name no network with each other, and takes out one that names any. The first
  VM fenced to a target puts the target on `targetNetwork`, beside the networks
  it names already. From then on the target and the org's other unfenced
  machines do not reach each other at `<machine>.boxd`. The target's internet
  access and its ingress URL stay as they were. No call puts it back when the
  fenced VM is removed.
- **`Instance.Egress` is read from the machine.** One that is exactly what the
  driver makes names its target. Any other allowlist, such as one an older
  release wrote, reads as fenced to nothing, and the machine still reaches the
  hosts on that list. A machine with no allowlist reads
  as open even when it is on a network, because it reaches every host. A target
  is such a machine.
- **A create cut short.** A target is on the network its own name gives, and a
  fenced machine has an allowlist. A machine with no allowlist on another
  target's network, or on another machine's `copyNetwork`, is therefore what an
  interrupted `Create` leaves: a VM to be fenced, or a copy still on its
  snapshot's networks. It reads as
  fenced to nothing, neither Start nor Commit boots it (`unfenced`,
  `cutShort`), and no VM is fenced to it (`errUnfinished`). A copy cut short
  after its allowlist is set reads as fenced to nothing too, since a fenced
  machine is on its target's network alone.
- **Commit marks every copy.** Before the snapshot, Commit puts the machine on
  a network of its own, `cpy-<pool>--<name>` (`markCopies`, `copyNetwork`), so
  that a restore of any snapshot starts on another machine's. The name is none
  a target's network can have, so the mark is never read as a fence. Commit
  checks for the mark again once the guest is up, just before the snapshot: a
  create fenced to the VM writes its networks whole, and may drop it. Without
  the mark, a copy of a VM that was never fenced and never a target has no
  network, and one cut short reads as open. A Commit that fails leaves the
  machine on that network, out of the org's default one, because boxd may still
  finish the snapshot. A fenced machine left so still reads as fenced to its
  target.
- **A snapshot from before Commit marked them** has no mark. A copy of it that
  is cut short before its allowlist reads as open, and Start boots it with
  internet access. A caller that asked for a fence compares `Instance.Egress`
  with its target, which is what catches it.
- **An `org` key makes no fenced VM.** `Create` refuses `Egress` with
  `ErrUnsupported`, and `Capabilities` reports no `EgressTo` and no pool URL
  once the kind is known. ADR 26-12-22-440 has the driver report the fence with
  an `org` key only if a run shows that it holds, and `TestTheFenceOnBoxd` has
  not been run with one. Create checks the URLs it is asked for by the kind of
  the key that makes the machine (`urlCapabilities`), and
  first, while no kind has been read, by what `Capabilities` reports.
- **`Check` reads the org's machine limit, and refuses a `member` key whose
  machines a host-bound secret reaches** (ADR 26-11-15-274). boxd does not
  let an `org` key list secrets, so with one `Check` passes without knowing
  whether the org has such a secret (ADR 26-12-22-440 §5). The limit (`GetOrgMachineLimit`'s `max_vms`) counts
  every machine billed to the org, stopped and every member's, and boxd
  refuses a create past it, so it is `MaxMachines[linux]`, kept from the
  last `Check` and none before; `MaxRunning` is unset. A create boxd refuses
  reads the limit again, and is `ErrCapacity` when the org is at it, since
  boxd documents no code for it. boxd lets a machine reach a host-bound
  secret's hosts past its egress allowlist, so `Check` lists the
  secrets with no org (`ListVars`), resolved as a create's no org is, to the
  org the credential is fenced to, and fails, naming each, its scope, and
  its hosts, while one reaches the driver's machines: scope `all`,
  `private`, or none. A credential that may not read the limit (a
  machine's token) has no cap, and passes.
- **The key's errors are the caller's.** The bearer is added by client
  interceptors, not gRPC per-RPC credentials, whose errors gRPC flattens: a
  missing key, with no adapter to ask, is `errNoCredentials`, and a key the exchange or a call
  refuses (`Unauthenticated`, at a call's start or on a stream's message) is
  `machine.ErrUnauthorized`, and drops the cached JWT so the next call
  exchanges the key, or mints an in-machine token, again. An exchange its
  console or gateway cannot serve for now (502, 503, 504) is
  `machine.ErrUnavailable`; a 500, or a 429 that outlasts the wait, is
  boxd's own answer, and a failure to reach it is its transport's error. A gRPC call's outage stays
  gRPC's `Unavailable`, which boxd also answers for a guest it cannot reach
  yet, so it is not marked. `--debug` prints a new key's answer without its
  secret. An issued key outliving its TTL is taken back (`ErrCannotIssue`,
  naming it if the delete fails), and a name is issued once while a key of
  it lives (`machine.ErrExists`).

## Pool resources

`PoolResources` lists machines and snapshots for the configured pool and
region separately, including both records when a commit is interrupted.
`IssuedKeys` lists the pool's account-level keys separately and requires a
login credential with key-management access.
