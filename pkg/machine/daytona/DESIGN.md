# pkg/machine/daytona

A driver for Daytona's v2 platform (`https://api.daytona.com`), on which
every Linux sandbox is a Firecracker microVM. It runs on every host OS: the
hypervisor is Daytona's (ADR 26-11-03-676). ADR
[26-12-03-271](../../../docs/adr/26-12-03-271-a-daytona-vm-is-a-v2-linux-sandbox-running-systemd-as-archil-does.md)
records the decisions, and
[26-12-10-803](../../../docs/adr/26-12-10-803-daytonas-service-urls-are-signed-preview-urls-that-last-an-hour.md)
the service URLs. This file records how they are carried out and what was
seen on Daytona.

Its first version (#263 before Dec 5, 2026) called Daytona's v0 API
(`app.daytona.io`), where a Linux VM needs a `linux-vm` runner the
organization had none of, so a VM was a container with no systemd. The
owner's review of Dec 5 found v2, where every Linux sandbox is a VM; the
driver was rewritten on it, along archil's lines.

## How a VM is kept

- **A VM is a persistent sandbox** labeled `ai.discobox.vm.region` (the
  configured region, so one pool in two regions is two sets of VMs),
  `ai.discobox.vm.pool`, and `ai.discobox.vm.instance`, and named
  `dvm-<pool>--<name>` (`names.go`). Daytona keeps no label or name unique
  (two creates of one name both succeeded, Dec 5, 2026), so `resolve` picks
  the VM: the oldest settled sandbox (made, or a published fork) of the
  latest commit generation. A create that finds another once it has made its
  own gives way (`ErrExists`) and removes its own. A create that fails
  without Daytona refusing it is replayed by its idempotency key, to learn
  the sandbox and remove it. A copy's fork takes no key, so one that fails
  that way is searched for by name for 20 s and removed
  (`TestAForkThatMayHaveHappenedLeavesNothing`).
- **Persistent**, because Daytona stops, starts, pauses, and forks only a
  persistent Linux sandbox, and keeps its disk across a stop.
- **A lifecycle on every sandbox** (`vmLifecycle`). With none, Daytona
  deletes a new sandbox 300 s after it is made; with a timeout and no action,
  a persistent one is paused after 300 s; and the plan allows at most 86400 s
  ("exceeds the organization's plan maximum"). So a VM runs at most 24 h
  between starts, then is paused, which keeps its memory, and Start resumes
  it, as a provider pause at a session's limit is. Every Start and Attach
  restarts the countdown (`api.renew`). No idle expiry.
- **A kill is Daytona's stop, waited out.** `Kill` halts systemd, asks
  Daytona to stop the sandbox, and waits for the watcher to see it stopped,
  all within `killLimit` (`waitLimit`, 10 min). The driver reports
  `Capabilities.KillLimit` a minute past that, so the engine does not
  abandon a stop Daytona is still carrying out, as it did archil's at its
  default minute (vm#385). How long Daytona's stop takes has not been
  measured.
- **A fresh VM** is a sandbox of the driver's base, an OCI image
  (`Config.Base`, `Format: OCIImage`) pulled into the project once under a
  name of its own (`baseImageName`, `POST /images`, replayed by a second
  pull), or of Daytona's default image (`daytona-base`, Debian 13). It is
  sized as asked: `cpu` and `cores_max` (cores of two vCPUs each) and
  `memory_mib` and `memory_max_mib`, both the size asked for, so it never
  boots bigger than it reports. Unsized, Daytona boots it at 16 cores.
- **A committed VM is a stopped sandbox**, as on archil: nothing records
  the commit (ADR 26-11-03-606). `Commit` forks the stopped sandbox (`POST
  .../fork`, `memory: false`, about 3 s) under the VM's labels and fence and
  deletes the sandbox, so the committed VM has an identity of its own and a
  service URL from before names a sandbox gone (see URLs). A VM created
  from it is a fork of its disk too, which stands on its own: the committed
  VM was deleted with its fork booting as before.
  Everything up to the old sandbox's delete is done within `commitWindow`
  (10 min): a fork that much older than a commit's own, by Daytona's
  `created_at`, is of a commit that ended or whose process died, so it wins
  no election and is removed (`TestACommitWhoseProcessDiedDoesNotBlockTheVM`).
  Until the window passes, a dead commit's fork still makes a commit of the
  VM fail. Just before the delete the old sandbox and the fork are read
  again: a VM started since is not deleted
  (`TestACommitNeverDeletesAVMStartedUnderIt`), whether it still runs or
  was stopped again, which its `started_at` tells. Two commits of one VM
  each fork it, and the oldest fork by the listing is elected while the old
  sandbox stands. Daytona has no compare-and-set, so a commit says where it
  is on its fork (`ai.discobox.vm.commit`), read by ID: `publishing` before
  it reads the old sandbox, then `published` once it has deleted it, or
  `yielded` if it found it gone. Before that it reads the old sandbox while
  its fork is still a candidate: gone already, the fork is removed, as no
  recovery publishes a candidate (`bowOut`). Every commit waits while another fork is
  publishing, then takes the oldest published fork as the VM. A fork carries
  its generation (`ai.discobox.vm.generation`, one past the sandbox it
  forked). The VM is resolved one way, by name or by ID (an ID's sandbox,
  read by ID, joins the listing): a fork not yet published counts only once
  the sandbox it forked is gone, the latest generation holds the VM's disk,
  and the VM is its oldest settled sandbox (made, or a published fork). A
  candidate never counts: its commit may still be preparing it.
  **Once the old sandbox may be gone, no commit or recovery removes a fork
  that has said `publishing`**, since no label write is conditional and none
  shows where the disk is. And a commit that has gone to remove another's
  fork never removes its own, since that one's delete of the old sandbox may
  still be pending (`TestACommitThatClearedAForkKeepsItsOwn`). So once the
  old sandbox is gone, a fork that holds its disk is there. Overlapping commits can leave a
  stopped fork beside the VM, published or yielded, which the VM's destroy
  removes (`TestTwoCommitsThatBothPublishSettleOnOne`,
  `TestThreeCommitsReturnThePublishedFork`,
  `TestALateYieldKeepsTheForkARecoveryPublished`). A candidate that finds
  its source gone with no fork published, being published, or abandoned was
  not beaten by another commit: the VM was destroyed, and its fork goes
  (`TestADestroyDuringACommitRemovesTheVM`). A publishing fork that yields
  and can't learn which fork is published is labeled publishing again, so
  recovery can publish it. A commit that can't tell whether the old sandbox
  is still there, whose delete of it fails, or that fails once it has gone
  to remove others' forks, keeps its fork, labeled `abandoned`: a delete that failed may still land
  (`TestAFailedDeleteOfTheOldSandboxKeepsTheFork`). While the old sandbox
  stands, an abandoned fork never counts, no election picks it and no commit
  waits on it, so the VM stays committable, and the next commit to read the
  old sandbox there removes it before deleting that sandbox, or fails if it
  can't (`TestAFailedCommitLeavesTheVMCommittable`). A commit whose undo
  can't remove its fork, or a losing one that can't remove its own, labels it
  `yielded`, which never counts, and the next commit removes it the same way
  (`TestAnUndoThatCantRemoveItsForkLeavesTheVMCommittable`,
  `TestALosingForkLeftBehindDoesNotBlockTheVM`). Once the old sandbox is
  gone an abandoned fork counts as a publishing one does: a recovery may
  have published it before the label replaced that one
  (`TestAnAbandonedForkARecoveryPublishedIsStillTheVM`).
  A latest generation with only publishing forks is a commit cut short
  after it deleted the old sandbox. Calls that would use it report
  `ErrCommitInterrupted` instead of taking an older generation's sandbox;
  `Instance`, `Instances` and `State` read the VM at the fork a recovery
  would publish, stopped, so `disco-vm commit` reaches `Commit`, which
  recovers it by publishing the oldest publishing fork, and `disco-vm rm`
  reaches `Destroy` (`TestAnInterruptedCommitNeverExposesAnOlderDisk`,
  through the engine, `TestRecoveryNeverPublishesAForkStillBeingPrepared`,
  `TestTheVMIsTheLatestSettledSandbox`,
  `TestADelayedCommitYields`,
  `TestACommitThatGivesWayAfterPublishingKeepsItsFork`,
  `TestThreeCommitsReturnThePublishedFork`,
  `TestTwoCommitsThatBothPublishSettleOnOne`, each checking the disk left).
  A commit that fails while waiting keeps its fork. discobox commits one VM
  once.
- **Listing** is `GET /sandboxes/search` by labels (`GET /sandboxes` is not
  served). It lags: a sandbox made was listed about 4 s later, and one
  deleted listed for about 14 s more. A create, a commit, and a destroy wait
  for it (`waitListed`), and a call given an instance reads its sandbox by
  ID first, which never lags (`sandboxOf`). A page with nothing on it that
  names another is followed.
- **A fork has no labels until they are written**, since Daytona takes none
  with a fork. One left so (a commit or a create from a VM cut short) is
  found by `name_prefix`: `PoolResources` lists it under its VM's name and
  `Destroy` of that name removes it (`TestAnUnlabeledForkIsFound`). It has
  no region label, so every region of the pool finds it. `Destroy` also
  looks again for forks of what it deleted, which a commit running beside
  it may have made.

## The guest

- **systemd, as archil's** (`systemd.go`, ADR 26-11-20-447). Daytona's agent
  is PID 1 (`init=/init` on the kernel's command line) and runs nothing of
  the image's, so the driver runs systemd as PID 1 of a PID and mount
  namespace of its own: archil's `systemdScript`, `enterScript`, and
  `haltScript`, unchanged, started as the toolbox process named
  `disco-vm-systemd`, tagged `disco-vm-systemd` and with its record and
  output kept until deleted (`keepLogs: until_cleanup`). Daytona has no
  supervisor to start it at boot, so Create and every Start launch it,
  deleting first the records of the tag that have exited but the newest;
  Daytona refuses a second live process of the name (409 `NAME_CONFLICT`),
  so a start never runs two, and a resume finds it still running. Create
  installs systemd with apt where the base has none (`ensureScript`), under the VM's fence. Every guest operation
  enters systemd's namespaces.
- **Report** (`report.go`, ADR 26-12-10-732) is, while the sandbox runs,
  a `guest-init` component of that process, read by the toolbox's API,
  outside systemd's namespaces, so it answers once systemd has exited. A
  name is held by one live process at a time, so the process is found by
  its tag (`GET /processes?tag=`, creation order, exited ones too), the
  newest reported. Its details are the record (`process`, JSON) and the last
  64 KiB of its output (`logs`, paged forward as text, since the toolbox
  pages a log forward alone; a log whose head was evicted, before or during
  the read, from after the first frame kept, which a fresh record names,
  as Daytona refuses a read from an evicted cursor; that frame, 8 MiB from
  the tail, is skipped). A running one is
  followed by the newest that exited, and its output (`previous-process`,
  `previous-logs`), so why the last systemd ended outlives a restart; a
  stop's halt ends one too, so it is not in the health. Its health is the
  record's state: `running` ok, `starting` or `provisioning` degraded,
  `terminal` down with its exit, and a toolbox that does not answer within
  30 s unknown. With no record of the tag, a running process of the name
  (an untagged systemd an earlier driver launched, on a VM running since)
  is reported; only with neither is it down. The name filter lists exited
  records too, so it asks for running ones. A stopped or paused VM's
  report is empty, and so is that of a VM whose commit was interrupted.
- **Exec** is the toolbox's process API (`toolbox.go`): `POST .../processes`
  with argv, environment, directory, and stdin open; stdin written in
  base64 pieces and closed with `eof`; output followed as server-sent
  events (`.../logs?follow=true&encoding=base64`), stdout and stderr apart,
  exact bytes, and the exit code in the `state` event. A stream that breaks
  is opened again from its last cursor (`Last-Event-ID`), and one silent for
  20 s too, since one was seen to hang (`streamIdle`). Daytona keeps 8 MiB
  of a process's output; a reader that falls further behind fails rather
  than lose bytes. Daytona refuses no such read: it answers 200 and says
  what it skipped in a `warning` event (`firstAvailableCursor`), from the
  start, in mid-stream, or on a resume (Dec 9, 2026), so any such warning
  kills the process and fails it at once, nothing after the gap passed on
  (`TestEvictedOutputFailsTheProcess`). So a command that writes more than
  8 MiB faster than it is read fails: 100 MB at once always did, and 60 MB
  after a pause lost 19 to 33 MB. Copies out go a chunk at a time and are
  not affected. A write of stdin that fails kills the process before it can
  read an end of input, and fails it. A process's Close is SIGKILL through
  the toolbox, nil for one Daytona says is already terminal or gone, and
  every Close after the first returns its answer (ADR 26-12-09-731).
- **Copies** run over the toolbox's processes: Daytona's file API does not
  meet `Guest`'s copy contract, so `CopyTo` and `CopyFrom` are
  `internal/execcopy` over Exec (ADR 26-12-16-612). A copy in's stdin is
  written in 512 KiB pieces (`execcopy.CopyChunk`), each one toolbox call:
  io.Copy's 32 KiB writes took
  a discobox pool bundle in at about 60 KB/s (Dec 7, 2026). A copy in over
  8 MiB is staged in parts, each its own process, and a part whose write
  Daytona answers 502, 503 or 504 (`machine.ErrUnavailable`) is written
  again (`execcopy.CopyPart`): one such answer in a pool bundle's 450 calls
  failed the whole copy before (Dec 10, 2026). A copy out is a
  chunk at a time as the host asks, so nothing is sent that Daytona might
  evict. An exec fails and is killed at the first eviction whether or not it
  asks for `ExactOutput`.
- **The toolbox is called with a sandbox access token**, minted for that
  sandbox with the `toolbox` operation alone (`api.accessToken`), never with
  the key. It is kept only while the key source answers the key it was
  minted with; the token a create answers is not used. The toolbox's host is per region (`proxy.ash-1.us-east.daytona.app`
  for us-east), named by the API; only Daytona's API host is sent the key.

## The edge

- **The fence** is Daytona's network policy, set at create and read back
  until it is applied (it read pending for a couple of seconds, Dec 5,
  2026): `block_all` for nothing beyond the VM, allowed domains and IPv4
  ranges for a list. A change needs the policy's ETag (`If-Match`; 428
  without). Root in the guest cannot loosen it. A pending policy's
  `error` is a note of what it waits for, not a failure: a sandbox just
  made read running while its policy was pending with "waiting for running
  state (current status booting)" (Dec 8, 2026), and discobox's creates
  failed on "waiting for a live runner" while the driver took any error as
  one. Only an `error` status is a policy Daytona failed to apply. A
  stopped sandbox's policy waits for its start, so Start, and a create that
  boots, wait for it applied once the toolbox answers, and accept nothing
  else.
- **Changing the fence** (`SetEgress`) writes a running VM's policy, and
  writes it again if Daytona failed to apply it before. It returns the
  rules once Daytona reports the revision written applied: an applied
  status for an earlier revision, or with none, is still pending. Rules
  that differ at that revision fail. The policy is all of a sandbox's
  network settings Daytona keeps, so nothing else changes. It needs the VM
  running: Daytona applies a stopped sandbox's policy only at its next
  start, so a read-back then is what was asked for, not what holds. A
  paused VM is `ErrPaused` and a stopped one `ErrNotRunning`, with the
  policy left as it was, and a VM that stops before the revision applies
  is `ErrNotRunning` too. One read as starting just after a start is
  running. The VM is resolved as every call resolves it,
  and its ID must be the one resolved: an ID of a fork that is no longer
  the VM, or none, is `ErrNotFound`, and a VM whose commit was interrupted
  is `ErrCommitInterrupted`. The fence at create and commit also takes an
  applied revision before the desired one as pending.
- **Not close-dns.** Under an allow list Daytona's resolver answers an
  allowed name (an allowed example.com resolved and was reached), and Daytona
  connects to nothing by name for the guest, so a fence that closes DNS
  would cut its allowed names off. `Capabilities.Egress` lists none and
  allow, and a fence asking for `CloseDNS` is refused.
- **URLs.** `Service` gives a signed preview URL of `guest.ServicePort`
  (`POST .../ports/7302/signed-preview-urls`), `https://{port}-{token}.{domain}`,
  whose token is in the hostname, so its credential has no header and the URL
  is the secret: no error or log names it. It lasts an hour (`urlLife`), new
  at each call. It is both the ingress URL, unless asked off (a label, since
  a preview URL has no such setting), and the pool URL (ADR 26-12-10-803).

## Pool resources

`PoolResources` lists the configured pool's sandboxes, every one with the
pool's label that is not deleted: running, stopped, committed (a committed
VM is its stopped sandbox), and one still being made, forked, or deleted,
with the forks that have no labels.
The images a base is pulled into belong to the Daytona project and are
shared by every pool, so they are not listed. Checked on the fake only.

