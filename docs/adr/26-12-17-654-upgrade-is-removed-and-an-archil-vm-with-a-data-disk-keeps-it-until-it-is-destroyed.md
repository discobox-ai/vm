# 26-12-17-654 — Upgrade is removed, and an Archil VM with a data disk keeps it until it is destroyed

- **Status**: Accepted (supersedes in part:
  26-11-03-782 §§2-4, Upgrade, its interrupted upgrade, and its engine and
  command line, and §5's Upgrade of each driver; 26-11-04-412 §5, the pool
  host upgraded through the underlying driver's Upgrade; 26-11-23-458's
  deferred Upgrade that leaves its VM running; 26-11-24-905 §4, an upgrade
  that makes the new root and then removes the old; 26-11-28-860 §3, Upgrade
  gated on the VM; 26-12-09-454, its Upgrade of a VM with a data disk;
  26-11-03-676 §3a, an upgrade that makes the archil sandbox again under its
  name; 26-11-17-311 §4's revoke of tokens by `Upgrade`; and 26-11-21-438
  §§6 and 8, `Upgrade` refusing a paused VM)
- **Date**: 2026-12-17

Accepted by merging #370, 2026-12-17.

## Context

`machine.Driver` has `Upgrade(ctx, inst, from)` (`pkg/machine/machine.go`).
ADR 26-11-03-782 added it to give a stopped VM a new root and keep its data
volume. Since ADR 26-12-09-169 removed data and cache disks, no new VM has a
workspace anywhere but its root, so a new root would discard it. At `9cbce9e`:

- boxd, daytona, docker, and local refuse every `Upgrade` with
  `ErrUnsupported` (`pkg/machine/boxd/boxd.go`,
  `pkg/machine/daytona/daytona.go`, `pkg/machine/docker/upgrade.go`,
  `pkg/machine/local/upgrade.go`).
- archil gives a new root only to a VM that still has a data disk from before
  169, as ADR 26-12-09-454 decided (`pkg/machine/archil/archil.go`,
  `Upgrade`, with `abandonRoot`, `lastRootOf`, `dropIfDiskGone`, and
  `mountOnce` beside it). It refuses a root-only VM.
- `Engine.Upgrade` and `UpgradeOptions` (`pkg/engine/engine.go`) check the
  VM and its source and call the driver.
- `disco-vm upgrade VM [--from COMMITTED]` calls `Engine.Upgrade`
  (`internal/cli/commit.go`, `upgradeCommand`, registered in
  `internal/cli/root.go`). `disco-vm commit` does not use it.
- The served driver carries it as `OpUpgrade` on
  `POST /v1/vms/{name}/upgrade` (`pkg/machine/served/served.go`,
  `server.go`, `client.go`).
- `machinetest` checks that a driver refuses a root replacement
  (`pkg/machine/machinetest/machinetest.go`).

discobox no longer calls `Upgrade`. Since discobox-ai/discobox#2463 its pool
agent rebuilds every machine in place on its own root. The one reference left
is a test double in discobox's pool agent,
`pool-agent/sandboxruntime/machine_test.go`, which forwards to
`d.Driver.Upgrade`.

So `Upgrade` does something only for an Archil VM made before 169 with a data
disk. For such a VM it is the one operation that replaces a broken root and
keeps the disk. `Destroy` deletes the disk with the VM.

Issue #365 asked to remove `Upgrade`, and the owner answered the Archil
question (2026-12-17):

> Upgrade can be dropped. Archil instances that still have a data disk
> should remain functional until and when they are deleted, and deleting one
> deletes the data disk. You can no longer create an Archil VM with
> additional disks going forward, until we add the feature back in a new way.

## Decision

### 1. Upgrade goes, with nothing in its place

These are removed:

- `Upgrade` from `machine.Driver` and from every driver.
- `Engine.Upgrade` and `UpgradeOptions`.
- `OpUpgrade`, its route, and its request type from the served protocol.
- The root-replacement subtest from `machinetest`.
- The `disco-vm upgrade` command.

No operation replaces a VM's root. A caller that wants a new root rebuilds
the machine in place on the root it has, as discobox does. A caller that
does not need the workspace destroys the VM and creates another. `commit`
stays as it is.

The served protocol refuses a client whose version is not the server's
before any operation (`VersionError`), so a removed route needs no
compatibility handling.

