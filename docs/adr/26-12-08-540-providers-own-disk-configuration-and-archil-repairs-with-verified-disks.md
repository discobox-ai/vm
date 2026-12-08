# 26-12-08-540 — Providers own disk configuration and Archil repairs with verified disks

- **Status**: Proposed
- **Date**: 2026-12-08

## Context

The engine validates data and cache requests in `pkg/engine/caches.go`.
The machine seam carries them in create options, instance state and
capabilities, although providers implement different storage lifecycles.
Archil already declares `dataDisk` in `pkg/machine/archil/config.go`. The
caller still has to translate that setting into `InstanceSpec.Data`.

When an Archil sandbox disappears, its data disk can survive. The current
driver lists VMs by sandbox identity (`Instance` and `Instances` in
`pkg/machine/archil/archil.go`). A disk alone yields no VM. In discobox
repair, the missing sandbox can therefore reach ordinary create.
`makeDataDisk` replaces a disk it did not create, and a root-only create
clears a leftover disk after claiming the sandbox name. That protects a
new VM against reading a previous VM's files, but repair can lose an
existing box's workspace. See [vm#283](https://github.com/discobox-ai/vm/issues/283)
and [discobox#1953](https://github.com/discobox-ai/discobox/issues/1953).

## Decision

### Provider configuration and migration

A provider declares and validates its storage policy through its
existing driver configuration schema (ADR 26-11-11-215). Archil keeps
`dataDisk`, default false. With it enabled, ordinary create provisions a
separate workspace disk. It controls new VMs only. Docker and the local
drivers declare the settings for the storage they already support,
including cache selection and sizing where supported. Cache inventory,
publication and deletion become provider operations. Preserve the
generation check for providers that publish caches.

Remove the common data and cache create options, instance fields,
volume capabilities, cache methods and CLI flags and commands that
depend on them. A provider owns its mount layout, storage validation
and reporting. Retain the existing paths for persisted guests and
consumers that use them. The engine delegates root replacement to the
driver, which refuses before mutation when it cannot preserve the VM's
workspace. Discobox can then choose its existing in-place rebuild on
that explicit refusal. The served driver removes its data field and
volume capability projection in the same protocol revision. Use its
version check to reject mixed peers before any lifecycle call.

Ship the caller and provider changes together. Migrate durable discobox
provider profiles before enabling creates on the new version. Keep
existing Archil `dataDisk` values and translate legacy effective
provisioning settings to the provider that used them, including explicit
disable and any size or cache key overrides. If several former per-VM
policies share a profile, retain them as distinct provider policies at
placement or fail migration with the conflicting settings identified.
Never silently choose a default for an explicit legacy setting. Make
the profile and placement migration retryable and validate the result
before switching writers. Direct CLI users express the equivalent policy
in driver config. Stale common flags or settings fail with migration
guidance.

Translate configuration for future provisioning separately from existing
attachments. Providers continue to read their existing resources and
persisted metadata, including cache keys and generations. A config
migration never recreates a VM, allocates or drops its disk, or resets
its workspace path. During rollout, discobox preserves existing workspace
placement and captures the provider's ownership evidence while the
original sandbox is available. A provider's current defaults cannot
supply missing evidence about a box already created.

### Archil repair

Expose repair on the concrete Archil provider, at the authority that
holds its credentials. Discobox's pool agent uses its trusted repair
path to invoke it. If that authority is across a stream, route the
operation through the authorized discobox provider control path with
the same pool and box binding. Ordinary served create and caller-supplied
driver configuration confer no authority to attach an existing disk.

While the original sandbox is available, read its actual workspace
attachment from Archil and persist its disk ID with the box's durable
placement, bound to provider account, region, pool, logical VM name and
box incarnation. Use provider-confirmed evidence, independent of guest
files and guest input. Capture it on creation and backfill from a verified
original sandbox during migration. For an already missing sandbox with
no recorded disk ID, allow repair only after an operator verifies the
original attachment from independent records and records the binding.
If evidence cannot be established, report the blocked repair and keep
the disk available for investigation.

The pool agent selects this operation before archive, removal or fresh
create, under the box lifecycle lock. The provider must confirm that the
sandbox is gone or is a replacement from the same repair, and that the
expected disk ID resolves to the exact pool-scoped disk name in the
configured provider scope. Refuse ambiguous lookup, an unrelated
sandbox, or an attachment to another sandbox. A missing or changed disk
is a repair error. The disk ID is an assertion to verify, with no option
to redirect the VM to a different disk. Repair applies even with
`dataDisk` disabled. A box known to have used its root alone follows the
existing root-only repair policy. An unknown placement remains blocked.

Reserve the normal sandbox name and verify that the replacement owns
the logical VM identity using the pool and VM labels. Create it with
the pool's current fence and ingress policy using the same authority
and checks as member creation. Keep guest access and service credentials
unavailable until the provider verifies the effective fence. Attach only
the checked disk ID at the existing Archil workspace mount. If the API
requires starting the replacement to set network policy, establish the
fence on a replacement without the retained disk, then stop it and
start it with that disk under the verified policy. Confirm the actual
mount and effective fence before reporting success. Any requested root
source must support this sequence without exposing the disk or a guest
service to inherited policy. A disk-only remnant remains absent from
ordinary VM listings.

### Failure and retry

Persist repair intent before provider mutation and give the replacement a
provider-visible repair identity tied to that intent. Hold lifecycle
exclusion for the same provider scope, pool and VM across repair, create,
destroy and cleanup. The owning authority must enforce that exclusion
across requests and restarts. A process-local lock alone is insufficient
when more than one writer holds credentials. A provider-side name claim
also excludes a competing create that passed its initial lookup. Verify
the claim and the disk again before mounting. An administrative writer
outside this authority must coordinate with it, since Archil can delete
a disk even while it is mounted.

Cleanup may stop and delete only the replacement belonging to that
attempt, with its tokens. The retained disk is never in its rollback
set. After a timeout or lost response, reconcile the provider state
against the durable intent before making or deleting anything. Resume
or accept the same replacement only after verifying identity, disk
and fence. If ownership or outcome is uncertain, keep the resources
and report a retryable error. Commit the replacement placement after
successful checks, retaining the workspace identity and path for
bootstrap. A failed repair never falls back to destroy or ordinary
create. Ordinary fresh create still attaches only a newly allocated
disk, with its existing protection against adopting a disk found by
name alone.

## Alternatives rejected

- Put a recovery-volume option on common create, as proposed in
  [vm#275](https://github.com/discobox-ai/vm/pull/275). That would carry
  Archil's attachment semantics through the engine and served protocol
  and put a destructive operation behind the same entry point as repair.
- Adopt the disk with the expected name whenever the sandbox is missing.
  The same name can identify a previous incarnation or a competing
  create's disk. The disk ID and its durable attachment binding distinguish
  these cases.
- Report the disk as an unfenced VM and repair it with Upgrade. Upgrade
  reads the existing sandbox's network policy and replaces its root.
  A disk has neither a sandbox root nor a fence to read.

## Consequences

This replaces the common volume contract in ADRs 26-11-02-180 and
26-11-03-782 and the common capability and instance fields in ADR
26-11-28-860. The existing Archil mount layout and fresh-create ownership
rule in ADR 26-11-24-905 still apply. The pool agent needs provider repair
support and durable placement migration before it can preserve the
workspace in discobox#1953.

Implementation must test legacy settings and attachments, protocol skew,
fresh-create exclusion, wrong and missing identities, concurrent lifecycle
calls, and faults during replacement, fencing, mounting and placement
commit. On real Archil, verify that a deleted sandbox can be repaired with
the same disk ID and readable workspace contents under the current pool
fence, including a failed attempt followed by a retry.

## Deferred

Settle the provider config key names for Docker and local drivers, the
repair wire shape, and the durable intent encoding during implementation.
Enable the Archil path only after a live check of the fence and mount
sequence and a test of lifecycle exclusion across a restart.
