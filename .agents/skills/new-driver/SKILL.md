---
name: new-driver
description: Write a disco-vm driver for a new remote sandbox provider from its API docs and a key, and prove it with the shared harness (fake API conformance, the capability refusals, live conformance and internal/e2e). Use when asked to add, onboard or generate a driver for a provider disco-vm doesn't support yet.
---

# Adding a driver for a new provider

The goal is a driver that passes the shared suites, first against a fake of
the provider's API and then against the provider itself. A driver is done
when `go tool task test:driver DRIVER=<name>` passes, offline and live, and
`go tool task ci` does too, not when it compiles.

Work in this order. Each step ends with something you can check.

## The account is shared

The workspace, project or account the key opens is shared, and nothing
in this process may assume otherwise. Many discobox servers, each with
pools of its own, use one provider workspace; so do other people's
harness runs, and whatever the user keeps there by hand. Both the driver
and you, while you write it, make, manage and remove only what you made.

- **The driver owns what its labels name.** Every resource it makes (a
  sandbox, a snapshot, a volume, an image, a network, a token) carries the
  labels or tags `ai.discobox.vm.pool` and `ai.discobox.vm.instance` (and
  `ai.discobox.vm.region` where it has one), and is named under
  `machine.ResourcePrefix("dvm-", pool)` (`dvm-<pool>--<name>`), as
  daytona's and archil's do. Pools can't hold `--` (`ValidatePool`), so the
  prefix of one is never the start of another's.
- **Every list, lookup and delete is scoped to the pool.** Filter by its
  labels on the provider where it can; where it can't, filter what comes
  back before acting on any of it. Never list the account and act on the
  whole. An ID is used only once what it names is read back as the pool's:
  one taken from a label (a VM's source snapshot, say) is checked, not
  trusted.
- **A name alone is not ownership.** Only where the provider takes no
  labels with a call (a fork, on Daytona) does the driver find what it made
  by name, and then only by its own pool's full prefix, checked with
  `machine.ResourcePool`. A provider with no labels or tags at all is found
  by that prefix alone; its `DESIGN.md` says so.
- **Nothing account-wide.** The driver changes no account setting or
  default, and makes nothing unscoped. A setting the provider keeps per
  account, such as whether a URL is public, it sends with each create.
- **Never delete by listing.** Remove what you made, by the ID you recorded
  or through the driver's pool. Something you didn't make, or can't tell,
  you leave, and tell the user about it.

## 0. Inputs

- The provider's name (lowercase, one word: the driver's name), its API
  docs (an OpenAPI spec if it has one), and an env file with a key
  (`~/.<name>.env`, `<NAME>_API_KEY=...`). Never print the key, log it,
  or put it in a file in the repo, and never load the env file under
  `sh -v`, `set -v` or `set -x`: the shell prints what it reads (the Daytona
  run printed its key that way). If a key is printed, say so at once, so it can
  be replaced. Once the driver has its definition,
  the env file also holds every other variable a live run needs: its
  required configuration (a region, say; `disco-vm drivers --help=<name>`
  lists the fields and their variables) and `DISCO_VM_BASE` if its
  conformance needs a base with systemd, as daytona's does.