## Not done

Each is refused or left off in `Capabilities` rather than faked:

- **Revoking one URL.** Daytona revokes a sandbox's signed URLs all
  together or not at all, so `Service`'s credentials carry no `ID` and
  `RevokeCredential` is `ErrUnsupported`: a credential only expires. A commit
  gives the VM a new sandbox, which no URL from before names, and a destroy
  deletes it.
- **Close-dns** (above).
- **Issued keys.** v2 makes a project key only for a signed-in person's
  session, and refuses an API key that asks (its API keys page). `IssueKey`
  is `ErrCannotIssue`.
- **Volumes.** v2 has disk volumes a sandbox mounts at a path; none is
  used, since a VM keeps its workspace on its root (ADR 26-12-09-169). Daytona refuses to pause a sandbox with volumes
  attached.
- **Memory snapshots and a running fork.** They need `write:snapshots`,
  which the organization's keys can't be given yet.
- **Ports and networks.** A guest port is reached only at its preview URL;
  `Dial` is `ErrUnsupported`, and a VM is placed on no network of the
  caller's.
- **Bare.** The guest holds `DAYTONA_SANDBOX_ID` and Daytona's daemon, and
  nothing was checked that it holds no credential, so the driver claims
  nothing (`BareNever`).

## Seen on Daytona

