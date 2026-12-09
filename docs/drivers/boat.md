# boat driver (any host, Linux guest in Boat's cloud)

**Scope:** `pkg/machine/boat`. No agent of disco-vm's runs in a boat guest:
its operations (`machine.Guest`) are SSH sessions, with a key the driver
makes and installs at every start.

**Done means:**

1. `machinetest.Run` passes against Boat itself: `TestConformance` with
   `BOAT_API_KEY` set (`go tool task test:boat`), and against a fake API
   everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=boat`. Not yet: it reaches
   a VM's service at its URL, and the driver gives no URL yet.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: started on Dec 8, 2026. Create, start, stop, exec, copies, and
commit as a fork are done. The conformance suite passes against Boat itself
(Dec 8, 2026, a free trial: every subtest it runs, nothing left behind;
again on Dec 9, 2026 at `9389a9f`, after the review of PR #289, 846 s;
and on Dec 9, 2026 with network controls on the $500 plan, 1230 s, 20
passed, 14 skipped, its fences included) and against a fake of Boat's
API. Egress fences work with `networkControls` (below); URLs are not done. See
[pkg/machine/boat/DESIGN.md](../../pkg/machine/boat/DESIGN.md) for what it
does, what was seen on Boat, and what is not done, and ADR
[26-12-08-916](../adr/26-12-08-916-a-boat-vm-is-a-sandbox-its-labels-name-and-its-guest-is-reached-over-ssh.md).

## Environment

The command line and `go tool task test:boat` read these. A program that
embeds the driver passes the same values in `machine.Config` instead (ADR
26-11-11-215).

| Variable | Required | What it is |
|---|---|---|
| `BOAT_API_KEY` | yes | A Boat API key, sent as a bearer token to Boat's API alone. Never commit it. |
| `BOAT_BASE_URL` | no | Another API in place of Boat's, for a test. It is sent the key. |

There is no base and no region: a fresh VM is Boat's Ubuntu, and Boat
places it (in Germany, Finland or France, by Boat's own account).

A scoped key needs these actions on sandboxes: create, read, update, stop,
resume, fork, delete, and `ssh`, which installs the driver's SSH key. A
key without `ssh` fails the first start at once, naming the refusal.
`account.read` is optional: with it, `Check` also asks Boat whether the
account may start a sandbox now; without it, a plan that refuses starts
fails at the first create. Checked on Boat on Dec 9, 2026.

## What Boat is

Boat (https://boat.dev, docs at https://docs.boat.dev, API reference at
https://docs.boat.dev/openapi/boat-v1.yaml) runs persistent Ubuntu VMs
behind a REST API at `https://boat.dev/api/v1`, authenticated with an API
key as a bearer token. Each VM is a sandbox with an ID, labels, a size
(small, default, large, xlarge) and a state. A stop keeps its disk, and a
resume boots it again. There is no pause. A fork makes a new sandbox of a
sandbox's newest snapshot, and starts it.

A VM is a sandbox labeled with its pool and its name. Boat boots it with
systemd as PID 1, and its account `user` has passwordless `sudo`, so the
driver runs every operation as root over SSH and starts nothing in the
guest. A committed VM is a fork of the VM's stopped sandbox, and the old
sandbox is deleted. A VM created from it is a fork of that.

Boat stops a sandbox on its own after `ttlSeconds`. The driver sends none
(never), except on a free trial, which refuses that: there a VM stops two
hours after each start, the longest a trial allows. A trial also runs two
sandboxes at once and makes 25 an hour; a create past the running cap is
`ErrCapacity`.

Every VM is made with `noEnv`, so it holds none of the account's secrets
and can't act on the account or other sandboxes.

## Egress fences

Set `BOAT_NETWORK_CONTROLS=true` (config `networkControls`) to hold
egress fences as Boat's network policy: an empty fence is `deny`, and a
list is `allow` with up to 100 domains, wildcards (`*.example.com` also
covers `example.com`), or public addresses and ranges. Boat refuses a
private address. The key needs `network.write`, and the account Boat's
$500/month plan or higher; below it every policy is refused with 403
`plan_required`. Off by default, the driver holds no fence and sends no
policy.

What the policy does, as seen on Boat on Dec 9, 2026:

- A change is enforced in about a second, and holds across a stop and a
  start. A create, a start and `SetEgress` on a running VM return once it
  is enforced.
- Under `deny` nothing resolves and nothing connects, raw TCP included.
  Plain HTTP gets Boat's own empty 403.
- Under `allow`, a domain entry is matched by TLS SNI or HTTP `Host`, and
  Boat connects by name: an allowed name pointed at another address still
  reached the real host over plain HTTP.
- An allow list of addresses alone leaves DNS open, so the driver doesn't
  hold `close-dns`.
- To fence a VM to another VM (a pool's host), allow the other sandbox's
  `ip`, which is IPv6. Its IPv4 takes no connection in. Boat's guest runs
  `ufw`, which drops connections in until a port is allowed.
- The driver's policy never names the inbound side, which Boat leaves
  open, so the driver's SSH keeps working.
- A fork keeps its source's policy unless it is sent one, so Commit drops
  the fence of the stopped fork, and a VM made from a committed VM gets
  its own.

These facts are from Boat's documents and from Boat itself, read and seen on
2026-12-08.

## Not done

- **URLs.** Boat's port URL answers one token per port, shared by every
  caller, that can't be revoked alone. The owner accepted that on Dec 9,
  2026, provided it's documented, as daytona's credentials are. Not built
  yet: an ingress URL asked off needs Boat's `inbound: boat-only`, which
  is part of the same network policy.
- **Install, pause, volumes, members.** Refused (`ErrUnsupported`).
