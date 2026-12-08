# 26-12-08-540 — Providers own disk configuration and Archil repairs with verified disks

- **Status**: Proposed (would supersede in part ADR 26-11-02-180 §§1–2
  and §4's common volume and cache contract, ADR 26-11-03-782 §§2 and 4's
  common upgrade gate, ADR 26-11-24-905 §5's replacement of leftover disks,
  ADR 26-11-28-860 §§1–3's common volume fields and upgrade gate, and
  ADR 26-12-07-520 §§1–2's cache methods and volume capability)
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
including cache selection and sizing where supported. The standalone CLI is
the caller of provider-specific cache list, save and delete commands for
Docker and local drivers with cache support. These commands call those
providers directly and preserve the existing generation check on save.
Discobox and the served driver expose no cache admin operations.

Remove the common data and cache create options, instance fields,
volume capabilities, cache methods and their common CLI flags and
commands. A provider owns its mount layout, storage validation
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

Repair runs on the account-side Archil driver held by the discobox
server. A pool agent submits a box repair to the server's authenticated
box lifecycle control plane. The server resolves the box's placement,
serializes its lifecycle, and invokes Archil's concrete
`RepairMissingSandbox` operation. The request carries a box identity,
and the authority derives provider scope, disk identity and fence from
trusted state. The pool agent then reconciles the replacement returned
by the server. The served driver remains the host's normal lifecycle
channel, with no repair or disk-attachment request in its protocol.

Enabling this requires ADR 26-12-07-520 §5's served access for Archil.
The server retires the pool agents' swapped-key access and upgrades or
fences off older writers before enabling repair. All lifecycle paths
that can affect the target disk must obey the same exclusion. External
account-key users must be removed from automated writes or coordinated
with the authority before rollout.

The account-side Archil driver exposes `WorkspaceAttachment` for a live
provider record, including a stopped sandbox that Archil still reports.
It resolves the original sandbox by its provider ID and checks its pool
and VM labels, the mount path, the attached disk ID and the disk's
provider record. The server calls it after the attachment is established
at provisioning and during migration. Through discobox's placement
record, the pool agent receives the confirmed workspace placement.
Persist the attachment ID with provider account, region, pool, logical
VM name and box incarnation. Missing mount evidence is unknown unless
the authority has affirmative evidence of root-only placement.

For an already missing sandbox, an account administrator may import
the binding through an audited server-side repair administration
operation. Require a historical provider sandbox response or
provider audit record that ties the original sandbox ID to the disk ID
at the workspace mount, plus the durable box record tying that sandbox
to the current incarnation. Check the surviving disk's ID and scope
against Archil before storing the binding. Disk name, timestamps, and a
record of the old config alone are insufficient. For the already-missing
box in discobox#1953, recovery is conditional on obtaining this
evidence. With no evidence, repair is blocked and preserves the disk.

An Archil member of a pool with a host cannot be repaired by attaching
a disk. Archil permits mounted sandboxes to reach its storage hosts,
which breaks ADR 26-12-01-532 §4's host-only boundary. Refuse before
provider mutation, leave the disk intact, and report that the
administrator must arrange separate data recovery. Discobox must
suppress any automatic remake, destroy or cleanup in response. This
proposal leaves workspace transfer to a member root outside the repair
operation.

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
the pool's current fence and ingress policy using the account-side authority and verify the provider
applied the requested policy before attaching workspace data. Keep guest access and service credentials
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
bootstrap. A failed or blocked repair never falls back to destroy or
ordinary create. Automatic cleanup of a disk-only remnant is disallowed
while the box is retained or its ownership is unresolved. Disk removal
requires an explicit operator decommission action that verifies the
disk ID under the same exclusion.

Ordinary create refuses any pre-existing disk of the target name,
including root-only create and a disk allocation that returns an
existing ID. Check before provisioning and while holding the lifecycle
claim. Roll back only resources known to have been allocated by the
attempt. This applies between attempts and when no repair intent
exists. It replaces the current rule that lets create delete a
same-name disk after it claims the sandbox name.

## Alternatives rejected

- Put a recovery-volume option on common create, as proposed in
  [vm#275](https://github.com/discobox-ai/vm/pull/275). That would carry
  Archil's attachment semantics through the engine and served protocol
  and put a destructive operation behind the same entry point as repair.
- Add a core driver repair method. Discobox needs to orchestrate repair
  across providers, but this recovery operation depends on Archil's
  resource identity and mount rules. The server already owns both
  the placement decision and the concrete driver.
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
check against adopting a disk by name still apply. The pool agent needs provider repair
support and durable placement migration before it can preserve the
workspace in discobox#1953.

Implementation must test legacy settings and attachments, protocol skew,
fresh-create exclusion, wrong and missing identities, concurrent lifecycle
calls, and faults during replacement, fencing, mounting and placement
commit. Cover a hosted pool member with a leftover disk and verify
repair refuses, preserves the disk, and leaves the host-only boundary
intact. Cover ordinary create both during and between repairs, even
with disk provisioning disabled. On real Archil, verify that a deleted sandbox can be repaired with
the same disk ID and readable workspace contents under the current pool
fence, including a failed attempt followed by a retry.

## Deferred

Settle the provider config key names for Docker and local drivers, the
repair wire shape, and the durable intent encoding during implementation.
Enable the Archil path only after a live check of the fence and mount
sequence and a test of lifecycle exclusion across a restart.