- A guest that powers itself off (`systemctl poweroff`, Dec 14, 2026, us)
  goes on reading `running` for over five minutes, so `State` and `Done` do
  not find it stopped. The driver does not tell it from a toolbox that does
  not answer. `Shutdown` and `Kill`, which stop the sandbox, are not affected.

On Dec 5, 2026, with discobox's sandbox base
(`ghcr.io/discobox-ai/discobox-sandbox-base:v0.19.5`) in the default
project, by hand:

- The organization's key works on v2 (`GET /api-keys/current`, 200), with
  read, write, and delete on sandboxes, volumes, registries, secrets, and
  images, and `read:limits`; no `write:snapshots`.
- A sandbox is a VM: `Hypervisor detected: KVM`, its own 6.18 kernel, no
  `/.dockerenv`, PID 1 Daytona's agent.
- discobox's base pulled in 12 s and a sandbox of it ran in about 6 s;
  archil's scripts gave `systemctl is-system-running` `running`, entered as
  root and as `discobox` (uid 1000, its home).
- Pause and resume kept a running VM's processes; its clock was within a
  second of the host's after. Stop and start kept the disk; systemd needed
  launching again.
- A fork of a stopped VM took 3 s; the VM it came from was then deleted and
  the fork booted with its files. `capture_image` (`POST
  .../images`) refused a stopped VM ("image capture requires a running vm").
