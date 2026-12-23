# boat driver (any host, Linux guest in Boat's cloud)

**Scope:** `pkg/machine/boat`. No agent of disco-vm's runs in a boat guest:
its operations (`machine.Guest`) are SSH sessions, with a key the driver
makes and installs at every start.

**Done means:**

1. `machinetest.Run` passes against Boat itself: `TestConformance` with
   `BOAT_API_KEY` set (`go tool task test:boat`), and against a fake API
   everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=boat` (`go tool task
   test:boat` runs it after the conformance suite). Not yet run: it needs a
   key with the `ssh` and `host` actions.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: started on Dec 8, 2026. Create, start, stop, exec, copies, and
commit are done; since Dec 23, 2026 a commit keeps the stopped sandbox as
the committed VM. The conformance suite passes against Boat itself
(Dec 8, 2026, a free trial: every subtest it runs, nothing left behind;
again on Dec 9, 2026 at `9389a9f`, after the review of PR #289, 846 s)
and against a fake of Boat's API. A VM's service is at its port's hosted
URL, which answers only the port's token, in the URL; this is built and
passes against the fake, and was checked by hand on Boat itself (Dec 10,
2026); its conformance case and `internal/e2e` are not yet run there. Egress
fences are not done (below). See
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

There is no region, and one base: a fresh VM is Boat's Ubuntu. Leave
`DISCO_VM_BASE` empty or set it to `ubuntu`; any other base is refused.
Boat places the VM (in Germany, Finland or France, by Boat's own account).

A scoped key needs these actions on sandboxes: create, read, update, stop,
resume, fork, delete, `ssh`, which installs the driver's SSH key, and
`host`, which hosts the service's port at its URL. A key without `ssh`
fails the first start at once, naming the refusal; one without `host`
fails every `url` (and `Service`) with Boat's 403
`api_key_action_forbidden`, "This API key cannot perform host" (seen on
Boat by #289's author, Dec 9, 2026).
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
guest. A committed VM is the VM's stopped sandbox itself, as archil's. A
VM created from it is a fork of that, with a URL and token of its own.

Boat stops a sandbox on its own after `ttlSeconds`. The driver sends none
(never), except on a free trial, which refuses that: there a VM stops two
hours after each start, the longest a trial allows. A trial also runs two
sandboxes at once and makes 25 an hour; a create past the running cap is
`ErrCapacity`.

Every VM is made with `noEnv`, so it holds none of the account's secrets
and can't act on the account or other sandboxes.

A VM's service listens on the guest's loopback, at port 7302, and its URL
is Boat's hosted port (`POST .../host`, relayed to the loopback), at
`https://<sandbox>-7302.on.boat.dev?_token=<token>`. That URL is a secret:
the token in it is the port's, the same for every caller and every call,
with no expiry, and Boat revokes none alone. It ends with the sandbox, so a
destroy retires it; after a commit it reaches only the stopped committed VM,
which a request does not start. `disco-vm url --credential` prints `(in the
URL)` and `never` for it. The owner accepted such a token on Dec 9, 2026
(#290), in place of a credential minted per caller. Boat hosts a port of a
running sandbox alone, so `url` of a stopped VM is refused as not running.
The URL is the ingress URL; a VM whose ingress URL is asked off has none.
There is no pool URL, as the driver fences no VM to another. The URL is a
link: Boat's edge answers it with a redirect that drops the token and sets
a cookie, which a request then needs. The driver reports that
(`URLs.Cookie`): a client gets the cookie first with a `GET`, as a redirect
drops a `POST`'s body, and sends the cookie after.

These facts are from Boat's documents and from Boat itself, read and seen on
2026-12-08.

## Not done

- **Egress fences.** Boat's network policy (`PUT .../network`) needs a key
  with `network.write` and Boat's $500/month plan or higher: below it, a
  policy is refused with 403 `plan_required` (perk `networkControls`, seen
  on the $20 plan on Dec 9, 2026). Waiting on the owner's decision on the
  plan.
- **A pool URL.** None is given: the driver fences no VM to another, which
  waits on the egress fences above.
- **Install, pause.** Refused (`ErrUnsupported`): a fresh VM is Boat's Ubuntu, with nothing to install, and Boat has no pause.
