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
commit as a fork are done. The conformance suite passes against Boat itself
(Dec 8, 2026, a free trial: every subtest it runs, nothing left behind;
again on Dec 9, 2026 at `9389a9f`, after the review of PR #289, 846 s;
and on Dec 9, 2026 with network controls on the $500 plan, 1230 s, 20
passed, 14 skipped, its fences included) and against a fake of Boat's
API. On Dec 14, 2026, with fences on by default, it had 19 passed, 9
skipped and 2 failed, every fence case passing (below). A VM's service is
at its port's hosted URL, which answers only the port's token, in the URL;
this is built and passes against the fake, and was checked by hand on Boat
itself (Dec 10, 2026). Its conformance case ran on Boat on Dec 14, 2026
and failed, as did `start-attach-and-stop`, because the key lacks the
`host` action (403); `internal/e2e` is not yet run there. Egress fences are on by default
(below). See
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
| `BOAT_NETWORK_CONTROLS` | no | `false` turns egress fences off, for a plan below Boat's $500/month one. On when unset (below). |

There is no region, and one base: a fresh VM is Boat's Ubuntu. Leave
`DISCO_VM_BASE` empty or set it to `ubuntu`; any other base is refused.
Boat places the VM (in Germany, Finland or France, by Boat's own account).

A scoped key needs these actions on sandboxes: create, read, update, stop,
resume, fork, delete, `ssh`, which installs the driver's SSH key, and
`host`, which hosts the service's port at its URL. A key without `ssh`
fails the first start at once, naming the refusal; one without `host`
fails every `url` (and `Service`) with Boat's 403
`api_key_action_forbidden`, "This API key cannot perform host" (seen on
Boat by #289's author, Dec 9, 2026). With fences on (the default), it
also needs `network.write`, which sets a policy; reading one needs only
sandbox read. `account.read` is optional: with it, `Check` also asks Boat
whether the account may start a sandbox now, and whether its plan has
network controls; without it, a plan that refuses starts fails at the
first create, and one without network controls at the first fenced
create. Checked on Boat on Dec 9, 2026.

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

A VM's service listens on the guest's loopback, at port 7302, and its URL
is Boat's hosted port (`POST .../host`, relayed to the loopback), at
`https://<sandbox>-7302.on.boat.dev?_token=<token>`. That URL is a secret:
the token in it is the port's, the same for every caller and every call,
with no expiry, and Boat revokes none alone. It ends with the sandbox, so a
destroy or a commit retires it. `disco-vm url --credential` prints `(in the
URL)` and `never` for it. The owner accepted such a token on Dec 9, 2026
(#290), in place of a credential minted per caller. Boat hosts a port of a
running sandbox alone, so `url` of a stopped VM is refused as not running.
The URL is a link: Boat's edge answers it with a redirect that drops the
token and sets a cookie, so a client keeps cookies, as a browser does.

## Egress fences

Egress fences are Boat's network policy, and are on by default (config
`networkControls`, `BOAT_NETWORK_CONTROLS`): turning them off is a choice
a pool makes, not the default. An empty fence is `deny`, and a list is
`allow` with up to 100 domains, wildcards (`*.example.com` also covers
`example.com`), or public addresses and ranges. Boat refuses a private
address. The key needs `network.write`, and the account Boat's $500/month
plan or higher: below it a policy that limits anything is refused with
403 `plan_required`, and `Check` fails, saying so (with `account.read`). On
such a plan set `networkControls` to `false`; the driver then holds no
fence and sends no policy. A VM that never had a fence commits and copies
on any plan either way: no policy is written where none is needed.

A pool moving to a cheaper plan: Boat keeps enforcing the fences set
before, and the driver still reports them with `networkControls` off, but
can no longer change or lift them, and refuses a copy of a fenced
committed VM, since the copy would keep the fence. `SetEgress` always
sets a fence, so the driver lifts none: remove or recreate the fenced VMs
and committed VMs before turning the option off, or keep it on.

What the policy does, as seen on Boat on Dec 9, 2026:

- A change is enforced in about a second, and holds across a stop and a
  start. A create, a start and `SetEgress` on a running VM return once it
  is enforced.
- Under `deny` nothing resolves and nothing connects, raw TCP included.
  Plain HTTP gets Boat's own empty 403.
- Under `allow`, a domain entry is matched by TLS SNI (port 443) or HTTP
  `Host` (port 80), and Boat connects to that name itself, whatever
  address the guest dialed. An allowed name pointed at another address
  over plain HTTP reached the real host. Over TLS, a connection to 8.8.8.8
  with SNI `example.com` got `example.com`'s own certificate and page, the
  same bytes as a direct request, and asking it for `Host: dns.google` got
  `example.com`'s server's 403; the same request unfenced got Google's
  `dns.google` certificate. So naming an allowed host doesn't reach
  another address. (The unverified certificate seen earlier is the guest's
  CA store: it shows the same unfenced.)
- An allow list of addresses alone leaves DNS open, so the driver doesn't
  hold `close-dns`.
- To fence a VM to another VM (a pool's host), allow the other sandbox's
  `ip`, which is IPv6. Its IPv4 takes no connection in. Boat's guest runs
  `ufw`, which drops connections in until a port is allowed.
- The driver's policy never names the inbound side, which stays open:
  Boat's `inbound: boat-only` stops SSH, which is how the driver reaches
  the guest. The service needs no inbound rule of its own: it listens on
  the guest's loopback and is reached through Boat's hosted port.
- A fork keeps its source's policy unless it is sent one. A commit writes
  no policy, so the committed VM keeps the VM's fence: a commit cut short
  that leaves the fork the VM leaves it fenced. A VM made from a committed
  VM is sent its own spec's fence, or, where it has none and the
  committed VM holds a policy of its own (a fence, or an open one set on
  Boat), `environment`: its environment's policy, which is open unless the
  account limits it.
- Only Boat's `enforced` counts for a policy that limits anything, and
  its `none` for an open one; any other status, or a mode the driver
  doesn't know, is refused. A VM with no fence follows its environment's
  policy, if the account sets one, and reads unfenced, as does a VM whose
  own policy is open (set on Boat to lift the environment's). A source
  other than Boat's `environment` or `default` counts as the VM's own.
  The policy Boat
  reports is compared with the one asked (entries in canonical form), and
  a create or a `SetEgress` that gets another fails; the create removes
  its sandbox.
- Listing VMs reads each one's policy (`GET .../network`); a VM deleted
  between the listing and that read is left out.

These facts are from Boat's documents and from Boat itself, read and seen on
2026-12-08 and 2026-12-09.

**What ran against Boat** (a $500 plan, fences on by default). On Dec 14,
2026, at "test(boat): fail a fence's first answer past it, and make the
docs say what the code does". That was before this PR moved onto #368,
whose copies go as tar over the driver's own exec; copies went through the
core then, and have not run on Boat since:

- `TestConformance` passed every fence subtest. It failed two others,
  `credentialed-url` and `start-attach-and-stop`, both because the key
  lacks the `host` action. Its fenced copies are fenced by their spec,
  from unfenced committed VMs.
- `TestFencesOnBoat` passed: fenced creates and `SetEgress` in place, a
  host newly kept out refused; a fenced VM's
  commit, whose fork read back the fence as the VM's own (`sandbox`); a
  copy of it asked no fence, which read open (`default`) and reached a host
  the fence had kept out; a copy of it asked another fence, which held that
  one; and an unfenced VM's commit and copy, both open (`default`), so
  copying an unfenced VM needs no `network.write`.
  Each command in that run attached afresh, and a new handle's first
  command waits for the fence to be enforced, so the run could not tell a
  `SetEgress` that returned before its fence was enforced. The test now
  keeps one handle for each VM and checks the policy reads `enforced` as
  `SetEgress` returns. That version has not run on Boat: the key expired
  (Dec 17, 2026).

**Not run against Boat:** an account whose environment
sets a policy, a VM whose own policy is open, and a fork that loses its
fence (the commit's check of it); the account had none of these. Nor were
two commits of a VM at once, a `SetEgress` during a commit, a command from a
handle held over a restart, or a plan without network controls. Only the
fake checks them.

## Not done

- **An ingress URL asked off.** A VM's one URL is both its ingress and its
  pool URL, since sandboxes have no path to each other, so both are given
  always.
- **Install, pause.** Refused (`ErrUnsupported`): a fresh VM is Boat's Ubuntu, with nothing to install, and Boat has no pause.
