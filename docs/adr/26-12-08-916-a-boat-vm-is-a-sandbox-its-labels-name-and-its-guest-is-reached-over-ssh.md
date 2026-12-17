# 26-12-08-916 — A Boat VM is a sandbox its labels name, and its guest is reached over SSH

- **Status**: Accepted
- **Date**: 2026-12-08
- Accepted by the owner on #290, 2026-12-09, with Boat's shared,
  unrevocable port token for URLs (§8)
- **Supersedes in part**, for Boat alone (each shipped, so superseded, not
  amended):
  - [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
    §4's new credential per `Service` call, its finite life, and its
    revocation by a destroy, upgrade or commit beyond the sandbox's own
    deletion;
  - [26-12-08-286](26-12-08-286-revoke-listener-credentials-by-handle.md)'s
    credential revocable alone by its handle;
  - [26-12-04-945](26-12-04-945-a-credential-with-no-header-is-a-token-in-the-url-itself.md)
    §3, which holds 311 §4 unchanged for a token in the URL, and §4's
    refusal of a wrong token, which Boat's edge answers 404.

## Context

Boat (`https://boat.dev/api/v1`, OpenAPI at
`https://docs.boat.dev/openapi/boat-v1.yaml`, read Dec 8, 2026) runs
persistent Ubuntu VMs, each a "sandbox" with an ID (`bx_` and eight
characters), labels, a size (`small`, `default`, `large`, `xlarge`), and a
state (`provisioning` to `ready`, `archiving` to `archived` on a stop). It
keeps a stopped sandbox's disk; a resume within about 10 minutes of a stop
may find its processes still alive, after that it boots. There is no pause.
A sandbox auto-stops after `ttlSeconds` (default 3600, `null` for never).

Boat has no image field: a sandbox is made from Boat's Ubuntu (through an
"environment", which carries settings, not an image) or `from` a saved
snapshot. It forks a sandbox (`POST /sandboxes/{id}/fork`) from its newest
snapshot.

Its commands API (`POST /sandboxes/{id}/commands`) takes stdin as one string
of at most 5 MB, sent with the command, and runs at most 600 s unless
detached; a detached command takes no stdin at all. `machine.Process`
streams stdin (`Write`, `CloseStdin`). Boat also installs an SSH key on a
running sandbox (`POST /sandboxes/{id}/sshkey`), returning the host key to
pin and the address to reach it at (`machineIp` port 22, or `sshEndpoint`
when the machine has no public IPv4).

Boat's public port URLs (`POST /sandboxes/{id}/host`) are gated by an
access token in the URL's `_token` query parameter, or the `_port_auth`
cookie Boat sets; a bearer header was refused (Dec 8, 2026). Hosting a
port is idempotent: every call for a sandbox and port answers the same URL
and token, to every caller. The token has no expiry Boat documents, and
nothing revokes it by itself: there is no route to unhost a port or rotate
its token, and revoking an API key leaves hosted port tokens as they are.
With `localhost: true` Boat relays the URL to a service that listens on
the guest's loopback alone. The URL's host is the sandbox's own subdomain,
so a fork's URL is not its source's.

