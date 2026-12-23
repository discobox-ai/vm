# disco-vm review notes

- **A `machine.Guest` handed out holds no connection between calls.**
  `Engine.Guest` returns one with nothing to release it, so `guest.Client`
  keeps no connections alive. An idle connection is a hijacked conn and a
  goroutine in a shim, or a `docker exec` in a guest, for every call an
  embedder makes. (Commit 335ed4b.)
- **The boxd fake API reads a command line the way the guest's tools do.**
  Its Exec parses what `pkg/machine/boxd` sends; a parser written from the
  driver's own idea of the line agrees with the driver's mistakes. GNU `env`
  ends its options at the first `NAME=VALUE`, so a `--` after the variables
  was the command, and the fake passed it until boxd itself refused it.
  (Commit 335ed4b.)
- **The boxd fake API accepts only what boxd's published API documents.**
  Every field it widens (a snapshot found by name or ID) is one that
  docs.boxd.sh/reference/grpc-proto says boxd takes, and the hand-kept proto
  carries that page's comment on the field. A fake widened to match what the
  driver sends passes a test that boxd itself would fail. (ADR 26-10-15-833:
  a base's machine is made from its snapshot's ID.)
- **Where the boxd fake models what boxd was found to do, not what its docs
  say, the hand-kept proto says what was found, where and when.** A proto
  comment that leaves a claim to an integration test is rewritten once that
  test has run. The fake let a default proxy be deleted on such an unchecked
  claim, and every boxd pool's create failed (ADR 26-11-14-454).
