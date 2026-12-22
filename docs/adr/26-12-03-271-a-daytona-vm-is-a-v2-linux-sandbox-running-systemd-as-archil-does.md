# 26-12-03-271 — A daytona VM is a Daytona v2 Linux sandbox, a Firecracker VM, running systemd as archil's does

- **Status**: Accepted (§7, the header token, and the deferred signed preview URLs superseded by [26-12-10-803](26-12-10-803-daytonas-service-urls-are-signed-preview-urls-that-last-an-hour.md); §5's copies as tar over a process the driver runs superseded by [26-12-10-283](26-12-10-283-copy-is-a-capability-and-the-core-copies-over-exec-for-a-driver-without-it.md);
  §6, the none and allow fence, and §7's pool URL,
  superseded by
  [26-12-17-180](26-12-17-180-an-instances-egress-is-open-or-reaches-one-instance-and-allowlists-networks-and-forwards-leave-the-seam.md))
- **Date**: 2026-12-03
- Accepted with #288

## Context

Rewritten on 2026-12-05, before anything shipped against it, when the
driver moved to Daytona's v2 platform.

#262 asks for a driver for Daytona. Its first version (#263, Dec 3 and 4,
2026) was built on Daytona's v0 API (`app.daytona.io`, the OpenAPI document
at `https://www.daytona.io/docs/openapi.json`). There a Linux VM is a
sandbox of class `linux-vm`, which needs runners the organization had none
of ("No runners are configured in region 'us' for sandbox class
'linux-vm'"). Container sandboxes were chosen on Dec 4 (decided on Discord,
as #262 reports), with no systemd, and this ADR first recorded that.

On Dec 5 the owner's review of #263 found Daytona's v2 platform
(`https://api.daytona.com`, documented at `https://www.daytona.com/docs`),
on which every Linux sandbox is a Firecracker microVM: no class to choose,
no runner to find. The owner had tested it against the organization, and
asked for the driver to be rebuilt on it, taking archil's systemd route.

What follows was read from v2's API reference and seen on it on Dec 5, 2026,
with the organization's key and discobox's sandbox base:

- A sandbox is a VM: `Hypervisor detected: KVM`, its own kernel, no
  `/.dockerenv`. Its PID 1 is Daytona's agent, which runs nothing of the
  image's.
- `POST /images` pulls a registry image into the project; a sandbox is made
  from it by name or ID. A sandbox takes a size (`cpu`, `cores_max`,
  `memory_mib`, `memory_max_mib`).
- Only a persistent sandbox stops, starts, pauses, and forks. With no
  lifecycle policy a new one is deleted after 300 s, or paused; the plan
  caps the timeout at 86400 s.
- A fork of a stopped sandbox copies its disk (3 s) into a sandbox that
  stands on its own. `capture_image` needs a running sandbox; memory
  snapshots need `write:snapshots`, which the organization's keys can't get.
- The toolbox runs a process with stdin left open and closed for real, and
  streams stdout and stderr apart, as server-sent events, with an exit code.
  It takes a token minted for one sandbox.
- A sandbox's network policy (`block_all`, `allow_domains`, `allow_cidrs`)
  is enforced outside it. An allowed name resolves through Daytona's
  resolver; nothing else does.
- A port's private preview URL answers only a token, and a sandbox access
  token minted for the port works as one. Daytona revokes no token it signs.
- `GET /sandboxes/search` lists by labels, and lags a create by about 4 s
  and a delete by about 14 s. Names are not unique.

## Decision

1. **A daytona VM is a persistent v2 Linux sandbox** labeled with its
   region, pool, and name (`ai.discobox.vm.region`, `.pool`, `.instance`),
   named `dvm-<pool>--<name>`. Names are not unique, so the labels say which
   sandbox is the VM, as on archil (26-11-24-905): the oldest settled
   sandbox (made, or a published fork) of the latest commit generation, and
   a create that finds another gives way. A fork takes no labels, so one
   with none is the pool's by its name, to be listed and destroyed. Every sandbox gets a lifecycle policy:
   paused after 86400 s, no idle expiry; every Start and Attach restarts the
   countdown. A VM paused at that limit is Start's to resume, as a provider
   pause is (26-11-21-438).
2. **A fresh VM runs the driver's base, an OCI image** (`Config.Base`,
   `Format: OCIImage`), pulled once into the project under a name derived
   from its reference, or Daytona's default image. It is sized as asked,
   reserved and at most the same.
3. **systemd runs as archil's does** (26-11-20-447): archil's scripts,
   unchanged, systemd as PID 1 of namespaces of its own, every guest
   operation entering them. Daytona has no supervisor, so the driver starts
   systemd as the one live toolbox process of a fixed name at Create and
   every Start, and installs it with apt at Create where the base has none.