### 2. An Archil VM with a data disk keeps working until it is destroyed

ADR 26-12-09-454's rules stay, except for Upgrade. A VM has a data disk when
the sandbox that is the VM lacks the `ai.discobox.vm.root-only` label and the
disk of its name exists. Such a VM:

- starts with the disk mounted at `/.discobox/data`, and boots, stops,
  attaches, runs guest operations, pauses, serves, and takes `SetEgress` as
  any other;
- can still be a pool's host;
- is destroyed with its disk: `Destroy` removes its sandboxes and then the
  disk;
- is still refused as a source: it can't be committed, copied, or made a
  pool's member.

Nothing gives it a new root. If its root breaks, disco-vm can only destroy
it, and that deletes the workspace on its disk. Getting the data out first is
the operator's job, with the VM's own exec and copy while it runs, or with
Archil's tools.

### 3. No new Archil VM gets a disk beyond its root

As 169 and ADR 26-12-10-516 already have it, a create, a copy of a committed
VM, and every other operation make an Archil VM with no disk but its root,
and the driver has no setting that changes that. The retired `dataDisk`
setting is still read and ignored as 516 says. This holds until a new ADR
adds disks back, as 169's Deferred section asks.

### 4. What past upgrades left stays readable

Existing VMs may still carry what an earlier `Upgrade` left. The code that
reads it stays:

- archil: the `ai.discobox.vm.replaces` label, the choice of the VM's sandbox
  among several labeled for it (`pkg/machine/archil/names.go`), and
  `Destroy`'s removal of leftover sandboxes. An upgrade stopped after it
  deleted the old root and before it mounted the disk leaves a new sandbox
  without the root-only label; `Start` finds the disk and mounts it
  (`startMounts`), so that VM keeps its workspace.
- docker: the `replaces` and `replaced-image` labels, and the refusal of a VM
  whose upgrade is unfinished (`upgrading`, `vmContainers`, `whole`,
  `requireRoot`).
- local: `upgradeTarget` and `instanceRecord.Upgrading`, read from records
  an older release wrote, with `whole` and `requireRoot`.

### 5. Left to implementation

- Where the helpers that stay (`whole`, `requireRoot`, `upgradeTarget`,
  `labelReplaces`) live once their `upgrade.go` files lose `Upgrade`, and
  whether they are renamed.
- Which Archil helpers only `Upgrade` uses and go with it (`abandonRoot`,
  `lastRootOf`, `dropIfDiskGone`, `mountOnce`, `upgradeName`), and which
  `Destroy` or `Start` still needs.
- How the Archil tests that cover behavior that stays are rewritten without
  `Upgrade`.
- The wording of the comments on `Engine.From` and `Capabilities.Commit` that
  mention `Upgrade`.

## Alternatives rejected

- **Keep `Upgrade` for Archil VMs with a data disk**, as 454 has it. It is
  the one repair for such a VM's root. The owner chose to drop it: no caller
  uses it, and it keeps a seam method, an engine call, a served route, and a
  command for a set of VMs that only shrinks.
- **Keep the method on the interface and have every driver refuse it.** It
  would be a required method that nothing can do, with conformance only for
  its refusal.
- **Give archil a repair operation of its own**, a method outside the seam or
  a command only it answers. It is `Upgrade` again under another name, and
  the owner wants disks back only as a new design.
- **Move each data-disk workspace onto a root-backed VM**, as 169 first had
  it. 454 rejected that because the owner does not want existing workspaces
  moved off their disks, and that still holds.

## Consequences

- The Go API and the command line lose `Upgrade`, so the change is a breaking
  one (`feat!` or `refactor!`).
- discobox's pool agent test double stops compiling against this module. The
  next vm pin bump in discobox deletes its `Upgrade` method. discobox's
  production code needs no change.
- An Archil VM with a data disk whose root breaks can't be repaired by
  disco-vm. Destroying it deletes its workspace.
- `DESIGN.md`, `REVIEW.md`, the engine and machine `DESIGN.md` and `REVIEW.md`
  files, and `docs/drivers/archil.md` and `docs/drivers/docker.md` drop
  `Upgrade`. The proof table's upgrade cells go, and the data-disk row keeps
  its start, stop, guest operation, and destroy cells.
- ADR 26-12-07-520 is Proposed and lists `Upgrade` among the `Driver`
  interface's methods. If it is accepted, it is accepted without it.
