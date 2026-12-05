# 26-12-03-271 — A daytona VM is a container sandbox, and a commit is a snapshot of it

- **Status**: Proposed
- **Date**: 2026-12-03

## Context

#262 asks for a driver for Daytona (https://daytona.io). Draft #263 is a
first version: a VM is the sandbox its labels name, made fresh from the
driver's base, reached through Daytona's toolbox, with commit, pause, URLs,
the egress fence and issued keys left off.

The owner ruled on Dec 3, 2026 for Daytona's Linux VM sandboxes, and
confirmed it on Dec 4. The organization couldn't make one: on Dec 4, every
shared VM snapshot (`daytona-vm` and its sizes) was refused as "not
available in region" in `us`, `eu` and `us-west-4`, and a VM snapshot of its
own was refused with "No runners are configured in region 'us' for sandbox
class 'linux-vm'", the same after the organization's tier was raised.
Container sandboxes made fine. The owner then ruled the same day for
containers, and not to worry about systemd if a container can't run it:
running without systemd needs more changes, which will come, but not now.

What follows is read from Daytona's two OpenAPI documents (the control
plane, `https://www.daytona.io/docs/openapi.json`, and the toolbox,
`https://www.daytona.io/docs/toolbox-openapi.json`) on 2026-12-03 and 04,
and where it says so, seen on Daytona on Dec 4:

- **A sandbox has a class**, `linux-vm`, `container` or `windows`
  (`Sandbox.sandboxClass`). The class is the snapshot's
  (`CreateSnapshot.sandboxClass`); `CreateSandbox` has none of its own.
  A create with no snapshot makes a `container` sandbox of
  `daytonaio/sandbox:0.11.0` (seen).
- **A create from a snapshot takes no size**: Daytona answers "Cannot
  specify Sandbox resources when using a snapshot" to `cpu` or `memory`
  (seen). The snapshot fixes the size.
- **Only a linux-vm sandbox pauses** (`POST .../pause`), keeps its memory in
  a snapshot (`includeMemory`), and exposes `/dev/kvm`. A container takes
  `autoPauseInterval: 0` (seen).
- **Any sandbox can be snapshotted while stopped** (`POST
  /api/sandbox/{id}/snapshot`), and a snapshot is a base a sandbox is made
  from. Daytona's guides give fork for VM sandboxes only.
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
settled it for archil, whose guests did not, with a supervisor).

## Decision

1. **A daytona VM is a container sandbox.** The driver's base
   (`Config.Base`) names a container snapshot, or, empty, Daytona's
   default, which is one. `Create` reads the sandbox it made, and a sandbox
   of another class (`linux-vm`, `windows`, or none reported) is deleted
   and refused with `ErrUnsupported`, naming the class, since the driver's
   `Capabilities` are a container's. The driver starts nothing in the
   guest, and needs no systemd: where a container can't run it, the parts
   of the engine and discobox that expect it don't work on a daytona pool
   yet.
2. **A VM takes its snapshot's size.** The driver doesn't report
   `Definition.Sizes`, sends no `cpu`, `memory` or `disk`, and reports the
   size Daytona gives the sandbox.
3. **A commit is a snapshot of the stopped sandbox**, named
   `dvm-<pool>--<name>`, which is the committed VM: listed, found by its
   name, and the base a VM created from it (`InstanceSpec.From`) is made
   from. `Capabilities.Commit` is reported once the conformance suite
   passes it against Daytona, which it did on Dec 4, 2026. A snapshot is removed while VMs made from it
   run, or refused with `ErrInUse`, whichever Daytona does.
4. **Pause is not reported**: Daytona pauses only linux-vm sandboxes. Every
   sandbox is made with `autoStopInterval: 0`, `autoPauseInterval: 0` and
   `autoDeleteInterval: -1`, so its power stays with its caller.
5. **The driver gives no URLs** (`URLs` never in both scopes), and makes
   every sandbox with `public: false`. The plain preview token can't meet
   26-11-17-311 §4: it never expires and is shared by every holder. The
   signed preview URL meets §4, and 26-12-04-945 (Proposed) proposes the
   `Credential` that carries it (see Deferred).