- `allow_domains: [example.com]` let example.com through, refused
  www.google.com, and left github.com unresolved.
- A lifecycle timeout of 60 s with `on_timeout: pause` paused a sandbox by
  itself after about 60 s; a resume brought it back with a process started
  before still running, and the countdown restarted.
- `go tool task test:daytona` passed: the conformance suite (every subtest
  of a capability the driver reports) and `internal/e2e` (TestURL reaching
  a server in the guest with the token), in us.
- A sandbox with `cpu_arch: arm64` was refused in the project's default
  region, in us, and in earth ("no eligible source-local edge"): this
  organization has no arm64 sandboxes. The driver asks for no
  architecture, so its VMs are amd64.
- From this host, each exec took about 2 s (TLS to Daytona's hosts was slow
  here); the driver's calls reuse connections.
- A fence held across a stop and a start: the conformance suite reads it
  once created, running, and stopped, and one set while stopped was applied
  at the start (Dec 5, 2026).
- Signed preview URLs (`TestTokensAfterACommit`, Dec 10, 2026): one answers
  200 as given, with no other call to expose the port; a wrong token in its
  hostname is 404, and the token removed is 502, from Daytona's proxy, which
  fails to reach `7302-.<domain>`; a stopped VM's is 409, one made while it was stopped too,
  and neither woke it; after a commit and after a destroy the URL from before
  is 404, also with the committed VM running.
