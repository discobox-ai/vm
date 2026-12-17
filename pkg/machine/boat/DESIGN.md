# pkg/machine/boat

A driver for Boat (`https://boat.dev/api/v1`), whose sandboxes are
persistent Ubuntu VMs. It runs on every host OS: the hypervisor is Boat's
(ADR 26-11-03-676). ADR
[26-12-08-916](../../../docs/adr/26-12-08-916-a-boat-vm-is-a-sandbox-its-labels-name-and-its-guest-is-reached-over-ssh.md)
records the decisions; this file records how they are carried
out. Statements about Boat are from its OpenAPI document and docs (read
Dec 8, 2026), except those marked as seen on Boat, which were checked live
on Dec 8, 2026. `TestConformance` passed on Boat itself on Dec 8, 2026
(a free trial, 808 s), and again on Dec 9, 2026 at `9389a9f`, after the
review of PR #289 (846 s): every subtest it runs, the commit, copy, and
copy-of-a-copy ones included, and nothing left behind. On Dec 14, 2026,
at `7e8767a` with fences on by default ($500 plan), it had 19 passed, 9
skipped and 2 failed, every fence subtest passing; the two failures,
`credentialed-url` and `start-attach-and-stop`, are the key's missing
`host` action. `TestFencesOnBoat` passed in the same session. Both ran
before PR #304 moved onto #368, whose copies go as tar over the driver's
own exec.

## How a VM is kept

- **A fresh VM is Boat's Ubuntu**, the one image Boat runs; a create
  names none. The driver still declares it as its base (`Base`,
  `ubuntu`, the default), because a driver with no `Definition.Base`
  is read as refusing a fresh VM (its `--help`, the refusals test). `New`
  takes the base empty or `ubuntu` and refuses any other
  (`ErrUnsupported`). The name isn't versioned: it follows Boat's image.
- **A VM is a sandbox** labeled `ai.discobox.vm.pool` and
  `ai.discobox.vm.instance`, a fresh one named `dvm-<pool>--<name>`
  (`names.go`; Boat takes no name for a fork, so a committed VM has
  Boat's), and
  found by label (`GET /sandboxes?label=k=v`, oldest first). Of two
  sandboxes labeled for one VM, the oldest is the VM, and a create that
  finds an older one gives way (`ErrExists`) and removes its own, as on
  archil.
- **Each sandbox names the call that made it** in
  `ai.discobox.vm.made-by`, a token of that create or fork alone, also its
  idempotency key. Where Boat may have taken a create or fork whose answer
  never came (no answer, a canceled call, a 5xx), the driver reads Boat's
  listing for that token for up to two minutes and removes what it finds,
  as it removes what any failed create or commit made (`Driver.made`). A
  4xx made nothing and is not looked for. One not listed by then is named
  in the error by its label. So such a failure usually takes the full two
  minutes to report, even when Boat never took the call (a gateway's
  502): how soon Boat lists a sandbox it took isn't known (a fork was
  listed 3 s after its call, Dec 9, 2026), and a wait cut short after a
  few clean listings would leave a late-listed sandbox behind, which is
  what the wait is for. Seen on Boat (Dec 9, 2026): a listing's labels are
  ANDed (one label that differs lists nothing), and a fork takes the
  labels it is given and none of its source's, so a commit's fork carries
  its own token and the labels the driver copies from the old sandbox.
  A commit's fork has one more, `ai.discobox.vm.fork-of`, the sandbox it
  was forked from, so a fence set during a commit reaches it.
- **`ttlSeconds` is null**, so Boat never stops a VM on its own. A free
  trial refuses that (400 `trial_auto_stop_required`, seen on Boat), so
  the driver asks again with two hours, the most a trial takes, and sends
  that from then on (`api.expiring`): on a trial a VM stops two hours
  after each start.
- **A size is one of Boat's**: small (2 vCPUs, 4 GiB), default (4, 8),
  large (8, 16), xlarge (16, 32). Any other is refused, not rounded up,
  since the driver declares that it holds a VM to its size; no size is
  Boat's default.
