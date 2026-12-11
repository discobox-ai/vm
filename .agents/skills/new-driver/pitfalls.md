# Pitfalls past drivers hit

Each line is what went wrong, then the rule, then where it was found. Read
the source when a line applies to your provider. When the harness catches
something new, add a line here and a test to the shared suite. The
`boat/` sources are in vm#303 until it merges. "E2B run" lines are what the
skill's first run, an E2B driver on Dec 11, 2026, found.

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

## Calls that fail halfway

- A create whose answer was lost (5xx, cancel) can still make a sandbox.
  Label each create and fork with a token of the call, and search for it so
  nothing leaks. A 4xx made nothing. (`boat/REVIEW.md`, `boat/DESIGN.md`)
- After a 429, retry with a new idempotency key, honour `Retry-After` with
  a bound; a 429 at the account's cap is `ErrCapacity`. (`boat/DESIGN.md`)
- Only an outcome you don't know needs undoing. A resume refused with a 4xx
  didn't happen. (`boat/REVIEW.md`)
- A delete that errored may still have happened. Read back and finish; don't
  act on the VM after the delete was sent. (`boat/REVIEW.md`,
  `archil/REVIEW.md`, `daytona/REVIEW.md`)
- 502, 503 and 504 are `ErrUnavailable`; 500 and 429 are not.
  (`archil/DESIGN.md`, `boxd/DESIGN.md`)
- Every wait has a bound, even when the caller passes
  `context.Background()`. A 409 on stop isn't success. (`archil/REVIEW.md`)
- No fixed sleeps. A sleep in the code almost always hides a bug: wait on
  the provider's state. (`pkg/machine/machine.go`, `Start`)

## Names, labels and listings

- Two creates of one name both succeed. The oldest labeled sandbox is the
  VM; the other gives way with `ErrExists` and removes its own.
  (`daytona/REVIEW.md`, `boat/DESIGN.md`)
- Looking a VM up by name finds a leftover. Find VMs by labels only.
  (`archil/REVIEW.md`)
- A fork inherits its source's labels, or none. Always send a fork its own
  labels; anything that lists also finds unlabeled forks by name prefix.
  (`archil/REVIEW.md`, `daytona/REVIEW.md`)
- A name over the provider's limit gets a raw 400. Check names against the
  API's limits before calling. (`archil/REVIEW.md`)
- A listing flaps: E2B listed a new sandbox, then missed it on the next
  call, so a destroy deleted nothing and left a billable VM. Merge two
  listings in a row for any lookup or delete by name, read an instance by
  its ID first, and have the fake miss a sandbox once after it first lists
  it. (E2B run)
- A list filter is sent the way the provider parses it. E2B wants
  `state=running,paused`, and answers a repeated `state` with a 400. Probe a
  multi-value filter by hand, and have the fake refuse the wrong form.
  (E2B run)
- A short page looks like the whole list. Page to the end, treat a repeated
  cursor as an error, and have the fake page two at a time.
  (`archil/REVIEW.md`, `daytona/REVIEW.md`)

## Commit and copies

- A commit killed between calls, or two at once. Commit by fork then delete
  the old, with labelled phases; a destroy can come in the middle.
  (`daytona/REVIEW.md`)
- A copy kept the old URL token. A fork gets its own token or host; the old
  one opens nothing. (`boat/REVIEW.md`, `daytona/REVIEW.md`)
- A fork came back unfenced. A fork keeps the VM's fence; only an enforced
  read-back counts. (`boat/REVIEW.md`, `daytona/DESIGN.md`)

## Fences and secrets

- No fence asked means the provider's own policy, not "open".
  (`boat/REVIEW.md`)
- Don't declare `EgressCloseDNS` where the provider resolves allowed names
  itself. (`daytona/DESIGN.md`)
- A token in a URL ends up in a log. No error, log line or test message
  holds the URL (`redactURL`; e2e's `secretURL`). (`daytona/REVIEW.md`,
  `boat/REVIEW.md`, `pkg/machine/REVIEW.md`)
- A wrong token answered 404, not 401. Set
  `machinetest.Config.URLRefusalStatus` and `URLRemovedStatus`.
  (`pkg/machine/REVIEW.md`, `boat/DESIGN.md`)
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
- A host key changes at every resume. Pin it per operation; one SSH
  connection per operation; a session that failed to start isn't retried.
  (`boat/DESIGN.md`)
- A signal over SSH reaches only `sudo`. Kill as root with a script; exec
  the argv, never through a shell builtin. (`boat/REVIEW.md`)
- `Machine.Done` closed on a pause that keeps memory, so a paused machine
  read as stopped. Done closes on a stop only; a pause whose mode the
  provider hasn't settled yet is neither. (E2B run)
- A guest agent that starts deaf. Restart it once on a cold boot, never on
  a resume. (`daytona/DESIGN.md`)

## Reports and failures

- A failed create leaves a sandbox. The error names what it left, and
  `machinetest` fails on leftovers. (`archil/REVIEW.md`,
  `pkg/machine/REVIEW.md`)
- The fake accepted what the provider refuses. The fake mirrors what the
  provider was seen to do, field by field. (`boxd/REVIEW.md`,
  `archil/REVIEW.md`)
- A URL worked in the fake and answered `403` live: E2B's team default made
  sandbox URLs private. Set every access setting the provider has a team
  default for explicitly at create, have the fake default to the
  restrictive side, and test the URL with no credential. (E2B run)
- `Service` answered `ErrUnsupported` on a driver with no URLs. Every
  driver answers a running VM's service (empty without URLs), and
  `ErrNotRunning` otherwise. (E2B run)
- A stopped VM's report listed a guest init with unknown health. A VM not
  running reports no guest init. (E2B run)
- `Boot` read the VM before it refused a display, so the refusal dialed.
  Refuse what the options ask for before any call, in `Boot` as in `Start`.
  (E2B run)
- A region was added and listings silently narrowed. Make it required.
  (`pkg/machine/REVIEW.md`)
