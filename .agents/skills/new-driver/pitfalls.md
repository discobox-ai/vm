# Pitfalls past drivers hit

Each line is what went wrong, then the rule, then where it is written down
or which test enforces it. Read the source when a line applies to your
provider. When a run finds something new, add a line here; when the suites
missed it, add the shared test too, and name it on the line.

## The provider's state

- A listing lags a create (about 4 s on Daytona) and a delete (about 14 s).
  Create, commit and destroy wait for the listing; a call given an instance
  reads it by ID first. (`daytona/REVIEW.md`)
- A read just after a start says `assigned` or `starting`. Treat it as
  not yet running and read again until it settles, with a bound; the fake
  gives the same lag (`staleStarts`). (`daytona/DESIGN.md`,
  `docs/drivers/remote.md`)
- A NotFound right after a create doesn't mean the VM is gone. Read again;
  confirm a destroy's NotFound against the listing. (`boxd/REVIEW.md`)
- The provider says OK before the change applies. Read it back until it
  shows, within a bound. (`boxd/REVIEW.md`, daytona's fence)
- `--wait` or an early answer taken as settled. Poll the guest
  (`systemctl is-system-running`). (`boxd/REVIEW.md`, `archil/REVIEW.md`)
- The provider deletes or pauses idle sandboxes (Daytona: 300 s by
  default). Set the lifecycle on every create and fork, and renew it at
  start and attach. (`daytona/REVIEW.md`)
- A stop kept the machine warm, so a start a moment later found the
  processes and `/tmp` from before it (Boat, Dec 13, 2026). Reboot a
  guest that kept its boot ID: a driver that ends the guest's init at a stop
  leaves no process either way. (`machinetest`'s `a-quick-restart-is-a-new-boot`,
  which only a live run makes; have the fake keep its processes over a stop.)
- A guest powered itself off, and the provider read it as running and failed
  its stop (Boat, Dec 13, 2026). The VM must read stopped, start again, and
  be removed. (`machinetest`'s `a-guest-powers-itself-off`, which
  a live run skips only with a reason, `Config.SkipPowerOff`. It failed on the Vercel driver, Dec 14, 2026: the
  VM still read running after 5 minutes.) Daytona also goes on reading
  one as running, with the driver on main too (Dec 14, 2026). Try
  both `systemctl poweroff` and `poweroff -ff`, and say in
  `docs/drivers/<name>.md` what each does.
- A destroy failed because its wait took `deleting` for a broken sandbox
  (Daytona, Dec 13, 2026). The fake had gone straight to deleted. Wait every
  state on the way out, and have the fake show them.
- A shutdown took 24 s: the guest was gone before the provider said how
  `systemctl poweroff` had ended (Daytona, Dec 13, 2026). Read the VM's state
  beside the command, and have the fake never answer it.
- A provider cleans up later than it says: snapshots of Vercel's deleted
  sandboxes stayed for seconds to 26 minutes, in no listing of VMs (Dec 13,
  2026). `machinetest`'s leftover check reads the driver's own listing, so
  it can't see one. List everything the provider bills, and wait before
  calling it a leak.
- A provider restores every sandbox of a template from one saved memory, so
  each guest had one boot ID and one `/etc/machine-id`, a copy's too (E2B, Dec
  14, 2026). What a guest takes for random at boot is another's as well. Make
  the machine ID on the host, and hand over only a cold boot. No shared test
  checks it; have the fake give every guest the same one.
