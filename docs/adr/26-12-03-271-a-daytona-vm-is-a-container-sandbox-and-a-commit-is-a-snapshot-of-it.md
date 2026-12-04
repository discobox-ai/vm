# 26-12-03-271 — A daytona VM is a sandbox of a linux-vm snapshot, and a commit is a snapshot of it

- **Status**: Proposed
- **Date**: 2026-12-03

## Context

#262 asks for a driver for Daytona (https://daytona.io). Draft #263 is a
first version: a VM is the sandbox its labels name, made fresh from the
driver's base, reached through Daytona's toolbox, with commit, pause, URLs,
the egress fence and issued keys left off. It passes `machinetest` against
a fake API (`TestConformanceFakeAPI`), and has not run against Daytona.
The owner ruled on Dec 3, 2026 for Daytona's VM sandboxes, not its
containers (§1), and confirmed it on Dec 4, 2026: microVMs only, unless a
customer pays for containers.

The triage on #262 asks for a design before the driver goes further. What
follows is read from Daytona's two OpenAPI documents (the control plane,
`https://www.daytona.io/docs/openapi.json`, and the toolbox,
`https://www.daytona.io/docs/toolbox-openapi.json`) on 2026-12-03, and none
of it is yet seen on Daytona itself:

- **A sandbox has a class**, `linux-vm`, `container` (Daytona's default) or
  `windows` (`Sandbox.sandboxClass`). The class is the snapshot's
  (`CreateSnapshot.sandboxClass`: "determines which runners can host
  sandboxes created from this snapshot"). `CreateSandbox` has no class of
  its own: the snapshot a sandbox is made from decides it.
- **Only a linux-vm sandbox pauses** (`POST .../pause`), keeps its memory in
  a snapshot (`includeMemory`: "VM sandboxes only"), and exposes `/dev/kvm`
  (`CreateSandbox.kvm`: "linux-vm snapshots only").
- **Any sandbox can be snapshotted while stopped** (`POST
  /api/sandbox/{id}/snapshot`, `includeMemory: false`), and a snapshot is a
  base a sandbox is made from. A sandbox can also be forked (`POST
  .../fork`); Daytona's guides give fork for VM sandboxes only.
- **A preview URL** (`GET .../ports/{port}/preview-url`) answers a token in
  `x-daytona-preview-token` that is one per sandbox and never expires. A
  **signed preview URL** (`.../signed-preview-url?expiresInSeconds=`) is
  minted per call, expires, and can be expired early (`.../{token}/expire`),
  but its secret is in its hostname: `https://{port}-{token}.{proxyDomain}`.
- **An API key can be made with an expiry and a list of permissions**
  (`POST /api/api-keys`: `expiresAt`, `permissions`). A key without
  `manage:api_keys` can't make keys. Permissions are the organization's:
  no key is fenced to some sandboxes.
- **The egress fence** is `networkBlockAll`, `networkAllowList` (CIDRs) or
  `domainAllowList`, one at a time. Daytona's guides say per-sandbox rules
  need its Tier 3 or 4, and that its "essential services" stay reachable.

The engine and discobox expect a Linux guest to run systemd (26-11-20-447
settled it for archil, whose guests did not).

## Decision

1. **A daytona VM is a sandbox of a `linux-vm` snapshot.** The driver's base
   (`Config.Base`) names one. `Create` reads the sandbox it made, and a
   sandbox of another class is deleted and refused with `ErrUnsupported`,
   naming the class. With no base, the driver refuses a fresh VM rather
   than take Daytona's default snapshot, which is a container. A VM boots
   its snapshot's init; a base for discobox runs systemd, as archil's must
   (26-11-20-447), and the driver starts nothing in the guest.
2. **A commit is a snapshot of the stopped sandbox** (`includeMemory:
   false`), named `dvm-<pool>--<name>`, which is the committed VM: listed,
   found by its name, and the base a VM created from it (`InstanceSpec.From`)
   is made from. `Capabilities.Commit` is reported once the conformance
   suite passes it against Daytona. A snapshot is removed while VMs made
   from it run, or refused with `ErrInUse`, whichever Daytona does.
3. **Pause is reported** (26-11-21-438): `Machine.Pause` is `POST
   .../pause`, and `Start` resumes. It follows from §1. A VM pauses only
   when asked: every sandbox is made with `autoPauseInterval: 0` and
   `autoStopInterval: 0`, since Daytona pauses an idle linux-vm sandbox
   after 60 minutes when neither is given.
4. **The driver gives no URLs** (`URLs` never in both scopes), and makes
   every sandbox with `public: false`. The plain preview token can't meet
   26-11-17-311 §4: it never expires and is shared by every holder. The
   signed preview URL meets §4, but its secret is the URL, not a
   `Credential` beside it, which §3 does not describe (see Deferred).
5. **The driver issues keys** (26-10-24-562): a key named
   `dvm-<pool>--<name>`, expiring at the request's TTL, with the
   permissions a VM's caller needs (`write:sandboxes`, `delete:sandboxes`,
   `write:snapshots`, `delete:snapshots`) and never `manage:api_keys`.
   `Capabilities.Keys` reports scope `org`, as boxd's member keys do: an
   issued key reaches every sandbox of the organization. Where the engine's
   key may not make keys, `IssueKey` is `ErrCannotIssue`.
6. **The region does not scope a pool.** Daytona's API and its sandbox
   names are the organization's; `region` (Daytona's `target`) is where a
   new sandbox is made, and a pool lists its VMs in every region.