4. **A committed VM is a stopped sandbox**, nothing recording the commit
   (26-11-03-606). `Commit` forks it and deletes the sandbox, so the
   committed VM has a sandbox, and an identity, of its own; a VM created from
   it is a fork of its disk. Daytona has no compare-and-set, so the commit
   is kept on the fork, a format later releases must go on reading:
   `ai.discobox.vm.generation`, one past the sandbox forked, and
   `ai.discobox.vm.commit`, `candidate`, then `publishing` before the old
   sandbox is deleted, then `published`, or `yielded` or `abandoned` for a
   commit that gave up its fork. A commit has 10 minutes from its fork to
   its delete; a fork older than that against a later one is dead. Once the
   old sandbox may be gone, no commit or recovery removes a fork that has
   said `publishing`, since no label write is conditional, and a commit
   that has gone to remove another's fork never removes its own: an
   overlapping or failed commit can leave a stopped fork behind, which the
   VM's destroy removes.
5. **Guest operations are the toolbox's processes**, called with a token
   minted for the sandbox, never with the key: exec with real stdin and
   separate streams, and copies as tar over a process.
6. **The fence is Daytona's network policy**: none and allow. Close-dns is
   not held, since Daytona resolves an allowed name and connects to nothing
   by name for the guest.
7. **The service's URLs are the private preview URL of the service port**,
   answering only a sandbox access token minted for that port, for 24 h, new
   at each `Service` (26-11-17-311 §§3-4), as both the ingress URL (unless
   asked off) and the pool URL.
8. **A service credential only expires.** Daytona revokes no single token,
   so a credential carries no `ID` and `RevokeCredential` is
   `ErrUnsupported`, as 26-12-08-286 (Deferred) provides.
9. **No issued keys**: v2 makes a project key only for a signed-in person's
   session.

## Alternatives rejected

- **Containers on v0, as this ADR first decided.** v0 has no Linux VM for
  this organization, so no pause and no systemd; v2 has both, and is where
  Daytona's VMs are.
- **Commit as `capture_image`**, as the owner's review suggested. It needs
  a running sandbox, and a commit is of a stopped VM; a fork of the stopped
  sandbox copies the same disk in 3 s with the permissions the key has.
- **Commit as the stopped sandbox itself, as archil's**: Daytona revokes no
  token, so the committed VM would keep its old tokens; a fork gives it a
  new sandbox they don't name.
- **The image's own entrypoint running systemd.** It would start at every
  boot, but only for an image built for it; the driver's base is any OCI
  image, and discobox's isn't.
- **The key on toolbox calls.** It works, but the toolbox's host is per
  region and named by the API; a token for one sandbox goes there instead,
  so the key goes to Daytona's API alone.
- **The preview token from `preview-url` as the credential.** It is a 1 h
  access token for the sandbox; a token minted for the port alone, with no
  operation of the sandbox's, reaches less.
- **A signed preview URL** (its token in the hostname, expiring and
  revocable together): it needs `Credential` to describe a token in the URL,
  which 26-12-04-945 (#270) proposes. Revisit once that is decided.

## Consequences

- The driver is archil's in shape: `systemd.go` and the copy scripts are
  archil's, copied with notes of Daytona's.
- A VM runs at most 24 h between starts before Daytona pauses it.
- After a commit an old token gets 404 from Daytona (the sandbox it names is
  gone), not the 401 the conformance suite wants of a revoked credential.
  The suite takes a per-driver `GoneStatus` for it, which the daytona runs
  set to 404; every other driver keeps 401. Nothing reaches the guest
  either way.
- **A commit invalidates tokens by identity, not by revocation.** A service
  token names one sandbox, and a commit gives the VM a new one. Checked
  against Daytona on 2026-12-06 (`TestTokensAfterACommit`): the token from
  before a commit gets 401 at the committed VM's URL, started, and at the
  URL of a VM made from it, as does the committed VM's own token at that
  VM's; a fresh token of each gets 200; no token and a wrong one get 401 on
  a live URL. A token still lives until it expires (24 h), and still opens
  its own sandbox's URL while that sandbox exists: until a commit or a
  destroy, nothing ends it early (§8).
- Two commits of one VM at once each fork it, and both return the one
  published fork, the oldest where both delete the old sandbox.
- A commit whose process dies makes commits of that VM fail until its 10
  minutes have passed.
- Create, Commit, and Destroy wait out Daytona's listing lag, seconds each.

## Deferred

- **Volumes** (a data volume, and then `Upgrade`): v2's disk volumes mount
  at a path; revisit when a pool needs one. Daytona won't pause a sandbox
  with volumes attached.
- **Close-dns**: revisit if Daytona connects by name for the guest.
- **Memory snapshots and a running fork**: when the organization's keys can
  be given `write:snapshots`.
- **Signed preview URLs**: once 26-12-04-945 is decided.
- **Revoking one credential**: 26-12-08-286 says to revisit once Daytona
  lands. Daytona still revokes no header token; its signed preview URLs are
  revoked together, and wait on 26-12-04-945 as above.