- A provider that snapshots only a running sandbox makes a commit boot the
  VM. Tie the snapshot to the run it was taken in (E2B's `startedAt`), so a
  VM started since is never copied from an old one, and compare times to the
  millisecond: E2B cuts nanoseconds once it is paused
  (Dec 14, 2026).

## Calls that fail halfway

- A delete that errored may still have happened. Read back and finish; don't
  act on the VM after the delete was sent. (`archil/REVIEW.md`,
  `daytona/REVIEW.md`)
- 502, 503 and 504 are `ErrUnavailable`; 500 and 429 are not.
  (`archil/DESIGN.md`, `boxd/DESIGN.md`)
- The provider did what a call asked, and its answer never came: one of
  Vercel's calls was held for the driver's whole 5 minute limit after the
  sandbox had stopped (Dec 13, 2026). Read the state beside a long call,
  give a call that is safe to repeat seconds rather than minutes, and ask
  again. The suite passes, 5 minutes late, and the harness only names the
  test as slow. Have the fake do a request and not answer it.
- A guest command's connection dropped before the provider said how it
  ended, and it read as the command failing. The outcome is unknown: return
  `ErrUnavailable`, and run again only what is safe to run twice, even while
  the first still runs. Never rerun a request's own command. The core's
  staged copy retries what wraps `ErrUnavailable`. Have the fake drop a
  connection before the exit; no shared test does.
  (`pkg/machine/REVIEW.md`, `archil/REVIEW.md`, vm#345)
- Every wait has a bound, even when the caller passes
  `context.Background()`. A 409 on stop isn't success. (`archil/REVIEW.md`)
- No fixed sleeps. A sleep in the code almost always hides a bug: wait on
  the provider's state. (`pkg/machine/machine.go`, `Start`)

## Names, labels and listings

- Two creates of one name both succeed. The oldest labeled sandbox is the
  VM; the other gives way with `ErrExists` and removes its own.
  (`daytona/REVIEW.md`, `daytona/DESIGN.md`)
- Looking a VM up by name finds a leftover. Find VMs by labels only.
  (`archil/REVIEW.md`)
- A fork inherits its source's labels, or none. Always send a fork its own
  labels; anything that lists also finds unlabeled forks by name prefix.
  (`archil/REVIEW.md`, `daytona/REVIEW.md`)
- The provider's workspace is shared by other discobox servers, their
  pools, and the user's own sandboxes. A lookup or delete filtered by name,
  or a listing acted on as a whole, takes what isn't the pool's. Filter by
  the pool's labels, and by its full `dvm-<pool>--` prefix only where the
  provider takes no labels. (SKILL.md, "The account is shared"; the fake's
  foreign sandboxes, step 3)
- `internal/e2e` removes every VM its pool lists, and pool `e2e` was every
  run's. The harness gives each run a pool of its own, `e2e-<hex>`.
  (`TestTestDriverScript`, "each run's e2e pool is its own")
- A name over the provider's limit gets a raw 400. Check names against the
  API's limits before calling. (`archil/REVIEW.md`)
- A listing can miss a sandbox it listed a moment before (seen on E2B,
  Dec 11, 2026), and a destroy that reads it then deletes nothing. Merge
  two listings in a row for a lookup or delete by name, read an instance by
  its ID first, and have the fake miss a sandbox once. No shared test
  catches this: `machinetest`'s leftover check reads the same listing, so
  only the fake's miss tests it.
- Two creates of one name each read a listing that missed the other's, and
  both won. Merge two listings to pick the winner too, not only for a
  lookup. Have the fake run two creates at once.
- A short page looks like the whole list. Page to the end, treat a repeated
  cursor as an error, and have the fake page two at a time.
  (`archil/REVIEW.md`, `daytona/REVIEW.md`)

## Commit and copies

- A commit killed between calls, or two at once. Commit by fork then delete
  the old, with labelled phases; a destroy can come in the middle.
  (`daytona/REVIEW.md`)
- A copy kept the old URL token. A fork gets its own token or host; the old
  one opens nothing. (`daytona/REVIEW.md`)
- A base shipped no `/etc/machine-id`, so systemd's first boot waited at a
  prompt for good (Vercel's Arch image, Dec 13, 2026), and a copy has its
  source's. Write a new one at every create. No shared test checks it.
- A fork came back unfenced. A fork keeps the VM's fence; only an enforced
  read-back counts. (`daytona/DESIGN.md`)

## Fences and secrets

- A provider's allowlist left a host open that the list doesn't name: under
  `allowOut`, E2B keeps the guest's resolver, 8.8.8.8, reachable on every
  port (HTTPS included), even denied by address (seen Dec 11, 2026). Probe
  each fence from inside a live guest (curl to an address the list doesn't
  name, on 443), and don't declare a fence the provider can't hold. No
  shared test catches this: `a-fenced-instance` reads the fence back as
  the driver reports it, and `close-dns` asks resolvers on port 53 only.
  E2B's `dnsServers: []` closes 8.8.8.8, but then it reaches an allowed
  host at any address, as `close-dns` would.
- A provider's proxy accepts every TCP connect, then closes it: under any
  E2B fence, port 53 included (seen Dec 11, 2026). `close-dns` and the
  `pool` probe count `exec 3<>/dev/tcp/<resolver>/53` succeeding as an open
  resolver, so such a provider fails them even with DNS held closed. Don't
  declare `EgressCloseDNS` there.
- Don't declare `EgressCloseDNS` where the provider resolves allowed names
  itself. (`daytona/DESIGN.md`)
- A token in a URL ends up in a log. No error, log line or test message
  holds the URL. (`daytona/REVIEW.md`; `machinetest`'s `redactURL`)
- A wrong token answered 404, not 401. Set
  `machinetest.Config.URLRefusalStatus` and `URLRemovedStatus`.
  (`daytona/REVIEW.md`, `daytona/conformance_test.go`)
- The key was sent to a per-region data plane. The key goes only to the
  hosts in `SecretSends`; use per-sandbox tokens elsewhere.
  (`daytona/REVIEW.md`, `pkg/machine/REVIEW.md`)
- `http.DefaultClient` or `os.Getenv` in a driver. Use
  `Config.HTTPTransport()`, `Dialer()` and `RootCAs`; settings come only
  from config. (`pkg/machine/REVIEW.md`)

## The guest channel

- A stdin call that fails can't be resent, and output can be evicted
  silently. A failed stdin write kills the process; an eviction fails it.
  (`daytona/DESIGN.md`, `archil/REVIEW.md`)
- A fake that sets `cmd.Stdin` to the channel makes `Wait` hang until stdin
  closes. Copy stdin in a goroutine of the fake's own (`runWithStdin`).
  (`daytona/REVIEW.md`, `archil/REVIEW.md`, vm#327)
- HTTP/2 output streams starve one another. Speak HTTP/1.1 to the guest.
  (`daytona/REVIEW.md`)
- The provider cut a command's output stream after minutes, with no error,
  while the command ran on (Vercel, 341 s, Dec 13, 2026). The end of a
  stream is not an exit: pick it up again, and ask for the exit code. Have
  the fake cut a stream.
- The provider's kill reached the `sudo` it wraps a command in, and not the
  command (Vercel, Dec 13, 2026). After a kill, look in the guest for the
  process, a background child and an orphaned grandchild.
- A command exits on the last of its stdin, and the write's answer is then a
  404 or a 504. That chunk arrived: don't fail the process for it.
- A command API that answers output as JSON text loses bytes that aren't
  UTF-8. Send every byte value through it before relying on it.
- Over SSH, sshd may ignore `signal`, closing a session kills nothing, the
  exit comes before the output ends, a child can hold the session open, and
  a connection's eleventh session is refused. Kill by a token in the
  environment, bound the wait after the exit, and have the fake do all five.
- `Machine.Done` closed on a pause that keeps memory, so a paused machine
  read as stopped. Done closes on a stop only. Enforced by `machinetest`
  pause-and-resume ("a paused machine reads as stopped").
- A guest agent that starts deaf. Restart it once on a cold boot, never on
  a resume. (`daytona/DESIGN.md`)
- A provider's reconnect to a running command gives only the output written
  after it, with nothing to say some was lost (E2B, Dec 14, 2026). Check
  with numbered lines before you resume a stream on one; where output is
  lost, a cut stream is `ErrUnavailable`.
- The provider's kill reached one process and left its children (E2B, Dec 14,
  2026). Give the command a session of its own and kill that group with a
  second command. `setsid` keeps the PID only where its caller leads no
  process group: a provider that starts each command in its own group gets a
  fork, a PID that exits at once and a kill that reaches nothing. Compare the
  provider's PID with `setsid --wait sh -c 'echo $$'` first; where they
  differ, kill the group by the PID the command itself reports. dash takes `kill -KILL -PID`, and not
  `kill -KILL -- -PID`.

## Reports and failures

- A failed create leaves a sandbox. The error names what it left.
  (`archil/REVIEW.md`; `machinetest`'s leftover check)
- The fake accepted what the provider refuses. The fake mirrors what the
  provider was seen to do, field by field. (`boxd/REVIEW.md`,
  `archil/REVIEW.md`)
- A URL worked in the fake and answered `403` live: an account default
  made sandbox URLs private (seen on E2B, Dec 11, 2026). Set every access
  setting the provider has an account default for explicitly at create,
  and have the fake default to the restrictive side. Enforced by
  `internal/e2e` TestURL, which reads a guest server at the URL.
- `Service` refused a running VM on a driver with no URLs. A running VM's
  service is answered, empty without URLs (enforced by `machinetest`
  start-attach-and-stop, "service of a running instance"); a stopped
  one's is `ErrNotRunning` unless its URLs outlive a stop
  (`Driver.Service`).
- A stopped VM's report listed a guest init. A VM not running reports none.
  Enforced by `machinetest` start-attach-and-stop ("report of a stopped
  instance").
- `Boot` read the VM before it refused a window, so the refusal dialed.
  The refusals stage asks `Boot` to refuse first unless the driver is in
  `bootsLookUpFirst`; refuse first, as `Start` does, rather than join that
  list. Enforced by `refusals_test.go`.
- A region was added and listings silently narrowed. Make it required.
  (`pkg/machine/REVIEW.md`)
- A driver with an image of its own declared no `Definition.Base`, so its
  help said it refuses a fresh VM, and the refusals stage skipped its fresh
  creates (Boat, Dec 13, 2026). Declare a base wherever `Create` takes no
  `From`. Enforced by `refusals_test.go`.
- A key lacked one action a capability needs (Boat's `host`). Call each
  action where it is needed and nowhere before, so a key without it fails
  that alone and not every create, and report the live tests it fails.
