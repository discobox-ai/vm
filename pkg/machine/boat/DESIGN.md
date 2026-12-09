# pkg/machine/boat

A driver for Boat (`https://boat.dev/api/v1`), whose sandboxes are
persistent Ubuntu VMs. It runs on every host OS: the hypervisor is Boat's
(ADR 26-11-03-676). ADR
[26-12-08-916](../../../docs/adr/26-12-08-916-a-boat-vm-is-a-sandbox-its-labels-name-and-its-guest-is-reached-over-ssh.md)
(Proposed) records the decisions; this file records how they are carried
out. Statements about Boat are from its OpenAPI document and docs (read
Dec 8, 2026), except those marked as seen on Boat, which were checked live
on Dec 8, 2026. `TestConformance` passed on Boat itself on Dec 8, 2026
(a free trial, 808 s): every subtest it runs, the commit, copy, and
copy-of-a-copy ones included, and nothing left behind.

## How a VM is kept

- **A VM is a sandbox** labeled `ai.discobox.vm.pool` and
  `ai.discobox.vm.instance`, named `dvm-<pool>--<name>` (`names.go`), and
  found by label (`GET /sandboxes?label=k=v`, oldest first). Of two
  sandboxes labeled for one VM, the oldest is the VM, and a create that
  finds an older one gives way (`ErrExists`) and removes its own, as on
  archil and daytona.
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
  still the VM, being older. A VM
  made from a committed VM is a fork of its sandbox, labeled
  `ai.discobox.vm.from`, at the committed VM's size unless one is asked. A
  fork kept its source's files once the source was deleted (seen on Boat).
- **One narrow race is known and left**: two commits of one VM at once,
  where one removes the other's finished fork between that commit's read
  of it and its delete of the old sandbox, and the first has not forked yet.
  The VM's disk is then lost. discobox commits a VM once, and Boat has no
  compare-and-set to close it.
- **Every driver process installs its own key** on each start and attach,
  and Boat keeps adding them to the guest's authorized keys, which a commit
  and a copy carry along. The private keys are only ever in memory.
- **In an organization**, Boat's listing holds every sandbox the
  organization pays for, whoever made it, so two members using one pool
  name see each other's VMs. Use a pool of your own there.
- **No egress fence, URLs, pause or install yet.** Each is refused
  (`ErrUnsupported`) and the conformance suite skips it. Boat's network
  policy needs a key with `network.write`, and its port URLs answer one
  token per port that can't be revoked alone (ADR 26-12-08-916,
  Deferred).

## The guest

- **SSH**, with an Ed25519 key the driver makes in memory at `New`. Every
  start and attach installs it (`POST .../sshkey`) and pins the host key
  Boat answers with, which changes at every resume. The address is
  `sshEndpoint`, or else `machineIp` at port 22.
- **Every operation runs as root** through `sudo -n`, as Boat's account
  (`user`) is not root: `execScript` runs the argv in its directory, as
  root or as `ExecRequest.User` (`sudo -u`), with its variables set by
  `env`. Copies are `copyin.Script` and a `tar -c` in a session.
- **Boat's own systemd** is the guest's; the driver starts nothing.
- **A shutdown** is a `sync`, then Boat's stop; a kill is Boat's forced
  stop. A reboot is refused.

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
