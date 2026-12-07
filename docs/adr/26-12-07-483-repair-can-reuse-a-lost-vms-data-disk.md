# 26-12-07-483 — Repair can reuse a lost VM's data disk

- **Status**: Proposed
- **Date**: 2026-12-07

## Context

When Archil loses a sandbox and keeps its separate data disk, discobox
can repair the box by creating a new sandbox. Today that loses the
workspace. `remakeMachine` in discobox's
`pool-agent/sandboxruntime/machine.go` calls `removeMachine` before
`ensureInstance` and resets the recorded volume state after creation.
Archil's `Destroy` in `pkg/machine/archil/archil.go` can delete a disk
even when the sandbox is gone. If the disk reaches ordinary `Create`,
`makeDataDisk` replaces it, or `removeDataDisk` deletes it when no data
volume was requested.

ADR 26-11-24-905 §5 gives ordinary creates that behavior because a disk's
name alone cannot establish its ownership. The disk may be left over from
a destroy or belong to a racing create. §7 keeps disk-only remnants out of
VM listings. The owner chose to keep a lost sandbox's disk when the pool
agent tells the driver that the remade machine owns it.
[Owner decision on discobox-ai/discobox#1953](https://github.com/discobox-ai/discobox/issues/1953#issuecomment-7468796103)

## Decision

### 1. Recovery is an explicit create request

Carry a recovery request through `engine.CreateOptions`, the driver
seam, and the served driver protocol. It asserts that the target VM
already owns its separate data volume and requires that volume to be
reused. A capability advertises support for this request independently
of the ability to provision new data volumes. Reject unsupported
requests before mutating provider resources. A served peer that cannot
honor the request must refuse it before invoking an ordinary create.

The trusted pool agent makes the assertion under the box's lifecycle
lock, using the durable record for that box in that pool and evidence
that it previously owned the volume. Carry the opaque provider volume
identity when available. A legacy record without that identity can be
used only when ownership can be established from the existing record
and the pool's control of the name across the VM's lifetime, or has been
verified by an operator. A matching disk name or a pool setting alone
provides insufficient evidence. A caller cannot nominate an arbitrary
disk to attach to a different VM.

### 2. Archil recovers only the target VM's disk

For a VM whose sandbox is missing, use its normal pool-scoped data disk
name and check the disk's identity against the request when supplied.
Acquire the sandbox name and confirm the replacement is the VM its
labels name before mounting the disk or exposing the guest for use.
Honor the requested pool fence and service access policy before
starting the guest with the retained data. Apply ADR 26-11-28-860's
existing-volume rule even if `dataDisk` is off for new VMs.

Return an actionable error if the disk is missing, mismatched, or
cannot be attached, or if ownership is ambiguous. Keep the disk on
failure. Cleanup may remove only the resources created by this attempt.
Use the sandbox claim to exclude competing creates, and coordinate
recovery with destructive operations on the same pool and name so a
repair cannot adopt a disk being deleted. A losing create leaves the
winner's disk alone. On retry after a lost response, the pool agent may
accept an existing replacement only after confirming that it holds the
expected volume and fence.

This supersedes ADR 26-11-24-905 §5's replacement rule for an explicitly
recovered volume. Ordinary create and destroy retain their existing
semantics. A disk by itself remains absent from VM listings under §7.

### 3. Repair preserves the volume through the whole operation

When the recorded box owns a separate volume and its provider sandbox
is missing, select recovery before any destructive removal. Use the
normal replacement root and the pool's current settings. Record the
replacement instance and keep the volume ownership and data-placement
state so bootstrap and later upgrades continue to use the retained
workspace. A failed or unsupported recovery must surface as a repair
error without falling back to a fresh create or destroy. Boxes with
data only on a lost root have no separate volume to recover.

## Alternatives rejected

- **Reattach on every same-name create.** It would let a newly created
  VM read an older VM's data and cannot distinguish a racing create's
  disk from the lost VM's disk.
- **List the disk as a VM and finish an upgrade.** A disk cannot hold a
  sandbox fence. Presenting it as a VM put repair behind a check it
  could never pass and conflated a missing sandbox with an upgrade.
- **Keep fresh repair as the only path.** It restores service at the
  cost of the workspace even while the provider still holds the data.

## Consequences

- The pool agent owns the recovery decision and the driver owns provider
  identity, claiming, attachment and cleanup. The engine needs no
  persistent state or Archil-specific branching.
- The implementation must cover ordinary create, failed and retried
  recovery, competing lifecycle operations, legacy ownership evidence,
  and recovery with `dataDisk` off. A live Archil check must show a
  missing sandbox repaired under the pool fence with the same disk ID
  and readable workspace contents.
- discobox must adopt the recovery contract before its repair path
  preserves a lost sandbox's volume.

## Deferred

- Settle field names, error types, durable identity encoding and the
  provider coordination mechanism during implementation. Before
  enabling recovery, demonstrate that competing create and destroy
  operations cannot consume or delete the disk during a claimed repair.