7. **A command's stdin is staged.** What a caller writes is uploaded to a
   guest file as it is written, and the command starts once stdin is closed,
   reading it. The toolbox's input call takes text and gives no end of
   input. Output streams while the command runs, over a WebSocket
   (`.../logs?follow=true`) whose framing the documents don't give: it is
   read from the toolbox's last public source (v0.190.0), and not yet seen
   on Daytona. The command's logs make the output whole at its end, and
   only where it is text, since they are JSON strings. The stream marks
   stdout and stderr in-band (`01 01 01`, `02 02 02`), so exec's output is
   for text; files go through `CopyFrom` and `CopyTo`, which carry any
   bytes.

## Alternatives rejected

- **Container sandboxes (Daytona's default).** They are cheaper and start
  faster, but they can't pause or keep memory, and a container's PID 1 is
  not systemd: the driver would need archil's supervisor route
  (26-11-20-447) to meet the engine and discobox. A pool that wants
  containers can still be served later by a second class in the
  configuration, once §1 is proven, and only if a customer pays for it
  (the owner, Dec 4, 2026).
- **Take whatever class the base has.** A VM's capabilities would then
  depend on its base, and `Capabilities` is the driver's, not the VM's.
- **Commit as a fork.** A fork is a running sandbox, not a committed VM
  that is never run (26-11-03-606), and Daytona's guides give it for VM
  sandboxes only. It may still be the fast path for `From` once §2 runs.
- **The plain preview URL with its token as `Credential`.** The token never
  expires, every holder shares it, and nothing revokes it short of the
  sandbox's delete, which 26-11-17-311 §4 refuses.
- **No issued keys** (`ErrCannotIssue` always, as #263 has it). Daytona can
  make a key that expires and can't issue, which is what 26-10-24-562
  asks; the scope is the organization's, as boxd's is.
- **Stdin through the toolbox's input call.** It takes text only and gives
  no end of input, so binary input and EOF would rest on an encoding of
  the driver's and a script in the guest, unseen on Daytona.

## Consequences

- A daytona pool needs a `linux-vm` snapshot of its own as its base,
  with systemd for discobox, made available in the driver's region
  (`CreateSnapshot.regionId`), and an organization allowed `linux-vm`
  sandboxes. Daytona's shared VM snapshots (`daytona-vm` and its sizes)
  were refused as "not available in region" in every region an
  organization was offered (Dec 4, 2026), so they can't be relied on, and
  that organization's own VM snapshot was refused with no `linux-vm`
  runners in its regions: Linux VMs need Daytona to provide runners for
  them to the organization.
- The conformance suite against Daytona (`go tool task test:daytona`)
  needs an account's key, so it runs where one is set (the owner's nightly
  provider runs), not in GitHub's CI; `TestConformanceFakeAPI` runs
  everywhere and proves the driver's calls, not Daytona's behavior.
- An issued key reaches the whole organization. A caller that wants a key
  for one pool's sandboxes alone gets none from this driver.
- An interactive program fed stdin a line at a time doesn't work through
  `exec` until §7's deferral is taken up; piped input does. No driver's
  `exec` gives a terminal (26-12-03-648).
- discobox links every driver of `pkg/machine/drivers`, so a merged daytona
  driver becomes a discobox provider type when discobox next bumps disco-vm,
  and its type and privileged-field tests need `daytona`.

## Deferred

- **URLs.** Revisit when the owner rules whether a credential carried in a
  URL's hostname may stand for 26-11-17-311 §3's `Credential`; the signed
  preview URL is then minted per `Service` call with a fixed lifetime, and
  expired at `Destroy` and `Commit`.
- **The egress fence.** Revisit once an account at Daytona's Tier 3 or 4
  shows what `networkBlockAll` and the allow-lists hold, and what its
  "essential services" are.
- **Streamed stdin.** Revisit if the toolbox's input call gains an end of
  input. Output streams already (§7), and exec has no terminal on any
  driver (26-12-03-648).
- **Container sandboxes** as a second class, only if a customer pays for
  them (the owner, Dec 4, 2026).
