# 26-12-08-540 — Providers own disk configuration and Archil repairs with verified disks

- **Status**: Proposed (would supersede in part ADR 26-11-02-180 §§1–2
  and §4's common volume and cache contract, ADR 26-11-03-782 §§1 and 3's
  rules tying every data disk to a listed VM and §§2 and 4's common upgrade
  gate, ADR 26-11-24-905 §5's replacement of leftover disks, and ADR
  26-11-28-860 §§1–3's common volume fields and upgrade gate)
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
Coordinate an amendment to Proposed ADR 26-12-07-520 §§1–2 to remove
its common cache methods and volume capability before implementing both
decisions. The server retires the pool agents' swapped-key access and upgrades or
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

For an already missing sandbox, only a discobox platform administrator
authorized to manage the affected provider account may request an audited
binding import. The server accepts evidence it previously recorded or
retrieves directly from the provider using its account credential. The
record must tie the original sandbox ID to the workspace mount and disk
ID. Match it against the durable box incarnation and verify the current
disk ID and provider scope before storing the binding. An uploaded record
or a name match cannot authorize adoption. If the provider has no such
history and the server recorded none, keep the disk and block repair.

An Archil member of a pool with a host cannot be repaired by attaching
a disk. Archil permits mounted sandboxes to reach its storage hosts,
which breaks ADR 26-12-01-532 §4's host-only boundary. Refuse before
provider mutation and suppress automatic remake, destroy and cleanup.
Apply the same protection when Reach refuses a disk-bearing member
whose sandbox still exists. Report that separate data recovery is
required. Workspace transfer to a member root is outside this decision.

The incident record in discobox#1953 establishes a surviving disk but
does not establish the pool's current host configuration or a historical
attachment ID. Delivery must check both against the affected placement.
This ADR provides reattachment for an eligible hostless placement with
verified ownership. A hosted placement or missing evidence leaves the
incident blocked for separate data recovery. Acceptance of the ADR
settles the repair design for vm#283. It does not establish that the
original box was recovered or close discobox#1953.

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

Persist repair intent before provider mutation and label the replacement
with that intent and a unique attempt identity. The account-side
authority gates all external calls naming the VM while the intent is
open, including Create, Destroy, Start, Commit, Upgrade, SetEgress,
Reach, token issuance, Attach and guest operations. Filter the pending
replacement from ordinary lookup and listing. Drain in-flight operations
and revoke outstanding guest access before mutation. Only the repair
executor can act on the pending replacement.

Serialize provider writes through one account-side executor for the
VM. Transfer ownership of the durable intent by compare-and-set with
a new attempt identity only after the previous executor is stopped
and its provider requests have drained or been reconciled. Lease
expiry alone cannot authorize takeover. If the server cannot establish
quiescence, leave the intent blocked. Archil has no conditional delete,
so checking a lease immediately before a provider call is insufficient.
Check intent ownership before each mutation and again before atomically
publishing replacement placement and closing the intent. Cleanup is
synchronous under this authority, with no deferred undo surviving its
release. It removes only the verified replacement and its tokens.
The retained disk never enters the rollback set.

After a lost response reconcile the exact replacement and disk IDs
against the intent before repeating any mutation. If a later executor
takes over a pending replacement, record that transfer before it can
act. Verify the mount and fence before committing placement. A failed
or blocked repair keeps the disk and never falls back to destroy or
fresh create.

Ordinary create refuses a pre-existing disk of the target name, even
when disk provisioning is disabled. Claim the sandbox before allocating
its disk so an interrupted disk-first create cannot leave a new orphan.
Record the create and its allocated disk ID in provider-owned lifecycle
state before making the VM available. Retry resumes the same create or
cleans up resources it can prove the attempt allocated. An ambiguous
allocation is held for reconciliation. A create never adopts a disk
by name or removes one whose ownership is unknown.

Before normal Destroy removes a sandbox, record its authorized disk
deletion by exact ID. Retry can finish that already-authorized deletion
if the sandbox is gone. Without a matching destruction intent, Destroy
of a disk-only name returns an actionable error and leaves the disk.
Neither automatic cleanup nor pool inventory is authorization to delete
such a disk.

Provide an explicit Archil disk decommission operation on the
account-side server for provider administrators and on the standalone
Archil CLI for operators with the account credential. Require the pool,
VM name, and expected disk ID, and check the ID and disk name in the
configured account and region under the lifecycle gate. Refuse if a
sandbox still uses the disk, or if a retained box or open repair still
claims it. The administrator must explicitly decommission that box
before deleting its disk. A disk left by an older interrupted create or
destroy can be removed by this operation when the administrator has
verified it is unclaimed. Audit the actor and exact ID and reconcile
interrupted deletion by that ID. A successful decommission frees the
name for fresh create.

Ship refusal and exact-ID deletion protection before enabling repair.
While retained disks or outstanding lifecycle intents exist, permit
rollback only to a version with those protections that understands the
persisted intents. Block older binaries from account writes until the
authority verifies that no retained disks or outstanding intents remain.
Rollback must never clear the records as a way to bypass this check.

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

The existing Archil mount layout and the protection against adopting a
disk by name still apply. Discobox needs provider repair support and
durable placement migration before enabling workspace preservation.

Implementation must test legacy settings and attachments, authenticated
evidence import, protocol skew, and a hosted member with a leftover disk.
Cover Start, Commit, Upgrade, Reach, policy changes and guest access
while repair is open. Inject lost responses and a stale executor during
handoff, cleanup and placement commit. Interrupt create at disk
allocation and destroy after sandbox deletion, then exercise retry and
explicit decommission. Test that rollback cannot admit a writer that
deletes retained disks. On real Archil verify the same disk ID and
workspace contents under the current fence after a failed repair and
retry, and verify that a hosted member retains its disk without
reattachment.

## Deferred

Settle the provider config key names for Docker and local drivers, the
repair wire shape, and the durable intent encoding during implementation.
Enable the Archil path only after a live check of the fence and mount
sequence and a test of lifecycle exclusion across a restart.
