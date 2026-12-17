# 26-12-09-454 — An Archil VM that has a data disk keeps working and keeps its disk

- **Status**: Accepted (supersedes in part ADR 26-12-09-169: for Archil VMs
  with data disks, its rollout and existing data rules, and its rule that a
  replacement attaches no disk found by name; its refusal of `dataDisk`
  superseded by 26-12-10-516; its Upgrade of a VM with a data disk
  superseded by [26-12-17-654](26-12-17-654-upgrade-is-removed-and-an-archil-vm-with-a-data-disk-keeps-it-until-it-is-destroyed.md))
- **Date**: 2026-12-09

Accepted with #306.

## Context

ADR 26-12-09-169 removed data disks and had an existing disk-backed VM
migrated by hand, blocked from replacement, destruction and cleanup until
then. The Archil driver as built refuses every lifecycle call on such a VM,
so an embedder that links it can neither start nor delete the VMs it already
has. The owner decided there is no data migration: those VMs are started,
stopped and used as before, destroying one deletes its disk, and upgrading
one keeps it (discobox#1953, 2026-12-09).

The driver before 169 recorded no link between a VM and its disk. It mounted
the disk named `dvm-<pool>--<vm>--data` at each cold start, and Archil sets a
sandbox's labels only when it makes it.

## Decision

New VMs stay as 169 has them: no data disk, and a sandbox labeled
`ai.discobox.vm.root-only`. No create attaches or deletes a disk.

- **A VM has a data disk** when the sandbox that is the VM lacks that label
  and the disk of its name exists. A root-only VM never has one, whatever
  disks are named like it.
- **It works as it did.** Start mounts the disk at `/.discobox/data`; Boot,
  Stop, Attach, guest operations, Pause, Service and SetEgress work. It can
  be a pool's host.
- **Destroy** removes its sandboxes and then its disk. With no sandbox left,
  a disk is kept: nothing says which VM it belonged to.
- **Upgrade** gives it a new root and keeps the disk. The new sandbox is not
  labeled root-only. Once the old one is deleted it is started once with the
  disk mounted, so a request that wakes it finds the disk; before then it
  never holds the disk, so one an interrupted upgrade leaves behind cannot
  share it. If that mount fails, Upgrade errors with the new root kept, and a
  request that wakes it finds no disk until a cold start or another Upgrade.
  A root-only VM is still refused.
- **Still refused**: committing it, creating a VM or a root from it, and
  making it a pool's member. A copy would not carry its workspace, and
  Archil allows a sandbox with a mount hosts of its own.
- **A VM whose sandbox records a mount but whose disk is gone** is not cold
  started, since its guest would come up without its workspace. It can be
  destroyed.

The `dataDisk` setting stays removed and refused. Other drivers keep 169's
rules.

## Alternatives rejected

- Migrate each workspace to a root-backed VM, as 169 has it. The owner does
  not want existing workspaces moved off their disks.
- Take ownership from the sandbox's recorded mounts. The old driver mounted
  by name, and a sandbox it upgraded and never started records none, so its
  disk would be missed and the VM started without it.
- Delete a disk of the name when Destroy finds no sandbox, as the old driver
  did. That is deleting by name alone, and 169 keeps such a disk as the only
  copy of a workspace.
- Delete the disk before the VM's sandbox, so a retried Destroy finds it.
  Archil refuses to delete a sandbox with forks, and by then the workspace of
  a VM that stays would be gone.

## Consequences

An embedder updates without moving data, and still drops `dataDisk` from its
configuration. A Destroy that deletes the sandbox and then fails to delete
the disk reports the disk's ID and leaves it: it shows in the pool's resource
listing, and an operator deletes it. Each Start, Destroy and Upgrade of a
sandbox without the label lists its disk.