- `go tool task test:daytona` passed again on Dec 7, 2026, after main's
  pool work and the switch to the shared copy in, with discobox's base:
  the conformance suite in 16 min and `internal/e2e` in 22 min, in us. A
  run with no `DISCO_VM_BASE`, so Daytona's default image, failed only
  `a-fenced-instance`: that image has no systemd, and a VM fenced to
  nothing can't install it.
- An in-place fence update (`SetEgress`, Dec 8, 2026, us,
  `TestSetEgressOnDaytona`): an unfenced running VM was fenced to
  example.com, then changed to example.org in about 2 s, the same sandbox
  running. The guest reached example.org (200) and not example.com, and
  Daytona reported `applied_revision` equal to `desired_revision`. An empty
  fence reached nothing, and a stopped VM was refused with its policy kept.
- Through discobox (Dec 8, 2026, us), a start right after a stop failed
  about one time in three with "instance … is not running". The driver's
  Start had seen the sandbox running and its toolbox answer, and a read by
  ID 0.1 s later answered `assigned`, then `running` again 1 s after:
  Daytona's reads can go back to an earlier status just after a start. So
  `Attach` and `State` read a starting sandbox (queued, pending, assigned,
  booting) again until it runs or stops (`settled`), rather than taking it
  as stopped.
