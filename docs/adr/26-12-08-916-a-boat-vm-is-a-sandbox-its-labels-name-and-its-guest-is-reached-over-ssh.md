# 26-12-08-916 — A Boat VM is a sandbox its labels name, and its guest is reached over SSH

- **Status**: Proposed
- **Date**: 2026-12-08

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
access token in the URL. Nothing revokes one token by itself.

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
   `CopyFrom` as `tar` in one, and `Shutdown` as a `sync` and Boat's stop,
   each on a connection of its own that closes when it ends. The host key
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
7. **Egress fences are Boat's network policy, behind a config option.**
   With `networkControls` on, an empty fence is `mode: deny` and any other
   `mode: allow` with its entries (`PUT .../network`, and `network` on a
   create or fork). It needs a key with `network.write` and Boat's
   $500/month plan or higher: below it, every policy is refused with 403
   `plan_required` (Dec 9, 2026). So it is off by default, and off, the
   driver holds no fence and sends no policy, as the owner asked (Slack,
   Dec 9, 2026): a pool turns it on or off. A create waits until Boat's
   host enforces the policy, and so does a start, since a stopped
   sandbox's change is applied as it starts. A fork without a policy
   keeps its source's, so a commit's fork runs with the VM's fence and is
   set to its environment's (open) once stopped, and a VM made from a
   committed VM is sent its own spec's policy, or its environment's. The
   driver holds `none` and `allow`, not `close-dns`: under an allow list of
   addresses alone, the guest resolves any name. Checked on Boat on Dec 9,
   2026: deny reached nothing, raw TCP included; allow reached its entries
   alone; a change was enforced in about a second and held across a stop
   and a start; and a sandbox fenced to another's address (Boat's `ip`,
   IPv6, as its IPv4 takes no connection in) reached it and nothing else.
8. **No URLs at first** (Deferred).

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

## Consequences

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
- Plan limits apply: a trial runs two sandboxes at once and 5 starts a
  minute; a create, a resume and a fork each count as a start. A start past
  the running cap is `ErrCapacity`. The cap is not
  `Capabilities.MaxRunning`: a create on Boat runs its sandbox, so a create
  needs a free slot too, and the cap is the account's, shared by every
  pool.

## Deferred

- **URLs.** Boat's port URL (`POST .../host`) answers a token in its query
  or the `_port_auth` cookie it sets, and nothing else (a bearer header was
  refused, Dec 8, 2026). The token is the port's, one for every caller:
  Boat mints none per caller and revokes none alone, so it meets neither
  `Service`'s new credential per call nor `RevokeCredential` on main.
  Revisit when the owner decides whether an unrevocable per-port token is
  acceptable, or Boat offers per-caller tokens.

- `Install` (a base made by a setup script and a saved snapshot): when a
  caller needs a base other than Boat's Ubuntu.