discobox's credential rules ask more of a driver's URLs: a new credential
per `Service` call, with a finite life, revoked at a destroy, upgrade or
commit (26-11-17-311 §4, held for a token in the URL by 26-12-04-945 §3),
and revocable alone by its handle (26-12-08-286). Boat's token meets none
of them but the last's fallback, `ErrUnsupported`, which daytona already
takes. On Dec 9, 2026 the owner accepted the shared, unrevocable token for
Boat, so URLs and `internal/e2e` work on Boat now, superseding those rules
for Boat (#290); and accepted 26-12-04-945 (#270), so the token goes in
the URL, with no `Cookie` header in its place.

## Decision

1. **A VM is a sandbox labeled for it**, `ai.discobox.vm.pool` and
   `ai.discobox.vm.instance`, a fresh one named `dvm-<pool>--<name>` (a
   fork takes no name, so Boat names it) for a reader of
   the dashboard, and listed by label (`GET /sandboxes?label=`), as on
   archil. Every create and fork sends `noEnv: true`, so a
   guest holds none of the account's secrets and can't act on the account
   or other sandboxes; a fork also sends `keepFiles: true`, so the
   credential files a guest wrote are carried, not removed. Its `ttlSeconds` is `null`: discobox decides when a
   VM stops. A free trial refuses that (400 `trial_auto_stop_required`,
   seen Dec 8, 2026), so there the driver asks again with two hours, the
   most a trial takes, and a VM stops on its own two hours after each
   start.
2. **The guest is reached over SSH.** At a machine's first operation the
   driver installs its own key (a per-driver Ed25519 key, derived from
   nothing a user gives) with `POST .../sshkey`, pins the host key that
   call returns, and runs `Exec` as an SSH session, `CopyTo` and
   `CopyFrom` as `tar` over such sessions (`internal/execcopy`, ADR
   26-12-16-612), and `Shutdown` as a `sync` and Boat's stop, each
   session on a connection of its own that closes when it ends. The host key
   changes on every resume and fork, so it is never cached across a start.
   A process is killed as root by its session's ID, as `sudo` forwards no
   `SIGKILL`.
3. **Boat's own systemd is the guest's.** Boat boots a full Ubuntu with
   systemd as PID 1, so the driver runs nothing to supervise the guest, as
   archil must.
4. **Stop is `POST .../stop`, Start is `POST .../resume`,** and both wait on
   the sandbox's state, never a sleep, per the Start contract in
   `pkg/machine/machine.go`. `Capabilities.Pause` is false.
5. **Commit forks the stopped sandbox and deletes it**, so
   the committed VM has an identity of its own and a VM made from it is a
   fork that stands alone. Boat starts a fork, so Commit stops it before it
   deletes the old sandbox. A fork kept its source's files once the source
   was deleted (Dec 8, 2026).
6. **A fresh VM is Boat's Ubuntu**, at the Boat size that is exactly the
   size asked (small 2 vCPUs and 4 GiB, default 4 and 8, large 8 and 16,
   xlarge 16 and 32), vCPUs or memory alone naming the one size that has
   it, or Boat's default where none is asked. Any other size
   is refused, not rounded up, since the driver declares that it holds a VM
   to its size (`Definition.Sizes`). `Install` is not offered at first.
7. **Egress fences are Boat's network policy, on by default.** An empty
   fence is `mode: deny` and any other `mode: allow` with its entries
   (`PUT .../network`, and `network` on a create or fork). It needs a key
   with `network.write` and Boat's $500/month plan or higher: below it,
   Boat refused a fence with 403 `plan_required` (seen Dec 9, 2026), and
   its spec puts the plan on a policy that limits anything, not on an open
   one. The
   config option `networkControls` turns it off, for such a plan, and is
   on when absent: the owner asked that a pool opt out of the control
   rather than opt in to it (Slack, Dec 9, 2026). With it on, `Check`
   fails on a plan Boat reports without network controls, naming the
   option. That needs a key with `account.read`, which the plan is read
   with: a key without it passes `Check`, and its first fenced create
   fails instead. A create waits until Boat's host enforces the policy, and so
   does a start, since a stopped sandbox's change is applied as it
   starts. A fork without a policy keeps its source's, so a commit writes
   none and the committed VM keeps the VM's fence, which a commit cut
   short then leaves on the VM; a VM made from a committed VM is sent its
   own spec's policy, or its environment's where the committed VM holds
   one. No policy is written where none is needed, so VMs that never had
   a fence work on any plan. Only Boat's `enforced` counts for a policy
   that limits anything, and its `none` for an open one, and a policy
   read back other than the one asked fails the call. The driver holds `none` and `allow`, not
   `close-dns`: under an allow list of addresses alone, the guest resolves
   any name. It never names the inbound side, since `inbound: boat-only`
   stops the SSH the driver reaches the guest over. Checked on Boat on Dec
   9, 2026: deny reached nothing, raw TCP included; allow reached its
   entries alone; a domain entry is matched by SNI or `Host` and Boat
   connects to that name, so a guest that names an allowed host while
   dialing another address reaches the allowed host (its certificate and
   page), not the address; a change was enforced in about a second and
   held across a stop and a start; and a sandbox fenced to another's
   address (Boat's `ip`, IPv6, as its IPv4 takes no connection in)
   reached it and nothing else.
8. **A VM's service is at its port's hosted URL, and the credential is
   Boat's port token, shared.** `Service` hosts port 7302 with `localhost:
   true` and gives its URL as the ingress URL and the pool URL both, since
   sandboxes have no path to each other; the service listens on the
   guest's loopback (`Listen`), so nothing on the sandbox's public address
   reaches it, and the token is the only way in. The credential is the
   token in the URL (26-12-04-945: no header), and the driver reports it
   shared, a new `URLCapabilities.Shared`: every `Service` call gives the
   same token, with no `Credential.ID` (`RevokeCredential` is
   `ErrUnsupported`) and no expiry (`Credential.Expires` is zero, which
   `disco-vm url --credential` prints as `never`). Only the sandbox's
   deletion retires it, at a destroy and at a commit. A fork's URL has a
   host and a token of its own (seen on Boat, Dec 10, 2026), which the
   acceptance rests on, since a token carried to a fork would open every
   copy of a committed VM to whoever held the original's URL. Boat hosts a
   port of a running sandbox alone (`400 machine_not_running`), so
   `Service` of a stopped VM is `ErrNotRunning`; whether a VM's URL and
   token are the same after a stop and start is not yet seen on Boat. `machinetest` checks
   that shape for a driver that reports `Shared`, in place of a new, finite
   credential per call: the same token at each call, every refusal, the
   old URL refused after a commit, and a token of its own on the committed
   VM and on a copy of it. Boat's edge refuses a wrong or missing token
   `404`, not the 401 or 403 of 26-12-04-945 §4, and answers the token
   with a `302` that drops it and sets a `_port_auth` cookie, which is
   what lets a request through. So the suite takes a driver's own refusal
   status (`Config.URLRefusalStatus`, 404 for Boat), which the URL with its
   token must then not answer, and its GETs keep their redirects' cookies,
   as a browser does, each GET its own.

## Alternatives rejected

- **The commands API for Exec.** It can't stream stdin, caps a command at
  600 s unless detached, and a detached command takes no stdin. SSH has
  none of those limits and also carries `tar` for copies.
- **Boat's Python or TypeScript SDK, or a client generated from the
  OpenAPI.** There is no Go SDK; a generated client is large for the
  nine calls the driver makes, which a hand-written `api.go` keeps
  readable, as archil's does.
- **Running systemd in a namespace of its own**, as archil does.
  Boat's guest already boots systemd.
- **Webhooks for state.** They need Boat's $250 plan and a reachable
  endpoint; polling `GET /sandboxes/{id}` works on every plan.
- **No URLs until Boat mints a token per caller.** Rejected by the owner
  (#290, Dec 9, 2026): URLs and `internal/e2e` on Boat are worth the shared
  token, documented.
- **The token in a `Cookie` header (`_port_auth=<token>`)**, so the
  credential has a header and needs no 26-12-04-945. The token is the same
  secret either way; the cookie is Boat's browser mechanism, and the owner
  accepted 26-12-04-945 for a token in the URL. Nor would it work: the
  cookie Boat sets is not the token (seen Dec 10, 2026), and a cookie of
  the token is refused 404.
- **404 as a refusal of every token in a URL**, in place of a driver's
  own `URLRefusalStatus`. A guest's service may answer 404 too, so for a
  driver whose edge never does, the suite could no longer tell a wrong
  token let through from one refused.
- **An expiry the driver makes up** (a day, say) to meet `Expires`'s
  finite life, with `Service` handing out the same token again. The token
  would go on opening connections after it, so `Expires` would be false;
  a zero `Expires` says what Boat does.
- **The service on every address of the guest's**, as daytona's. A
  sandbox has a public address, so the port would be open there with no
  token; Boat's loopback relay keeps it off.
- **Fences off by default**, for a pool to opt in to. A pool that didn't
  know of the option would run unfenced and not be told; on by default, a
  plan without network controls fails `Check`, which names it.
- **A commit's fork reset to open**, so that a copy starts from no policy.
  A commit cut short after the old sandbox went left the VM unfenced (PR
  #304 review). A copy is sent the policy it needs.

## Consequences

- Checked on Boat (Dec 10, 2026, by hand with the CLI and `curl`, as
  SSH to a sandbox was not reachable from where it ran): `url` of a
  created, stopped VM refused; once running, the same URL and token at
  each call, the pool URL the ingress URL; the wrong token, the token
  removed and the token as a bearer header answered 404; the token
  answered 302 with a cookie, and the cookie alone let the request
  through (502, no service listening); a stopped sandbox's URL answered
  302 then 502 and left it stopped; after a commit the old URL answered
  302 then 404, and the committed VM and a copy of it each had a host and
  a token of their own, the old token answering 404 on both.

- Checked on Boat (Dec 8, 2026): Ubuntu 24.04 with systemd as PID 1 and
  `running`; the SSH user `user` has passwordless `sudo`; a small sandbox
  reports 2 vCPUs and 4 GB; SSH answers at `sshEndpoint` as soon as the
  sandbox reads `idle`; the host key changes at a fork; a stop took 13 s;
  a deletion operation read `blocked` once, then `completed`.

- The driver needs the SSH host reachable from where it runs. A sandbox
  whose inbound is `boat-only` stops SSH, so the driver never sets it, and
  egress fencing touches only the outbound policy.
- A sandbox is in Germany, Finland or France (vendor claim, Dec 8, 2026);
  there is no region field.
- A Boat VM's URL is a long-lived secret every holder shares: anyone who
  has it reaches the service until the VM is destroyed or committed, and
  it can't be taken back from one holder alone. A holder keeps it out of
  logs, as any URL with its token. discobox must hold a credential with no
  header (26-12-04-945) and one with no expiry before it serves a boat
  pool's URLs.
- Plan limits apply: a trial runs two sandboxes at once and 5 starts a
  minute; a create, a resume and a fork each count as a start. A start past
  the running cap is `ErrCapacity`. The cap is not
  `Capabilities.MaxRunning`: a create on Boat runs its sandbox, so a create
  needs a free slot too, and the cap is the account's, shared by every
  pool.

## Deferred

- **A credential per caller**, revocable alone: revisit if Boat mints
  port tokens per caller, or lets one be rotated or revoked, and then
  drop `Shared` for Boat.

- `Install` (a base made by a setup script and a saved snapshot): when a
  caller needs a base other than Boat's Ubuntu.