- **A boxd integration test that a guest is not reachable at a URL first sees
  boxd answer there.** A request that fails because the name does not resolve
  yet, or its certificate is not issued, passes the check and proves nothing;
  `TestNoIngressURL` waits for boxd's answer for a closed proxy before it
  counts the guest as unreachable: `502` with `x-boxd-proxy: placeholder`, at
  the domain `ListProxies` reports, `<machine>.<zone>` (the zone is the
  region's, `boxd.sh` in fra). A bare `502` is not one: a name with no machine
  answers it too, through a discobox's egress, and its control checks that.
  A proxy that forwards can answer 502 too while it warms up, so the watch
  also lasts the whole time a new proxy is given to come up.
- **A provider's own answer is told by more than its status.** An answer
  from the provider in the path (boxd's closed proxy, boxd's egress refusing
  a fenced guest) is matched by a mark of its own, a header or its whole
  head, never by a status an address beyond could send as well: a check
  that read any 403 as boxd's egress would pass a guest reaching an API
  that answers 403. It is the second time a review caught this, after the
  bare `502` above.
- **A driver's `Machine.Shutdown` returns once the stop is accepted, not
  before.** A caller may exit after it, and a stop left in a goroutine of its
  own dies with that process, leaving the machine running. Work before the
  guest accepts (boxd's `sync` before `StopVm`) runs inside the call, which
  `Booted.Shutdown` bounds by the shutdown's whole timeout, not a short ask
  window; a failure is returned, so the caller falls back to `Kill`.
  (ADR 26-10-15-833.)
- **Nothing above the seam keeps state, and a driver keeps it only in its
  provider.** A field a VM needs goes on the provider's resource (a Docker
  label, a boxd name, a local driver's record beside its disk), never in a
  file or a table of the engine's; a remote driver writes nothing on the
  host. A fact a provider cannot keep (the snapshot a boxd machine was
  restored from) is reported missing, not remembered elsewhere. (ADR
  26-10-23-417.)
- **Whether a VM is committed is the caller's.** The seam reports no
  committed mark, since a provider like Archil keeps a committed sandbox as a
  stopped one. A driver refuses a committed VM only where its provider cannot
  do what was asked (docker's image, boxd's snapshot: `ErrCommitted`), or
  where it would corrupt a disk (`ErrInUse`); it never writes a marker of
  its own to tell. (ADR 26-11-03-606.)
- **A listing that fails is no answer.** A reaper above the engine reads a
  failed listing as "in use", never as "unused". (ADR 26-10-23-417.)
- **No VM names another above the seam but by `From`.** A hypervisor whose
  disks chain (hcs, `local.Hypervisor.Chains`) has `local` record the ID of
  the VM a copy was made from, and refuse to remove or boot that VM with
  `machine.ErrInUse` while another VM's record, in any pool, names it;
  nothing above the seam records or walks a chain. (ADR 26-11-03-606.)
- **`local` reads every VM record before it removes or boots a VM whose
  disk may be chained.** A record it cannot read (a parse error, a
  permission) is an error, never a record left out: a record skipped is a
  disk removed or written under its child. (ADR 26-11-03-606.)
- **A record read from an unchanged path is read whether or not the upgrade
  meant to.** A model change that keeps a record's file name (`local`'s
  `instance.json`, docker's labels) reads what the old model wrote unless it
  tells that apart and leaves it out, as ADR 26-10-23-417 says it must: an
  old record half-read loses the fields only it had, and rewriting it erases
  them. Tell an old record by a field only the old model wrote. (ADR
  26-11-03-606.)
- **A change to a shared method, or to a field's type, in `pkg/guest`,
  `pkg/machine`, or `pkg/machine/vz` itself needs a search of
  `pkg/machine/vz` by hand.** Its cgo files, its tests among them, compile
  only on a Mac, so neither Linux nor `GOOS=windows` vet sees a caller or a
  literal left behind there. (Commit 335ed4b; ADR 26-11-03-606, where
  `vz_test.go` kept a field's old type.)
- **A field removed from a struct that is read from a file and written back
  stays, as `json.RawMessage`.** vz's `vz.json` and hcs's `state.json` are
  read into a struct and rewritten whole, so a field that is no longer
  declared is erased on the next write, along with whatever it held: a warm
  user's only password, in vz's case. Keep it opaque, with a comment saying
  why. (ADR 26-10-15-851.)
- **A driver acts as the host it runs on only when its configuration says
  so.** boxd's in-machine token is the host machine's owner's, so it is
  used where the privileged `inMachine` field is set and no key is given,
  never inferred from variables a provider sets in its machines (which an
  embedder's process may lack, and which a driver does not read: the
  `pkg/machine` note on settings). A review found the first draft gated on
  boxd's environment, as boxd's SDK does. (vm#109.)
- **A driver reads its key from its source, on every call, and nowhere
  else.** Not from the environment (only `machine.KeyFromEnv`, which the
  command line passes, reads it), and not cached past a call except as the
  provider's own exchange of that same key (boxd's JWT, dropped when the key
  changes). A `machine.Key` reaching a log or an error prints without its
  secret; never format `Key.Secret` itself. (ADR 26-10-24-562.)
- **An issued key expires and cannot issue keys, or the driver issues
  none.** A provider whose keys could mint more is `ErrCannotIssue`; a
  driver never hands back the caller's own key in place of one it issued.
  (ADR 26-10-24-562.)
- **A legacy disk needs an explicit migration.** New VMs keep the
  workspace on the root. Nothing replaces a VM's root (ADR 26-12-17-654).
  Protect old disk-backed instances from automated cleanup (ADR
  26-12-09-169), but for an archil VM's data disk, which is its VM's and
  goes with it (ADR 26-12-09-454).
- **A pool names another pool's instance in one place: its egress target.**
  A driver refuses a key issued for one pool a target of another, and a served
  driver's server refuses its client one, both with `ErrUnauthorized`
  (ADR 26-12-17-180 §4). Only the embedder's served `Options.Create` hook sets
  one for a client. A `From` of another pool is always `ErrUnsupported`. A
  spec field that carries another pool past these checks passes every test of
  the embedder and lets one pool reach another's VM
  (`TestOnlyTheHookNamesATargetOfAnotherPool`,
  `TestAFromOfAnotherPoolIsRefused`). The served protocol decodes
  `machine.EgressTo` whole, so a field added to it is a field a client sends.
- **A fence the driver did not write is never read as open.** It reads as an
  `EgressTo` that names no instance (ADR 26-12-17-180 §7). A local record that
  reads so boots with no network device. A VM at a provider keeps the fence the
  provider holds and may still reach hosts through it, so no text or caller may
  take the value to mean that the VM is closed.
- **A proof-table claim about a guest's kernel command line is checked
  against `linuximage.Cmdline`.** A hand boot under QEMU takes whatever line
  it is given; a behaviour that needs a parameter `Cmdline` does not pass
  (`nmi_watchdog=panic`) is not one disco-vm's guests have. The first sid
  kernel row claimed a lockup reset that only an added parameter gave.
- **A doc change about the Linux guest image says whether
  `linuximage.DefaultBase` carries it yet.** The image ships on its own line
  (`linux/v*`), pinned by hand, so a change to `pkg/guest/linux` reaches a
  VM made with no configured base only once a release is pinned; a doc that
  says "vz boots" what only the tree builds sends a reader after behaviour
  no published guest has.
- **A Linux stage builds on the Ubuntu pin, and its apt reads the mirror
  list.** A new stage starts `FROM ${UBUNTU_IMAGE}`, an earlier stage, or
  `scratch`, and one on the image runs `scripts/ubuntu-apt/setup` by the
  two-line bind mount of the `ubuntu-apt` context before its first
  `apt-get`. A change to the setup, a mirror included, is made there once,
  never in a Dockerfile; a new way of running or writing it (a heredoc, a
  `COPY`, a second script) needs the check taught to refuse it in the same
  change. A new build of a Dockerfile on the pin passes `ubuntu-apt`: without
  it buildx looks for an image named `ubuntu-apt`. Its apt steps run
  `apt-get-retry update`, `install` or `full-upgrade`, never a bare
  `apt-get`: a mirror mid-sync fails a bare one on every mirror at once
  (#364). `apt-get-retry` rewrites the mirror list for each attempt and puts
  it back before it exits; it reorders or leaves out entries and never adds
  one. Keep it that way. `check:ubuntu` reads Dockerfiles a line at a time,
  so it refuses every `apt-get` but `apt-get-retry` and `apt-get clean`
  rather than listing the bad forms: its first rule matched only
  `apt-get [flags] update|install`, and an option with a value
  (`-o Acquire::Retries=3`), the command on the next line, `apt` or
  `build-dep` went through. A new apt rule gets a fixture in
  `test/ubuntuapt/check_test.go`. `check:ubuntu` refuses the rest,
  but not a stage that installs a package it does not need, or a guest
  change that drops what discobox's guest found Ubuntu needs (initramfs-tools
  over dracut, the masked logind varlink socket). (The root DESIGN.md,
  Ubuntu.)
- **A download in a Dockerfile retries.** Each `curl` a build runs
  carries `--retry 3 --retry-all-errors`: `--retry` alone gives up on a
  TLS connection cut before it completes (#380). `test/dockerfetch` runs
  every `curl` in every Dockerfile against a dropped connection. It finds
  every `curl` word and refuses one it cannot run, rather than matching the
  forms it knows: its first version matched `curl` only after a separator,
  and `then curl`, `timeout 60 curl` and a heredoc went through, the same
  mistake `check:ubuntu` made with `apt-get`. A new form of `curl` gets a
  fixture in `TestCurlCommandsFindsEveryForm`. A download by another tool
  (`wget`, `ADD <url>`) needs the test taught to run it in the same change;
  cargo, in the runtime's `make`, retries on its own (`net.retry`), so don't
  set that to 0. (The root DESIGN.md, CI's prebuilt krun kernel and
  runtime.)
- **"The newest release" is the highest version, not the last published.**
  GitHub makes whichever full release is published last its `latest` unless
  told otherwise, and both installers and the Homebrew tap serve whatever is
  newest. Anything that moves a channel (`make_latest`, the tap's formula)
  first checks that no published full release has a higher version, or a fix
  tagged on an older line downgrades every user. (ADR 26-11-13-679.)
- **A release builds from no cache a pull request can write.** The Depot
  project's build cache is shared with every pull request's build, a fork's
  included, so `release:linux-guest` passes `--no-cache`, as the task action
  turns Go's shared cache off for a tag (repostd `ci.shared-cache`). A
  release target that reads a shared cache publishes whatever layers a pull
  request left in it. (#145.)
- **The krun kernel's and the libkrun runtime's builds pass buildx nothing
  outside their bake target's variable** but the output, the tag, the push,
  and the metadata file: `build:linux-guest`, `krun-runtime:source`, and
  `release:krun-runtime` read `KRUN_KERNEL_TARGET` or `KRUN_RUNTIME_TARGET`,
  which the prebuilt's key hashes. An argument passed beside the variable is
  outside the key, so a pull request that changes it boots the prebuilt of
  the old key and reports it tested; an argument the release adds that the
  boot lacked pushes a build that never booted. A file the build reads
  lives in the build context or in a named context that is a directory,
  both of which the key hashes whole; a named context buildx resolves itself
  (another target, an image) is refused, since the key cannot hash it. (ADR
  26-12-15-101 for the build context, and 26-12-18-293, which supersedes it
  in part, for named contexts.)
- **Nothing outside CI pulls a prebuilt, and no job that writes
  `disco-vm-ci` builds or boots.** Only `ci.yml`'s `libkrun` job and the
  prebuilt workflow's Boot set `PREBUILT`; a release never does. Push holds
  `packages: write` and runs only the push of layers Boot staged, on a
  GitHub-hosted runner, out of Depot's Go cache that pull requests write.
  (ADR 26-12-15-101 §§4, 5.)
- **A new function goes after the previous function's closing brace, never
  between another's doc comment and its `func`.** Inserted there, it takes
  that function's doc comment as its own and leaves the other with none;
  vet, gofmt, and the linters say nothing. It happened twice in one change
  (vm#196: `machinetest`'s `wantState` above `remove`, boxd's test `pause`
  above `envDriver`).
- **An `internal/e2e` layout's expectation is checked against every
  driver's layout, not only the one being fixed.** A driver-gated e2e run
  (boxd, archil, hcs, vz) is not in CI, so a flag dropped or added for one
  driver breaks another's run silently: removing `noFrom` for archil, which
  now records a copy's source, would have left boxd, which does not, expecting
  a FROM (vm#223).
- **An `internal/e2e` check on a VM in `ls` reads its row by name**
  (`mustList`, `mustNotList`), never a substring of the table. Another
  VM's ID or FROM can hold the name: boxd lists a committed VM by its
  snapshot's ID, `snap_…`, which read as a VM named `snap` left behind
  (vm#252).
- **A URL that holds its credential is never in a failure message.** In
  `internal/e2e` a driver whose URL holds its token (`secretURL`, boat) has
  every message that names a URL pass it through `show`, and
  `machinetest` prints such a URL through `redactURL`. A token in the URL
  is a secret, Boat's one every holder shares and none can revoke, and a
  failure message reaches CI logs and bug reports (vm#290 review: five
  `TestURL` messages printed it whole).
- **Every GET of a VM's URL in a test keeps its own cookie jar.** An edge
  may answer a token with a redirect that drops it and sets a cookie in its
  place (Boat's `_port_auth`), and a client with no jar follows it without
  the cookie and is refused. `machinetest` and `internal/e2e` each give a
  GET a jar of its own, none shared, so a cookie never stands in for a
  token another GET was refused (vm#290 review: e2e's `get` had none).
- **CI answers no label.** `.github/workflows/ci.yml` runs on no `labeled`
  or `unlabeled` event, and no job is gated on a pull request's labels. A
  label event can't be filtered by name, so every `status/*` or `priority/*`
  label the manager set ran all of CI again and cancelled the run in
  progress, and a job skipped for a label posts a skipped check that GitHub
  counts as passed over that job's real result (#190).
- **An ADR that removes or replaces a behaviour marks every accepted ADR
  that decided it**, not only the one it names: each gets "§n's … superseded
  by <ID>" on its Status line, and the new ADR's Status lists them as
  superseded in part. A driver's own ADR often restates a seam-wide feature
  for that driver: 26-12-03-648 dropped exec's terminal from 0001 and at
  first left archil's 26-11-03-676 §4 and 26-11-20-447 §3 still promising it
  (#267), and 26-12-10-283 at first left 0001, 26-11-03-676 and
  26-12-03-271 still having each driver copy for itself (#314), and
  26-12-17-654 at first left 26-11-03-676 §3a, 26-11-17-311 §4 and
  26-11-21-438 §§6 and 8 still naming `Upgrade` (#365). Check by
  grepping `docs/adr` for the behaviour's own words (`copies`, `terminal`)
  and reading each Accepted hit, every driver's ADR included.
- **A change to a driver's credential changes `internal/e2e` TestURL too.**
  It runs only against the real provider for a remote driver, so CI stays
  green while it asserts the old shape: daytona's move from a header to a
  signed URL left it expecting one URL across calls and a `401` (vm#300). A
  URL that holds its token is never named in a test's failure message.
- **A change that replaces the code a proof-table ✅ ran relabels or demotes
  that cell** (`DESIGN.md`). A dated run proves what ran then: say it ran the
  older code, or mark the new one ⬜. A review found a new row carrying the
  old path's runs as its own.
- **A live conformance run updates every open cell it proves.** When a change
  records a `TestConformance` run against a provider in `DESIGN.md`'s proof
  table, check each ⬜ in that driver's column against the run's `-v` output,
  not only the suite's own row. Name the commit the run was built from and the
  subtests it skipped. A run on Archil on 2026-12-18 was recorded in one row,
  and other rows went on saying the suite had not run there.
