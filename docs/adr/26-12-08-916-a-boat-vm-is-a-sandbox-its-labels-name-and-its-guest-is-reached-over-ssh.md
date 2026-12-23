# 26-12-08-916 — A Boat VM is a sandbox its labels name, and its guest is reached over SSH

- **Status**: Proposed (would supersede in part, for Boat, since each has
  shipped: 26-11-17-311 §3's credential minted per `Service` call, §4's
  finite life and revocation at a commit, and §5's URL reached with its
  credential alone; 26-12-04-945 §1's request that carries nothing more,
  §3, and §4's URL as given answered and refused after a commit; and
  26-12-08-286's reading of `ErrUnsupported` as a credential that only
  expires)
- **Date**: 2026-12-08
- **Would supersede in part**, for Boat alone (each shipped, so superseded,
  not amended):
  - [26-11-17-311](26-11-17-311-a-driver-can-fence-a-machine-at-its-providers-edge-and-its-urls-answer-only-a-credential-it-mints-for-its-caller.md)
    §3's new credential minted at each `Service` call; §4's finite life
    and its revocation at a commit, and at a destroy beyond the sandbox's
    own deletion; and §5's URL that reaches the service with
    `Service.Credential` alone;
  - [26-12-04-945](26-12-04-945-a-credential-with-no-header-is-a-token-in-the-url-itself.md)
    §1's request that carries nothing more than the URL, since Boat's edge
    lets a request through only with the cookie its redirect sets; §3,
    which holds 311 §4 unchanged for a token in the URL; and §4's URL as
    given that is answered, and old URL refused after a commit;
  - [26-12-08-286](26-12-08-286-revoke-listener-credentials-by-handle.md)'s
    reading of `ErrUnsupported` from `RevokeCredential` as "this
    credential only expires", since Boat's never does.
