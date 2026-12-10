# 26-12-09-169 — disco-vm creates VMs without data or cache disks

- **Status**: Accepted (supersedes in part ADR 26-11-02-180's volume
  and cache contract, ADR 26-11-03-782's separate volume and cache lifecycle,
  ADR 26-11-28-860's Archil data disk option and retention rules, and
  ADR 26-11-11-215 §3's retained-key rule for the removed storage keys;
  for Archil VMs with data disks, its rollout and existing data rules, and
  its rule that a replacement attaches no disk found by name, superseded by
  26-12-09-454; and its refusal of an Archil configuration that has
  `dataDisk`, superseded by 26-12-10-516)
- **Date**: 2026-12-09
- **Supersedes**: 26-12-08-540

Accepted by the owner by merging #291, 2026-12-09.

## Context

The engine and driver seam model separate data disks for persistent
workspace and cache disks with saved generations. Archil already
defaults to root storage but can provision a separate disk. The
previous proposal moved provisioning into provider configuration and
defined Archil repair by reattachment. The owner instead chose to remove
both disk features from disco-vm. See the [owner decision on vm#284](https://github.com/discobox-ai/vm/pull/284#issuecomment-7539066481).

## Decision

Every provider creates fresh VMs and copies of committed VMs without
separate data or cache disks. The guest root holds the workspace.
Providers may use their ordinary backing storage to implement that
root. Remove the common data and cache options, capabilities, metadata,
mount conventions and cache operations from the engine, driver seam,
served protocol and CLI. Remove the corresponding provider provisioning
paths and settings, including Archil's `dataDisk`. A provider config
has no replacement switch for either feature. Coordinate the removal
of cache methods and the volume capability with Proposed ADR 26-12-07-520.

A fresh create or replacement neither attaches nor deletes a legacy
disk found by name, including an Archil disk left by a missing sandbox.
This decision provides no reattachment or cache publication path.
Repair of a root-backed VM follows the existing root-backed policy.
A missing root cannot be reconstructed from a leftover disk by disco-vm.
Root replacement must refuse when it would discard the workspace.
Discobox uses its in-place rebuild for an existing root where needed.

### Rollout and existing data

Before switching a pool to the new version, inventory existing disk-backed
VMs, committed sources and caches with the old version or provider tools.
Export needed data and restore it to a root-backed replacement. Verify
the restored contents before switching placement or explicitly retiring
old resources. Keep an unmigrated placement blocked from automated
replacement, destruction and cleanup. A missing sandbox with a retained
disk remains a separate data recovery case for an authorized operator,
including discobox#1953. Keep the disk intact. Never mark its workspace
restored merely because a fresh guest started.

Update discobox and disco-vm together. Migrate stored provider profiles
and placement records after inventory and verification. Remove legacy
provisioning settings and switch discobox bootstrap to root placement
without applying that change to unmigrated VMs. Reject obsolete flags and
unmigrated config with migration guidance. Update both ends of the served
protocol together and reject mixed peers before lifecycle operations.
Do not let older writers resume automatic create or cleanup where
legacy resources are still retained.

## Alternatives rejected

- Retain disks as provider-specific options and repair by attaching them.
  This would keep disk provisioning, ownership, mounting and recovery in
  the providers after the decision to remove the feature.
- Delete old disks as part of removing the feature. A disk can hold the
  only surviving workspace and a matching name does not establish that
  its contents can be discarded.

## Consequences

The implementation removes shared and provider-specific disk provisioning
and cache administration. Applications that relied on separate storage
must migrate their data before moving to the new lifecycle. The older
Archil reattachment proposal will not be implemented.

Test fresh create and cloning on every provider, obsolete configuration
and served version rejection, and preservation of old resources through
replacement and cleanup. Verify on real Archil that a create under a
name with a retained disk neither mounts nor deletes that disk. Verify
a migrated discobox workspace across bootstrap and restart.

## Deferred

A future proposal may add data disks as a feature. Decide provisioning,
ownership, lifecycle and migration in that proposal before introducing
a new disk API or configuration.