6. **The driver issues keys** (26-10-24-562): a key named
   `dvm-<pool>--<name>`, expiring at the request's TTL, with the
   permissions a VM's caller needs (`write:sandboxes`, `delete:sandboxes`,
   `write:snapshots`, `delete:snapshots`) and never `manage:api_keys`.
   `Capabilities.Keys` reports scope `org`, as boxd's member keys do: an
   issued key reaches every sandbox of the organization. Where the engine's
   key may not make keys, `IssueKey` is `ErrCannotIssue`.
7. **The region does not scope a pool.** Daytona's API and its sandbox
   names are the organization's; `region` (Daytona's `target`) is where a
   new sandbox is made, and a pool lists its VMs in every region.
8. **A command's stdin is staged.** What a caller writes is uploaded to a
   guest file as it is written, and the command starts once stdin is
   closed, reading it. The toolbox's input call takes text and gives no end
   of input. Output streams while the command runs, over a WebSocket
   (`.../logs?follow=true`) whose framing the documents don't give: it is
   read from the toolbox's last public source (v0.190.0). The command's
   logs make the output whole at its end, and only where it is text, since
   they are JSON strings. The stream marks stdout and stderr in-band
   (`01 01 01`, `02 02 02`), so exec's output is for text; files go through
   `CopyFrom` and `CopyTo`, which carry any bytes.

## Alternatives rejected

- **Linux VM sandboxes** (the owner's first ruling). They pause, keep
  memory and can run systemd, but the organization has no `linux-vm`
  runners in any region it can use (Dec 4, 2026). They come back as a
  second class once it does (see Deferred).
- **Take whatever class the base has.** A VM's capabilities would then
  depend on its base, and `Capabilities` is the driver's, not the VM's.
- **Sizes from an image** (`buildInfo`, which takes `cpu` and `memory`).
  Every create would build an image, and a base is a snapshot.
- **Systemd in a container**, by archil's supervisor route (26-11-20-447).
  The owner deferred it on Dec 4, 2026. It looks possible: a container has
  every capability, and systemd started in new PID and mount namespaces
  reached `degraded` (seen Dec 4, 2026, from discobox's sandbox base).
- **Commit as a fork.** A fork is a running sandbox, not a committed VM
  that is never run (26-11-03-606), and Daytona's guides give it for VM
  sandboxes only.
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

- A daytona pool works from Daytona's default snapshot, or a container
  snapshot of its own. Its guests run no systemd, so the engine's and
  discobox's parts that expect it don't work there until the changes for
  guests without systemd come.
- Nothing pauses, and a size given to `Create` is ignored (an embedder
  refuses one, as for any driver without `Sizes`).
- The conformance suite against Daytona (`go tool task test:daytona`)
  needs an account's key, so it runs where one is set (the owner's nightly
  provider runs), not in GitHub's CI; `TestConformanceFakeAPI` runs
  everywhere and proves the driver's calls, not Daytona's behavior.
- An issued key reaches the whole organization. A caller that wants a key
  for one pool's sandboxes alone gets none from this driver.
- An interactive program fed stdin a line at a time doesn't work through
  `exec` until §8's deferral is taken up; piped input does. No driver's
  `exec` gives a terminal (26-12-03-648).
- discobox links every driver of `pkg/machine/drivers`, so a merged daytona
  driver becomes a discobox provider type when discobox next bumps disco-vm,
  and its type and privileged-field tests need `daytona`.

## Deferred

- **Linux VM sandboxes**, as a second class, once the organization has
  `linux-vm` runners: they bring pause and systemd.
- **Guests without systemd** in the engine and discobox (the owner: later,
  not now).
- **URLs.** Revisit when 26-12-04-945 is decided: the signed preview URL is
  then minted per `Service` call with a fixed lifetime, and expired at
  `Destroy` and `Commit`.
- **The egress fence.** Revisit once an account at Daytona's Tier 3 or 4
  shows what `networkBlockAll` and the allow-lists hold, and what its
  "essential services" are.
- **Streamed stdin.** Revisit if the toolbox's input call gains an end of
  input. Output streams already (§8), and exec has no terminal on any
  driver (26-12-03-648).