- In the same runs, box and snapshot creates failed with "the fence was not
  applied: waiting for a live runner": a new sandbox's policy is pending,
  with its `error` naming what it waits for, while the sandbox already
  reads running. The fence is now waited for unless its status is `error`.

On Dec 11, 2026 (us-east, `debian:sid`, the report through `disco-vm
inspect`):

- **systemd's toolbox process**, tagged and `until_cleanup`, its record
  answered `GET /processes?tag=` running, and, after `systemctl poweroff
  -ff` in the guest made exec `ErrGuestNotRunning`, terminal, `exitCode`
  130, `reason` `exited`, still named; a later stop's halt ended its
  successor with 137, its output `Killed`. systemd itself wrote nothing to
  the process's output. Records and their output outlived a sandbox's stop
  and start, and a start's delete left the newest exited and the running
  one. `?name=` listed exited records of the name as well as the running
  one. `limit=5000` was taken. A VM an older binary started (untagged,
  `keepLogs: none`) read `ok` by its running name. A paused VM's report was
  empty, and the VM read `ok` once started again.

## Started forks with a toolbox that never answers

About one started fork in eight ran with a toolbox that never answered,
from any client, its boot log as any other's (Dec 5, 2026: once in four
copies started by the driver, and once in eight forks of a committed VM by
hand; none in eight forks of a sandbox that never ran systemd). A restart
(`POST .../restart`), or a stop and a start, brought it back. So a start
or a create whose toolbox does not answer within a minute restarts the
sandbox once (`guestMachine.ready`), if the call booted it cold. A start of
a sandbox that ran, or was paused, before it is not restarted, as that
would end its processes: it fails, a running one left running and a resumed
one paused again (`TestARunningOrResumedVMIsNotRestarted`). Not reported to
Daytona yet.

Measured on Dec 11, 2026, in us, on the same base, with a probe that made
sandboxes and cycled them through start, pause, resume, and stop (three runs
of 3 to 6 sandboxes at once): 12 of 84 starts and resumes went deaf, about
one in seven, as above. 10 were boots (the first start of a sandbox or a
start after a stop) and 2 were resumes.

- A deaf toolbox answers nothing: `POST .../processes`, `GET .../processes`
  and `GET .../files` all hung until their own timeout, none was refused,
  from the driver's connection and from a fresh client, for 9 minutes in
  the longest watch (one sandbox). Daytona read the sandbox `running`, with
  no error, and its `started_at` was the resume's.
  So waiting longer is no cure, and the status says nothing.
- A pause and a resume of a deaf sandbox did not bring it back (5 of 5, in
  the run that held them, boots among them).
- A restart brought 4 of 6 back within 15 s; the other 2 stayed deaf past
  3 min, which the stop and start after it is for.
- A healthy toolbox answered within 2 s of the sandbox reading running.
- Several sandboxes went deaf at the same second, so it may be one runner
  or proxy and not each sandbox.

So a resume that goes deaf fails `Start` (the sandbox paused again), as it
did, since the one thing known to cure it, a restart, ends the processes a
resume keeps. The error now says what Daytona reports of the sandbox, its
status and when it started, so a reader sees whether Daytona flags anything
(in these runs it read `running`, with no error). Whether a resume may be
restarted when it can't be reached is a decision for an ADR, and the flake
stays until that, or Daytona, fixes it.

On Dec 9, 2026, in us, on the same base:

- `go tool task test:daytona`, conformance and `internal/e2e`, passed with
  the final review's changes.
- By hand: `rm` of a VM removed a fork of it made with no labels, found by
  `name_prefix`; a driver of another region listed and removed nothing; a
  create sent twice with one idempotency key answered one sandbox; a fence
  held in the first command after each start.
- Eviction: a first read, a following one that fell behind, and a resume
  from an evicted cursor each answered 200 with a `warning` event. 40 MB
  written 1 MB a second, and a 40 MB copy out, arrived whole.

## Not checked against Daytona

- A log whose head Daytona evicted: the report's read from
  `firstAvailableCursor`, before and under the read, is the fake's alone,
  built from Daytona's documents. systemd writes nothing to its process's
  output, so none came near 8 MiB.

- A commit after another's process died (the commit window), and two
  commits of one VM at once: the fake API alone has run them.

- How a commit's fork and its delete fare under load, or with a large disk.