- **Builds on** [26-12-10-803](26-12-10-803-daytonas-service-urls-are-signed-preview-urls-that-last-an-hour.md)
  §5, whose `URLRefusalStatus` takes Boat's 404 refusal as it takes
  Daytona's.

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
per `Service` call, with a finite life, revoked at a destroy or commit
(26-11-17-311 §§3–4, held for a token in the URL by 26-12-04-945 §3), and
a URL that lets a request through with nothing more (26-12-04-945 §1).
Boat's token meets none of them. On Dec 9, 2026 the owner accepted the
shared, unrevocable token for Boat, so URLs and `internal/e2e` work on
Boat now, superseding those rules for Boat (#290); and accepted
26-12-04-945 (#270), so the token goes in the URL, with no `Cookie` header
in its place. On Dec 10, 2026 Boat's edge was seen to answer the token
with a `302` that sets a cookie, and to let a request through only with
that cookie; the owner had not seen that when accepting.

Boat's network controls (a sandbox's outbound policy) need its $500/month
plan: on the $20 plan a policy is refused 403 `plan_required` (perk
`networkControls`). On that plan, with a key holding `network.write`,
fences built on them passed on Boat, in a version of the driver not
carried here. In that run one VM reached another at its IPv6 address
(`ip`); its IPv4 took no incoming connection. #289's author reported all
three (Dec 9, 2026).

## Decision

1. **A VM is a sandbox labeled for it**, `ai.discobox.vm.pool` and
   `ai.discobox.vm.instance`, a fresh one named `dvm-<pool>--<name>` (a
   fork takes no name, so Boat names it) for a reader of
   the dashboard, and listed by label (`GET /sandboxes?label=`), as on
   archil (26-11-24-905): of two sandboxes labeled for one VM, the oldest
   is the VM, and a create that finds an older one gives way. Every create
   and fork sends `noEnv: true`, so a guest holds none of the account's
   secrets and can't act on the account or other sandboxes; a fork also
   sends `keepFiles: true`, so the credential files a guest wrote are
   carried, not removed. Its `ttlSeconds` is `null`: discobox decides when
   a VM stops. A free trial refuses that (400 `trial_auto_stop_required`,
   seen Dec 8, 2026), so there the driver asks again with two hours, the
   most a trial takes, and a VM stops on its own two hours after each
   start.
2. **The guest is reached over SSH.** At a machine's first operation the
   driver installs its own key with `POST .../sshkey`: an Ed25519 key it
   makes in memory each time it is created, derived from nothing a user
   gives and never written anywhere. It pins the host key that
   call returns, and runs `Exec` as an SSH session, `CopyTo` and
   `CopyFrom` as `tar` over such sessions (`internal/execcopy`, ADR
   26-12-16-612), and `Shutdown` as a `sync` and Boat's stop, each
   session on a connection of its own that closes when it ends. The host key
   changes on every resume and fork, so it is never cached across a start.
   A process is killed as root by its session's ID, as `sudo` forwards no
   `SIGKILL`. Boat adds each key installed to the guest's authorized keys,
   and the driver removes none, so they build up, one for each driver
   process that reached the VM (each CLI command is one), and a copy
   carries its source's. That
   cost is accepted: a key's private half lived only in the memory of the
   process that made it, so an old key opens nothing once that process
   ends, and removing one would mean editing the guest's authorized keys
   while another process may be using its own.
3. **Boat's own systemd is the guest's.** Boat boots a full Ubuntu with
   systemd as PID 1, so the driver runs nothing to supervise the guest, as
   archil must.
4. **Stop is `POST .../stop`, Start is `POST .../resume`,** and both wait on
   the sandbox's state, never a sleep, per the Start contract in
   `pkg/machine/machine.go`. `Capabilities.Pause` is false.
5. **The committed VM is the stopped sandbox itself**, as on archil:
   Commit waits out a stop under way, refuses a VM that is not stopped,
   and changes nothing on Boat.
   Archil revokes its port tokens at a commit; Boat can't, so the URL and
   token handed out for the running VM stay, and reach only the stopped
   committed VM: Boat's edge answers them `302`, then `502`, and a request
   does not start a stopped sandbox (seen Dec 10, 2026). A caller never
   starts a committed VM again (`Commit`'s contract in
   `pkg/machine/machine.go`), so nothing it serves is reached. A VM made
   from a committed VM is a fork of its sandbox, labeled
   `ai.discobox.vm.from`, with a host and a token of its own (§8). The
   owner chose this over a fork at each commit (Dec 23, 2026; Alternatives).
6. **A fresh VM is Boat's Ubuntu**, at the Boat size that is exactly the
   size asked (small 2 vCPUs and 4 GiB, default 4 and 8, large 8 and 16,
   xlarge 16 and 32), vCPUs or memory alone naming the one size that has
   it, or Boat's default where none is asked. Any other size
   is refused, not rounded up, since the driver declares that it holds a VM
   to its size (`Definition.Sizes`). `Install` is not offered at first.
7. **No egress fence at first** (Deferred): Boat's network controls need
   its $500/month plan and a key with `network.write`, and the driver is
   for every plan.
8. **A VM's service is at its port's hosted URL, and the credential is
   Boat's port token, shared.** `Service` hosts port 7302 with `localhost:
   true`; the service listens on the guest's loopback (`Listen`), so nothing
   on the sandbox's addresses, another sandbox's included, reaches it, and
   Boat's hosted URL with its token is the only way in. So that URL is the
   pool URL, as there is no private address that reaches the service, and it
   is the ingress URL too. The pool URL is always given; the ingress URL is
   optional (`URLs{Ingress: optional, Pool: always}`), as on archil
   (26-11-17-311 §3) and daytona (26-12-10-803 §1): a VM asked for no
   ingress URL carries a label that says so, set from its own spec at a
   create and at a copy, as daytona's are, never carried from a copy's
   source, and its `Service` leaves `IngressURL` empty. That withholds the
   URL as an ingress URL; it closes nothing, since the pool URL is the same
   URL and answers from anywhere with its token. Were 26-12-17-180
   (Proposed) accepted, a driver that reports no `EgressTo` would give no
   pool URL, and Boat's would follow it. The credential is the token
   in the URL (26-12-04-945: no header), and the driver reports it shared, a
   new `URLCapabilities.Shared`: every `Service` call gives the same token,
   with no `Credential.ID` (`RevokeCredential` is `ErrUnsupported`, which a
   caller reads, for a driver that reports `Shared`, as "this credential
   ends only with its machine") and no expiry (`Credential.Expires` is zero,
   which `disco-vm url --credential` prints as `never`). Only the sandbox's
   deletion retires it, at a destroy; after a commit it reaches only the
   stopped committed VM (§5). A fork's URL has a host and a token of its own
   (seen on Boat, Dec 10, 2026). This ADR takes that as a condition of the
   acceptance, which the owner has not stated: a token carried to a fork
   would open every copy of a committed VM to whoever held the original's
   URL. Boat hosts a port of a running sandbox alone (`400
   machine_not_running`), so `Service` of a stopped VM is `ErrNotRunning`;
   whether a VM's URL and token are the same after a stop and start is not
   yet seen on Boat. `machinetest` checks that shape for a driver that
   reports `Shared`, in place of a new, finite credential per call: the same
   token at each call, every refusal, the old URL reaching no service after
   a commit and leaving the committed VM stopped, and a token of its own on
   a copy of the committed VM. Boat's edge refuses a wrong or missing token
   `404`, not the 401 or 403 of 26-12-04-945 §4, and answers the token with
   a `302` that drops it and sets a `_port_auth` cookie, which is what lets
   a request through. So the suite takes a driver's own refusal status
   (`Config.URLRefusalStatus`, 404 for Boat, as 26-12-10-803 §5 allows),
   which the URL with its token must then not answer, and its GETs keep
   their redirects' cookies, as a browser does, each GET its own.
9. **The URL is a link a client follows as a browser does**, superseding
   26-12-04-945 §1 for Boat: a request with the token earns a `302` to the
   same URL without it and a `_port_auth` cookie, and only a request that
   carries that cookie reaches the guest. A client gets the cookie first,
   with a `GET` of the URL whose redirect it follows, and sends every
   request after it with the cookie and without the token. A redirect does
   not carry a `POST`'s body (a browser and Go's client make it a bodiless
   `GET`), so a `POST` with the token alone is lost. The cookie lapses
   (seven days), so a request with it that is redirected again gets it
   again. A client tells Boat's redirect from one the guest's service sends
   by more than its status: its `Location` is the request's URL with
   `_token` removed, and it sets `_port_auth`; it follows that one alone.
   The driver says so in a new capability, `URLCapabilities.Cookie`, so a
   caller learns it from the driver, not from its name.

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
- **Commit forks the stopped sandbox and deletes the old one**, as the
  driver first did, so that deleting the sandbox retires the URL's token
  at a commit as at a destroy. It boots the guest once more (Boat starts a
  fork), which counts as a start and fails `ErrCapacity` with no running
  slot free. While it runs two sandboxes carry the VM's labels, and the
  VM's only disk can be lost: two commits of one VM at once can remove
  each other's forks, and a commit retried after one whose delete of the
  old sandbox lost its answer removes the fork as a leftover before Boat
  carries the delete out. Boat has no compare-and-set to close either.
  Rejected by the owner (Dec 23, 2026), who chose the stopped sandbox as
  the committed VM: a token that reaches only a stopped VM no caller
  starts costs less than a commit that can lose the disk.
- **No `Cookie` capability: every client follows redirects with a cookie
  jar**, for every driver. A guest's own service may redirect, and a
  client that followed those for every driver would change what it sees
  from drivers whose URLs need nothing more; the capability keeps that to
  the drivers that need it.
- **An expiry the driver makes up** (a day, say) to meet `Expires`'s
  finite life, with `Service` handing out the same token again. The token
  would go on opening connections after it, so `Expires` would be false;
  a zero `Expires` says what Boat does.
- **The service on every address of the guest's**, as daytona's. A
  sandbox has a public address, so the port would be open there with no
  token; Boat's loopback relay keeps it off.

## Consequences

- Checked on Boat (Dec 10, 2026, by hand with the CLI and `curl`, as
  SSH to a sandbox was not reachable from where it ran): `url` of a
  created, stopped VM refused; once running, the same URL and token at
  each call, the pool URL the ingress URL; the wrong token, the token
  removed and the token as a bearer header answered 404; the token
  answered 302 with a cookie, and the cookie alone let the request
  through (502, no service listening); a stopped sandbox's URL answered
  302 then 502 and left it stopped; a fork had a host and a token of its
  own, and its source's token answered 404 on it.

- Checked on Boat (Dec 8, 2026): Ubuntu 24.04 with systemd as PID 1 and
  `running`; the SSH user `user` has passwordless `sudo`; a small sandbox
  reports 2 vCPUs and 4 GB; SSH answers at `sshEndpoint` as soon as the
  sandbox reads `idle`; the host key changes at a fork; a stop took 13 s;
  a deletion operation read `blocked` once, then `completed`.

- After a commit, the URL handed out for the running VM still answers,
  `302` then `502`, rather than being refused. It would reach the guest
  again only if the committed VM were started, which no caller does.
- SSH keys build up in a guest with no bound: every driver process
  installs one, so every CLI command that reaches a VM adds one, and a
  copy carries its source's. Whether Boat caps them is not known.
- Another sandbox reaches a guest at its IPv6 address, and with no egress
  fence nothing stops it: any port a process in the guest opens on every
  address, not the loopback, is open to other sandboxes (seen between two
  of one account's). Whether another account's sandboxes or the internet
  reach it too is not known. The service's port is not open, being on the
  loopback (§8).
- The driver needs the SSH host reachable from where it runs. A sandbox
  whose inbound is `boat-only` stops SSH, so the driver never sets it, and
  egress fencing touches only the outbound policy.
- A sandbox is in Germany, Finland or France (vendor claim, Dec 8, 2026);
  there is no region field.
- A Boat VM's URL is a long-lived secret every holder shares: anyone who has
  it reaches the service until the VM is committed (it then reaches only the
  stopped VM) or destroyed, and it can't be taken back from one holder
  alone. A holder keeps it out of logs, as any URL with its token. discobox
  must hold a credential with no header (26-12-04-945) and one with no
  expiry, and follow the redirect and keep its cookie for a driver that
  reports `Cookie`, before it serves a boat pool's URLs; its pool edge and
  proxy follow no redirects today.
- Plan limits apply: a trial runs two sandboxes at once and 5 starts a
  minute; a create, a resume and a fork each count as a start. A start past
  the running cap is `ErrCapacity`. The cap is not
  `Capabilities.MaxRunning`: a create on Boat runs its sandbox, so a create
  needs a free slot too, and the cap is the account's, shared by every
  pool.

## Deferred

- **Egress fences**, as Boat's network policy (`PUT .../network`, modes
  `deny` and `allow` with up to 100 domains, wildcards, IPs or CIDRs).
  They need Boat's $500/month plan (403 `plan_required` on the $20 plan)
  and a key with `network.write` (the key the driver was first given was
  refused it, 403 `api_key_action_forbidden`, Dec 8, 2026). On that plan
  and with such a key fences passed on Boat, as #289's author reported
  (Dec 9, 2026), one VM fenced to another's IPv6 address reaching that
  address alone. That address does not reach a VM's service, which
  listens on the loopback (§8); its hosted URL, a public host, does.
  Revisit when a pool that uses Boat is on that plan with such a key, as a
  fence offered only there, off by default, and decide then what a fenced
  VM reaches, against the egress design accepted by then
  (26-12-17-180, Proposed, would have it reach one instance's service).
- **Removing old SSH keys**: revisit if Boat refuses a key past a cap, or
  a guest's keys grow enough to slow its SSH, by having a machine's first
  operation remove the driver's keys older than a bound.
- **A credential per caller**, revocable alone: revisit if Boat mints
  port tokens per caller, or lets one be rotated or revoked, and then
  drop `Shared` for Boat.

- `Install` (a base made by a setup script and a saved snapshot): when a
  caller needs a base other than Boat's Ubuntu.