- **Start is a resume** (`POST .../resume`) and a stop is `POST .../stop`;
  both wait on the sandbox's state. A sandbox read starting (`init`,
  `provisioning`, `provisioned`, `cloning`) is on its way to running, and
  `State` and `Attach` read it until it settles (the Start contract in
  `pkg/machine/machine.go`).
- **Destroy** is `DELETE /sandboxes/{id}` with `X-Ascii-Confirm-Delete`
  naming the sandbox. Boat says the sandbox is gone from every read once its
  deletion operation exists; the driver waits for a read to answer 404 and
  reads no operation: one read `blocked` and then `completed` (seen on
  Boat).
- **A VM holds none of the account's secrets.** Every create and fork
  sends `noEnv: true` (a fork with `keepFiles: true`, or Boat would remove
  credential files such as `~/.netrc` from its disk, which in a VM are the
  guest's own writes), so Boat passes the guest no environment variables,
  secret files or credentials of the account, and confines it so it can't
  act on the account or other sandboxes. SSH still works. Seen on Boat: a
  no-env guest still has an `ASCII_TOKEN`, but Boat's API answered it 401
  for the account, its sandboxes, its limits, its keys, and the guest's own
  sandbox.
- **A committed VM is a fork of its stopped sandbox** (`POST .../fork`,
  under the VM's labels), stopped, since Boat starts a fork, and the old
  sandbox deleted. Until it is deleted the old sandbox is the older, so the
  VM. A commit first removes every other sandbox labeled for the VM
  (`clearLeftovers`), as one left by a commit cut short may hold an older
  disk than the VM's, reading the VM before each removal. It reads its
  fork again right before it deletes the old sandbox, and once that delete
  is sent it never removes the fork, even if the delete fails: Boat can't
  take a delete back, and one whose answer was lost may still be taken, so
  the fork may be the VM's only disk. Where the old sandbox stays, it is
  still the VM, being older. Before its delete, a commit that fails
  removes its fork only while the old sandbox is read still there, as
  another commit of the VM may have deleted it; and a commit whose fork
  another's outlived removes its own only once that one reads stopped. A
  VM
  made from a committed VM is a fork of its sandbox, labeled
  `ai.discobox.vm.from`, at the committed VM's size unless one is asked. A
  fork kept its source's files once the source was deleted (seen on Boat).
- **One narrow race is known and left**: two commits of one VM at once,
  where one removes the other's finished fork between that commit's read
  of it and its delete of the old sandbox, and the first has not forked yet.
  The VM's disk is then lost. discobox commits a VM once, and Boat has no
  compare-and-set to close it.
- **Two starts of one stopped VM at once can't tell whose resume started
  it.** Boat answers a second resume 202, even of a sandbox already
  running (seen Dec 8, 2026), so a start that fails after its resume,
  in its wait or its SSH check, takes the resume back and stops the VM
  the other start returned. A resume Boat refuses (4xx) is never taken
  back. discobox starts a VM from one place.
- **Every driver process installs its own key** on each machine's first
  operation,
  and Boat keeps adding them to the guest's authorized keys, which a commit
  and a copy carry along. The private keys are only ever in memory.
- **In an organization**, Boat's listing holds every sandbox the
  organization pays for, whoever made it, so two members using one pool
  name see each other's VMs. Use a pool of your own there.
- **Egress fences, on unless `networkControls` is false** (`fence.go`,
  ADR 26-12-08-916 §7). Boat's network policy needs its $500/month plan,
  so `Check` fails on a plan Boat reports without it (`/limits`
  `features`), naming the option. A fence is enforced before a create, a
  start or `SetEgress` on a running VM returns: Boat saves a policy at
  once and its host applies it after (`pending`, then `enforced`). A fork
  keeps its source's policy unless sent one, so a commit writes none and
  the committed VM keeps the VM's fence (REVIEW.md), and a VM made from a
  committed VM is sent its own spec's policy, or its environment's where
  the committed VM holds one; no policy is written where none is needed,
  so VMs that never had a fence commit and copy on any plan. Only
  `enforced` counts for a fence, and the policy read back must be the one
  asked (REVIEW.md). A fence set before stays reported with
  `networkControls` off, since Boat keeps enforcing it. No fence is the
  provider's default: a sandbox with no policy of its own follows its
  environment's (Boat's `source`), which may limit it, and reads
  unfenced, since a VM's fence is its spec's.
- **The first command of each boot waits for the fence**, through any handle,
  as does `Service` before it gives a URL: `Attach` returns a VM another
  process may still be starting. A command whose wait runs out is
  `ErrUnreachable`, since nothing ran. The flush before a stop skips the
  wait, so a VM whose fence can't be read still stops in order.
- **A copy's guest is expected to run before its fence is enforced, for
  about a second.** Boat starts a fork as it makes it and its host applies
  the policy after (`pending`, then `enforced`); the driver waits for
  `enforced` before a create returns, so no caller reaches the guest
  first, but the guest's own boot would run in that window. A copy sent
  no policy keeps its source's, which is expected to be enforced from the
  start; a copy whose spec loosens or changes the fence would have the
  window. So might a commit's fork of a fenced VM, which boots its disk
  once, and a start after a fence was set on a stopped VM. None is
  measured on Boat. A read of a VM's fence is one more
  call per VM (`GET .../network`), eight at a time; a listing leaves out a
  VM deleted before that read, and fails where one can't be read, with
  `networkControls` off too, since Boat keeps a fence set before.
- **No pause or install yet.** Each is refused (`ErrUnsupported`) and the
  conformance suite skips it.

## The service's URL

- **The URL is the service port's hosted URL** (`Service`: `POST
  .../host` with port 7302 and `localhost: true`), given as the ingress
  URL and the pool URL both, since sandboxes have no path to each other.
  Boat's edge relays it to the guest's loopback, where the service listens
  (`Listen`, `127.0.0.1:7302`), so the port is never open on the sandbox's
  public address, which its SSH server has.
- **The credential is the port's token, in the URL's `_token`**, with no
  header (ADR 26-12-04-945). Boat answers the same URL and token at every
  call, to every caller, with no expiry, and revokes none alone, so it is
  shared (`URLCapabilities.Shared`): no `Credential.ID`, no `Expires`, and
  `RevokeCredential` is `ErrUnsupported`. It ends with the sandbox: a
  destroy deletes it, and a commit deletes it for a fork, whose URL has a
  host of its own, and, as the conformance suite checks, a token of its
  own (ADR 26-12-08-916, which supersedes the per-call, finite, revocable
  credential for Boat).
- **The URL is a secret**, so `hostedToken` refuses one that is not
  `https`, one Boat hosts public (no token), and one not relayed to the
  loopback, and no error holds the URL.
- **Boat hosts a port of a running sandbox alone**: `host` on a stopped
  one is `400 machine_not_running`, so `Service` of a stopped VM is
  `ErrNotRunning`, and the URL is not one that lasts across a stop as
  boxd's or archil's does. Whether it is the same after a start is not
  yet seen on Boat; the fake keeps it.
- **The URL is a link, not a header's stand-in.** Boat's edge answers a
  request with the token in its `_token` with `302` to the same path and
  query without it, setting the port's `_port_auth` cookie (seven days,
  `HttpOnly`, not the token), and lets a request with that cookie through
  to the guest: `502` while the service doesn't answer. A client keeps
  cookies across that redirect, as a browser does and `machinetest`'s
  GETs do; one that sends each request with the token alone, and no
  cookie, gets the redirect every time, and a `POST`'s body is lost to
  it.
- **Seen on Boat (Dec 10, 2026):** the edge answers `404` for a wrong
  token, for the token removed, for a header in its place, and, after a
  redirect, for a deleted sandbox's URL, so `URLRefusalStatus` is `404` in
  its conformance runs; a stopped sandbox's URL answers `302` then `502`
  and leaves it stopped; a commit's fork and a copy of it each have a
  host and a token of their own, and the token from before the commit
  opens neither (`404`). The fake's edge does the same, a deleted
  sandbox's token earning its redirect before the 404; its tokens are
  32 characters where Boat's are 64.

## The guest

- **SSH**, with an Ed25519 key the driver makes in memory at `New`. A
  machine installs it (`POST .../sshkey`) at its first operation and pins
  the host key Boat answers with, which changes at every resume; a dial
  that then fails installs it again. The address is `sshEndpoint`, or else
  `machineIp` at port 22, dialed through the embedder's dialer
  (`Config.Dialer()`), with the pinned key's host key algorithms.
- **A connection per operation.** Each `Exec`, `Info`, and each process
  of a copy opens its own SSH connection, which closes when it ends: a
  copy out is one, and a copy in larger than one part is a stage, a
  session per part, and an unpack, each dialed. So a handed-out machine
  holds none between calls (root `REVIEW.md`), and one refused session
  can't end another's. A session that fails to start is not tried again,
  as its command may have reached the server. `Attach` reads Boat alone,
  so a VM whose SSH server does not answer can still be stopped. The cost
  is a dial per operation: from a host far from Boat, a dial took 3.3 s
  and a session on an open connection 0.8 s (Dec 8, 2026); closing a
  process takes a dial too, for its kill. Many operations at once each open a
  connection, so they can meet the SSH server's `MaxStartups` (OpenSSH
  starts refusing past 10 handshakes under way).
- **Every operation runs as root** through `sudo -n`, as Boat's account
  (`user`) is not root: `execScript` runs the argv in its directory, as
  root or as `ExecRequest.User` (`sudo -u`), in a session of its own
  (`setsid`) whose ID it keeps in a pidfile under `/run/disco-vm`, kept
  after it ends, so a child it left running (holding its output) is killed
  with its session even with its leader gone, and removed by a later run
  once no process is left in its session. The argv is exec'd, never a
  shell builtin.
- **An exec's variables never pass through sudo.** sudo writes its command
  line (`COMMAND=`) and each variable it lets through (`ENV=`, so
  `--preserve-env` is no way round it) to the guest's journal. The
  variables come on the session's stdin, one line of quoted `K=V` words
  (`envLine`) that `start` writes before the request's own input, and
  `envScript`, run last, after `sudo -u`, as the account that runs the
  argv, reads that line a byte at a time and runs `env` with them. A stdin
  that ends before the line runs nothing, exit 127.
- **Copies** are tar over these sessions: Boat has no file API that meets
  `Guest`'s copy contract, so `CopyTo` and `CopyFrom` call
  `internal/execcopy` over the driver's own `Exec` (ADR 26-12-16-612). A
  session drops none of a process's output, so the driver meets
  `ExactOutput` by doing nothing. The fake plays the copy scripts, staged
  copies' included (`copyin.Play`).
- **Closing a process kills it as root.** A signal over SSH reaches only
  `sudo`, which forwards no `SIGKILL` (Ubuntu 24.04), so `Close` runs
  `killScript` in a session of its own, which kills every process in the
  pidfile's session. The fake, like sudo, ignores the signal, and a test
  runs both scripts in this host's `sh`. Seen on Boat (Dec 8, 2026): a
  process and its children, as root and as `user`, all ended at `Close`.
- **Boat's own systemd** is the guest's; the driver starts nothing.
- **A shutdown** is a `sync`, then Boat's stop; a kill is Boat's forced
  stop, sent to a sandbox still archiving too, and again while Boat
  answers that one starting can't take it yet (409), all within
  `killLimit` (`waitLimit`, 10 min), past which it is an error naming that
  bound. The driver reports `Capabilities.KillLimit` a minute past it, so
  the engine does not abandon a stop Boat is still carrying out, as it did
  archil's at its default minute (vm#385). How long Boat's stop takes has
  not been measured. A kill whose wait lost the sandbox's state is an
  error, as it may still run. A reboot is refused.
- **A service listens on the guest's loopback** (`Listen`,
  `127.0.0.1:7302`), where Boat's edge relays its URL (above), and nothing
  on the sandbox's public address reaches it.

## Limits

Boat caps the sandboxes an account runs at once (2 on a trial) and the
starts it makes (5 a minute, 25 an hour, 75 a day on a trial); a create, a
resume and a fork each count. A create, resume or fork past the running
cap is refused 429 `limit_reached`, or `member_limit_reached` where an
organization caps a member, which the driver returns as `ErrCapacity` at
once; a retry after any other 429 takes a new idempotency key, since the
429 made nothing; a rate limit is waited out for its `Retry-After`,
for two minutes at most. The cap is not reported as
`Capabilities.MaxRunning`: a Boat create runs its sandbox, so a create
needs a free slot too, and the cap is the account's.