- The key may open a workspace that already holds things: other discobox
  servers' pools, other runs, the user's own. A project of its own is
  kinder (a bug in a new driver's filter does less harm there) but not
  required, and the process is the same either way. Ask the user which it
  is; don't assume it's empty.
- Before any call that makes something, take a baseline: list, read-only,
  everything the account holds that the driver could make or touch
  (sandboxes, snapshots, volumes, images, tokens) with its ID, name and
  labels, and save it outside the repository (the scratchpad). Note how
  much of each cap (machines, running, storage) it already uses: a live run
  needs its own room on top. Step 6 compares against the baseline, and
  nothing in it is yours to remove.
- Read `pkg/machine/machine.go` (`Driver`, `Capabilities`, the sentinel
  errors), `docs/drivers/remote.md`, and one reference driver end to end:
  `pkg/machine/daytona`, a REST provider whose guest is reached through the
  provider's process API (`pkg/machine/archil` is another).
- Read [pitfalls.md](pitfalls.md) before writing any code.

## 1. Map the API

Draft `pkg/machine/<name>/DESIGN.md` from the docs, with a table: every
`Driver` method, the provider call(s) it makes, and what it does when the
provider can't. Then the `Capabilities` the driver declares. It is a draft:
step 2's probes decide what stays in it.

- Declare a capability only when the provider really does it. Anything
  else is refused with the error `machine.go` names for it
  (`ErrUnsupported` for most), before any call is made.
- Commit is a fork or snapshot the provider keeps after its source is
  deleted. If it doesn't, there is no `Commit`.
- `EgressTo` fences an instance to one other instance's service and to nothing
  else (`machine.EgressTo`). Declare it only if the provider enforces the
  fence outside the guest, lets the driver read it back, and gives the target
  a host or a network that lasts as long as the target does. Note what an
  unfenced VM can reach. A driver without it gives no pool URL.
- Note how the provider scopes what it holds: labels or tags, whether a
  list filters by them on its side, and which calls take none (a fork, a
  snapshot). That is how the driver keeps to its pool (see "The account is
  shared"); `DESIGN.md` says which it uses for each kind of resource.
- Note the provider's caps (machines, running), its regions, its idle
  timeouts and what it deletes on its own. `docs/drivers/remote.md` says
  every remote driver takes a region; a provider with none gets no region
  field, its `DESIGN.md` says so, and the same change corrects that
  sentence in `remote.md`.
- Every Linux guest runs systemd, and every guest operation enters its
  namespaces (ADR 26-11-20-447). Where the provider's own init is PID 1,
  the driver starts systemd in namespaces of its own, as `daytona` and
  `archil` do. Say what happens on a base without it.
- Declare `Definition.Base` wherever `Create` makes a VM with no `From`,
  even if the provider has one image: a driver that declares none refuses a
  fresh VM, and its help says so. Give the base `Format: OCIImage` only if
  the provider pulls any public image; one that pulls from its own registry
  alone leaves the format out.
- A provider with one public URL for both scopes (`ingress` and `pool`)
  declares both optional, and refuses a request that has one strictly on
  and the other strictly off.
- A provider with no stop, only run and pause: look for a pause that drops
  memory (a filesystem-only pause) to be stopped, and tell the two apart on
  a read by ID. The OpenAPI spec is where to find it, not the guides.

Check: every method has a row, and every capability left out says why.
Go back to it after step 2.

## 2. Probe the provider

Before writing the driver, call the real API by hand (curl, with the key
from the env file) for: create, read, list, start, stop, delete, a fork or
snapshot, exec, and a file copy. Write down in `DESIGN.md` what you saw:
status codes, how long a create takes, whether a read right after a start
says running, whether a list shows a new sandbox at once, how errors look.
Then the calls that went wrong for other drivers:

- create a name that is taken, and list which actions the key is allowed;
- kill a command with a child of its own, and look in the guest for both;
- run a command for ten minutes with its output stream open;
- send every byte value through a command's stdin and its output;
- `poweroff` from inside the guest, then read, start and delete the VM;
- stop and start at once, and compare `/proc/sys/kernel/random/boot_id`;
- read `/etc/machine-id` in a VM and in a copy of it.

Use only the key you were given. A credential the provider leaves in a
guest is not yours to try. If you can't show without using it that a guest
holds nothing of the account, set `AccountInGuest` on every instance, report
no `EgressTo`, and put it under "Not checked".

Make every probe as the driver will: name it `dvm-probe-<run>--<what>`,
`<run>` eight hex digits of your own, with labels
`ai.discobox.vm.pool=probe-<run>` where the provider takes labels. Write
down each ID a call returns as you go. Also probe the scoping itself: list
by your label and see only what you made, and see whether a fork, a
snapshot or an image copies its source's labels, or takes any.

Remove what you made, each by the ID you wrote down, never by a listing's
match on a name or a label alone.

Check: each surprise is in `DESIGN.md` with the date, and the account
holds what the baseline holds and nothing of yours.

## 3. Write the fake API

Writing step 4's driver first is fine: the fake is easier once the calls are
fixed. Both are done before step 5.

`pkg/machine/<name>/fakeapi_test.go`: an `httptest` server that answers as
the provider was seen to answer in step 2, including its lag (a start read
`starting` once, a listing that lags a create), its paging (two per page),
and its refusals. Guests are local processes or containers, as in the
reference driver. A guest that is a process on this host shares its
network, so `TestConformanceFakeAPI` sets `machinetest.Config.HostGuest`
to say so, and the suite skips the checks that look at the network from
inside the guest.

A fake whose ingress URL needs no credential also sets `UnreachedIngress`,
or the suite dials the provider's real domain. Code that only builds on
Linux, such as process groups, goes in a `_linux_test.go` file:
`check:vet` vets every OS.

Other `machinetest.Config` hooks skip whole subtests when left nil, without
failing, so set each one the driver's capabilities call for, in the fake
run and the live one: `Pause` (the paused-instance subtest),
`Pool` (`EgressTo`, whose target may be another pool's) and `Keyed` (`Keys` that issue). In the
live run alone, set `PowerOff` (`systemctl poweroff`, say): it powers the
guest off from inside, and a fake's guest is this host. A live run with
neither it nor `SkipPowerOff` fails. Set `SkipPowerOff` only after trying: if
the provider can't tell that a guest is off, and neither can the driver, say
that there and in `docs/drivers/<name>.md`, as boxd's does. Read the comment on
each field in `pkg/machine/machinetest/machinetest.go`; archil's
`conformance_test.go` sets `Pause`.

A host-process guest runs as you, not root, so act out in Go what needs
root:

- A driver that copies over exec runs `execcopy`'s scripts
  (`execcopy.CopyInScript`, `CopyOutScript`, and the staged ones a copy over
  `execcopy.CopyPart` uses), and the suite checks the files are root's.
  Answer every one with `copyin.Play(root, argv, stdin, stdout, stderr)`
  (`pkg/machine/internal/copyin`) under the guest's root, before running
  anything else, as daytona's fake does.
- A copy over exec needs its tools in the guest, so the driver's base must
  have them: `tar`, `mkdir`, `chmod`, `mktemp`, `dd`, `wc`, `cat`,
  `dirname`, `basename` and `rm`, and room in `/var/tmp`. One over
  `execcopy.CopyPart` (8 MiB) is staged in parts there, which also needs
  `find`, `sha256sum` and `mv`. A missing tool fails the copy, the script
  exiting `execcopy.CopyMissingTools` and naming it.
- If your driver calls `machine.StepClock` (after a resume, say), the fake
  sees its `date -u -s`; answer it without setting the host's clock.
  Neither the core nor the suite calls it.
- Set `machinetest.Config.PauseHold` low, as archil's `conformance_test.go`
  does (`2 * time.Second`): the guest reads the host's clock, and the
  default holds a pause 30 seconds.

If the provider reaches each sandbox at a host of its own (such as
`<port>-<id>.<domain>`), make the domain a config field, serve every host
from one `httptest.NewTLSServer` routing on the Host header (its
certificate covers `*.example.com`), and pass the test's
`machine.Config.Dial` and `RootCAs` to the driver.

The fake also shows the states in between (a sandbox that reads `deleting`
for a while before it's gone) and leaves unanswered a call that was running as
its guest went down. A fake that jumps straight to the end passes a driver
that fails its first live run.

The fake holds, from the start, sandboxes that aren't the driver's: one
of another pool with the same VM name, one of another region where the
driver has regions, one with no labels named `dvm-<another pool>--<a VM
name the suite uses>`, and one with no labels and a name of the user's.
`TestConformanceFakeAPI` ends by checking every one is still there,
unchanged, and that no listing of the driver's ever returned one. A driver
that filters too widely fails here, offline, before it meets an account.

Check: the fake reproduces every surprise from step 2.

## 4. Write the driver

- `<name>.go` registers it (`machine.Register` in `init`), `config.go` its
  settings and its secret (where the key is sent: `SecretField.Sends`), `api.go`
  the HTTP client, `guest.go` exec and copy.
- Everything goes through `Config.HTTPTransport()` / `Dialer()`; no
  `http.DefaultClient`, no `os.Getenv` outside config.
- No fixed sleeps. Wait on the provider's state, always with a bound.
- `CopyTo` and `CopyFrom` work on every driver. Use the provider's copy API
  where it keeps a tar's modes and links and a directory already there keeps
  its mode. Without one, call `execcopy.CopyTo(ctx, m, dir, r)` and
  `execcopy.CopyFrom(ctx, m, path)` (`pkg/machine/internal/execcopy`).
- Give the service a URL (`Capabilities.URLs`, `Service`): `internal/e2e`
  TestURL fails without one even though `machinetest` allows none. Declare `URLs.Credential` only if the
  provider can mint a new token per `Service` call.

Then register it everywhere in [registration.md](registration.md).

Check: `go build ./...` and `go tool task check` (vet on every OS,
golangci-lint, repocheck, and two tools outside `go tool` it needs
installed: `shellcheck` for `check:shell` and `actionlint` for
`check:actions`). `check` and `ci` stop at the first tool that's missing,
before the tests: without those two, run the rest by name
(`go tool task verify check:vet check:go check:repo check:ubuntu test`),
and say in the PR which checks didn't run.

## 5. Run the harness offline

```bash
go tool task test:driver DRIVER=<name>
```

Without `LIVE=1` this runs only the offline stages, whatever keys are in
the environment. The first three count only this driver's own subtests:

- registration: `TestEveryRemoteDriverIsRegisteredEverywhere/<name>`. Fails
  if the driver isn't registered (no blank import), or isn't remote (its
  secret declares no `Sends`), or misses a place it checks
  ([registration.md](registration.md) lists them).
- refusals: `TestEveryDriverRefusesWhatItDoesNotDeclare/<name>`.
- definition: the driver's subtests of `TestSecrets`, `TestSizes`,
  `TestPrivileged`, `TestBaseFormat` and
  `TestEveryDriverDecodesItsDefinition`.
- fake-api: `TestConformanceFakeAPI`, every test in it, which must pass.

Fix the driver until they pass. Don't weaken a test to pass it.

One pass isn't enough for the fake: run it 20 times, several at once
(`go test -c`, then the binary with `-test.run '^TestConformanceFakeAPI$'`).
A failure now and then is a race, in the driver or the fake, and either is
work left. The E2B fake sent a command's output before its start event, and
lost it in 4 of 140 runs (Dec 14, 2026).

## 6. Run the harness live

Before the first live run, check that the driver keeps to its own pool: a
driver that lists outside it would let `internal/e2e`'s cleanup remove what
isn't its own. Make a VM of one name in two pools, then list both pools and a
third, and remove one:

```bash
set -a && . ~/.<name>.env && set +a
go build -o build/disco-vm ./cmd/disco-vm
p=probe-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
build/disco-vm --driver <name> --pool $p-a create vm
build/disco-vm --driver <name> --pool $p-b create vm
build/disco-vm --driver <name> --pool $p-c ls -a   # the header only
build/disco-vm --driver <name> --pool $p-a ls -a   # the header and vm, with one ID
build/disco-vm --driver <name> --pool $p-b ls -a   # the header and vm, with another
```

Write down both IDs. Only if every listing is right, remove one through the
driver, and look again:

```bash
build/disco-vm --driver <name> --pool $p-a rm -f vm
build/disco-vm --driver <name> --pool $p-a ls -a   # the header only
build/disco-vm --driver <name> --pool $p-b ls -a   # vm, with the same ID as before
build/disco-vm --driver <name> --pool $p-b rm -f vm
```

Then list the account through the provider's API and compare it with the
baseline: nothing of the baseline gone or changed, nothing of `$p` left.

If `$p-c` lists any row, the filter reaches outside the pool; if a pool
doesn't list its `vm`, it is too narrow; if the `rm` in `$p-a` took `$p-b`'s,
lookups cross pools. Any of those, and don't remove anything more through the
driver: its `rm` looks the VM up with the filter that just failed, and could
take someone else's. Remove each probe VM through the provider's API or
console by the ID you wrote down (a failed `create` names what it left), and
nothing else. Fix the driver, make the fake of step 3 catch it, and run the
probe again, with a new `$p`, until it passes, before any live run.

Then:

```bash
TEST_DRIVER_ENV=~/.<name>.env LIVE=1 go tool task test:driver DRIVER=<name>
```

The harness reads that file itself, and fails if a log holds the key:
the variables your definition's secret is read from, and any named like one
(`_TOKEN`, `_SECRET`). Put
every variable the run needs in it: the region and
`DISCO_VM_BASE`, and `DISCO_VM_E2E_LASTING_URL=1` if the VM's URL is the
same while it is stopped (`TestURL` fails without it, with an answer where
it wants a refusal). A full run makes about 30 VMs in 25 to 45 minutes, so
check the plan's hourly and monthly caps against that, after what the
baseline already uses.

With `LIVE=1` it also runs `TestConformance` and `internal/e2e` against the
provider: conformance in pool `conformance`, its VMs named for its run, and
`internal/e2e` in a pool of the run's own, `e2e-<8 hex digits>`, which the
harness prints as `e2e pool`. That suite removes every VM its pool lists, so
the harness never gives it `e2e` or a pool from the environment: another run
or host may be using those. The harness runs the live stages only when every
offline stage passed, and `internal/e2e` only when conformance passed. `internal/e2e`
also fails, removing nothing, if the pool the harness gave it
(`DISCO_VM_E2E_POOL`, whichever target the driver has) lists a VM before the
suite has made one: the driver's listing then reaches
past its pool. The probe above stays worth running first, since the check sees
only what the account holds when the suite starts. A driver with no case of its
own in `internal/e2e` gets the generic one, which needs
`DISCO_VM_E2E_REMOTE=1` (the harness sets it; set it in the driver's own
`test:<name>` task too): a fresh VM of
`DISCO_VM_E2E_IMAGE` (or else `DISCO_VM_BASE` from the environment, or the
driver's default base), written in `DISCO_VM_E2E_DIR`
(`/srv`), with `DISCO_VM_E2E_LASTING_URL=1` if its URL answers while the VM
is stopped and `DISCO_VM_E2E_NO_FROM=1` if a copy doesn't say what it was
made from. It is held to the remote drivers' checks (the service file's
`tcp:0.0.0.0:7302`, an https ingress URL, a pool URL that is the ingress URL
unless the token is in the URL, and with a lasting URL the same URLs running
and stopped), but not to a driver's own: give it a case of its own when it
needs one, such as a provider whose pool URL is not its ingress URL. A provider
that relays its URL to the guest's loopback has `tcp:127.0.0.1:7302` in its
service file, which the generic target, wanting `tcp:0.0.0.0:7302`, fails
until the driver has its own case.

`TestConformance` removes what it made and fails if anything of its run
is left, but an interrupted run (Ctrl-C, a timeout) skips that sweep. Its
VMs are named `conformance-<run>-` and then a number or a word (`-copied`,
`-across`, `-keyed`, ...) in pool `conformance`, and it also
makes a pool `conformance-<run>` (egress-to). Take `<run>`, eight hex digits, from a leftover VM's name in
pool `conformance`. The stage's log names it only in a failure about a VM,
so `grep -o 'conformance-[0-9a-f]\{8\}'` on it is a fallback.

`internal/e2e` doesn't fail on leftovers. As the harness runs it (no
`DISCO_VM_E2E_ROOT`) it removes every VM in its pool after each test, and
the pool is the run's alone.

So after every live run, and after an interrupted one, list your run's
pools and remove what's left of yours, with the `build/disco-vm` the probe
built:

```bash
build/disco-vm --driver <name> --pool conformance ls -a   # only conformance-<run>- names are yours
build/disco-vm --driver <name> --pool conformance-<run> ls -a
build/disco-vm --driver <name> --pool e2e-<hex> ls -a      # the harness's "e2e pool" line
build/disco-vm --driver <name> --pool $p-a ls -a           # the probe's, if it stopped early
build/disco-vm --driver <name> --pool <pool> rm -f <vm>
```

In pool `conformance`, remove only names of your `<run>`: another host's
run may be going on beside yours, under another.

Those listings are the driver's own, so they can't show what the driver
misses. List the account through the provider's API too, VMs and whatever
else it keeps or bills (snapshots, disks, images), and compare it with the
baseline. What the baseline holds is not yours, however it is named. What
is new and carries your run's names or pools, or an ID you wrote down, is
yours: remove it by its ID. What is new and isn't (another host's run, the
user at work) you leave, and name it to the user; don't guess. A provider
may clean up late (Vercel's snapshots took up to 26 minutes), so look again
before calling one a leak. A listing can also leave things out on purpose:
Daytona's image search shows unnamed images only with `anonymous=true`.
Check it with something you know is there.

Not every method has a shared live test: none runs a command as another user,
or reads `PoolResources`. Try each on the provider by
hand, or in a live test of the driver's own, and say which in `DESIGN.md`.

The harness names a test that took over five minutes as slow. It may have
waited out a call the provider never answered, and passed: look in its log.

If you change the driver after a live run, run the harness again: the
results that count are the final code's.

A failure is one of three things:

1. The driver is wrong: fix it, and make the fake reproduce what the
   provider did, so the fake run fails without the fix.
2. The provider can't: take the capability out, refused cleanly.
3. The suites missed it: something broke that no test caught. Add the test
   to the shared suite (`pkg/machine/machinetest`, `internal/e2e`, or the
   refusals test), not only to this driver, and add a line to
   [pitfalls.md](pitfalls.md). This is how the next driver gets caught.

## 7. Record what ran

Fill in what step 4 made. Three documents, in detail: facts someone needs,
not length. `docs/drivers/boxd.md`, `docs/drivers/archil.md` and
`pkg/machine/daytona` show the depth.

- `docs/drivers/<name>.md`, for someone using the driver:
  - what the provider is, and what isolates one VM from another;
  - getting an account and a key, step by step;
  - every variable and flag, in a table: required or not, its default, and
    where it is sent;
  - a worked example, with the output: create, exec, copy, stop, start,
    commit, a fence, the URL, remove (each the driver has);
  - what it supports and what it doesn't, with the error each refusal gives;
  - the plan's limits and what happens at each, what costs money, and how to
    find and remove what is left;
  - troubleshooting: each error a run really gave, its cause and its fix.
- `pkg/machine/<name>/DESIGN.md`, for someone changing it:
  - how a VM, its pool, its name and "stopped" are kept on the provider;
  - every `Driver` method, the calls it makes, and what it does when one
    fails;
  - every capability, declared or left out, and why;
  - the guest channel, fences, URLs, and where each secret goes;
  - the states, the waits and their bounds, with the times measured;
  - "Seen on <provider>", dated, and "Not checked".
- `pkg/machine/<name>/REVIEW.md`, for a reviewer: the rules a change must
  not break, each with the failure behind it and the test that holds it.

Every claim in them was seen on the account, with the date, or is called
the provider's own claim. Run a command before writing it down as an
example, and put no key, token or signed URL in one. Repocheck fails a
`DESIGN.md` over 600 lines.

Then:

- The driver's column in the root `DESIGN.md` proof table: what passed,
  where, and the date. What didn't run stays ⬜, with why.
- In the PR: the harness's summary for the offline and the live run.

## Done when

- `go tool task test:driver DRIVER=<name>` passes offline, and with
  `LIVE=1`. Every skip is one of: a capability the driver doesn't declare;
  a check the fake run can't make (`HostGuest`'s network checks, a
  `machinetest.Config` hook the fake can't act out); or a test of
  `internal/e2e`'s that only the fake driver runs. Any other skip, such as
  a nil hook the driver could set, is work left.
- The three documents of step 7 cover all it lists, and the worked example
  in `docs/drivers/<name>.md` runs as written from a clean shell.
- `go tool task ci` passes: every test of the driver's own package (with
  `-race`), any shared test added in step 6 against every other driver,
  and the checks.
- Nothing of yours is left on the provider's account, and everything the
  baseline held is still there, as it was.
- The driver makes, lists and removes only what its pool's labels (or,
  without labels, its pool's prefix) name, and the fake of step 3 holds it
  to that.
- Every failure found on the way is a test now, in the driver's package or
  the shared suite.
