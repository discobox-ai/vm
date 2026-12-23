# 26-12-22-165 — A list of VMs reports no egress fence, and only a lookup of one VM does

- **Status**: Accepted (narrows
  [26-12-17-180](26-12-17-180-an-instances-egress-is-open-or-reaches-one-instance-and-allowlists-networks-and-forwards-leave-the-seam.md)
  §1, which says that `Instance.Egress` is nil for an open instance: that
  is true of an `Instance` from every driver method but `Instances`)
- **Date**: 2026-12-22
- Accepted by merging #407, 2026-12-23

## Context

A fence is the limit a driver puts on what a VM can reach. `Instance.Egress`
reports it, and nil means that the VM has no fence
(`pkg/machine/machine.go`). `Driver.Instance` looks up one VM by name, and
`Driver.Instances` lists every VM of a pool. Both fill in `Egress` today.

On Archil and Daytona, the listing of sandboxes does not include their
network policies. Both drivers request `/network` for each VM, one after
another, in the function that `Instance` and `Instances` share (`instances`
in `pkg/machine/archil/archil.go` and `pkg/machine/daytona/daytona.go`). If
one request fails with anything but a 404, the whole list fails. If one
request hangs, the list waits until the caller's context ends, or for the
driver's own limit: 5 minutes on Archil and 2 minutes on Daytona. The time
to list also grows with the number of VMs. The triage of #402 reproduced
both failures against the fake Archil API.

discobox lists a pool's VMs to report the state of its boxes. One VM whose
policy cannot be read therefore hides the state of every box in the pool.

No caller of a list needs the fences:

- discobox's pool agent lists in `readSandboxes`, `reapOrphanMachines`, and
  `sweepSnapshots`. None of them reads `Egress` (discobox at `ecf122019`).
- `disco-vm ls` does not print the fence.
- `Engine.Get` lists to find a VM by its ID, or by the start of its ID. It
  returns the VM from the list, and `disco-vm inspect` prints that VM's
  `Egress`. `Engine.Get` needs the fence of the one VM it finds.

discobox does check a box's fence before it uses the box. It checks the VM
that `Driver.Instance` returns (`ensureInstance` in
`pool-agent/sandboxruntime/machine.go`).

PR #404 implements ADR 26-12-17-180. At `0220272d`, its boxd driver decides
what to do at boot from the `Egress` of the `Instance` the caller passes
(`boot` in `pkg/machine/boxd/boxd.go`). For a fenced VM, it puts the target
on the fence's network. For a VM whose create stopped before its fence was
set, it refuses the boot. With a nil `Egress`, it does neither.

## Decision

### 1. `Instances` never reports a fence

`Instances` leaves `Egress` nil on every VM, on every driver. Its contract in
`pkg/machine/machine.go` says so, and says that this nil does not mean the VM
is open. The comment on `Instance.Egress` says the same.

The rule includes drivers that could report the fence with no extra request:
boxd, vz, libkrun, hcs, and fake. A caller then gets the same answer from
every driver.

`Instances` makes no request to read a fence. On Archil and Daytona, the
request to `/network` for each VM goes away.

### 2. `Instance` reports the fence or fails

`Instance` still reads the fence. If it cannot read the fence, it returns an
error, and not a VM with a nil `Egress`.

Archil has one known exception. When `/network` answers 404, Archil's
`Instance` returns the VM with a nil `Egress`, which a caller reads as open.
This ADR does not change that. The contract in `pkg/machine/machine.go` names
the exception, so that it does not promise more than Archil does. Daytona has
no such exception: on a 404, its `Instance` returns `ErrNotFound`.

boxd's `Instance` searches the list when boxd does not find a machine by
name. That search must keep the fence, so it cannot use the result of the
public `Instances`.

### 3. `Engine.Get` reads the VM it finds again

When `Engine.Get` finds a VM by ID in the list, it calls `Instance` with that
VM's name and returns the result. If no VM has that name any more, or the VM
of that name now has another ID, `Engine.Get` returns `ErrNotFound`, because
the VM the caller asked for is gone. A lookup by name does not change.

An interrupted install is the exception: `Engine.Get` returns the entry from
the list and does not call `Instance`. On hcs, vz, and fake, a later VM may
have taken the install's name, and then only its ID reaches it, to remove it.
The entry's `Egress` is nil because it came from a list. That nil does not
mean that the entry is open.

`Engine.List` returns what `Instances` returns, and its comment says that the
fences are left out.

### 4. A driver does not act on the `Egress` of an `Instance` it is given

A driver method that takes an `Instance` and needs its fence reads the fence
from the provider or from the driver's own record. It does not use the
`Egress` field the caller passed. A caller may pass a VM from a list to
`Start`, and a nil there must not skip a fence check.

boxd's boot in #404 has to change to follow this rule. How it reads the
fence is left to implementation.

### 5. Conformance

`machinetest` checks, on every driver that can fence a VM, that a fenced VM
is listed with a nil `Egress`, and that `Instance` reports its fence.

Tests against the fake Archil and Daytona APIs check that, while one VM's
`/network` request fails or hangs, `Instances` returns every VM promptly and
`Instance` of that VM fails. A test of the engine checks that a fenced VM
found by its ID is returned with its fence. A test against the fake boxd API
checks that starting a listed VM applies the same fence checks as starting
one from `Instance`.

## Alternatives rejected

- **Let the caller ask for a list without fences**, with an option or a
  second method. No caller wants the list with fences, so that list would be
  kept, with this defect, for nobody. Every driver and the served protocol
  would carry both.
- **List the fences, and mark each one that could not be read.** The list
  would still make a request for each VM. It would need a short time limit on
  each request, and one hanging VM would delay every list by that limit.
  Every caller would also have to check the mark before it trusted a nil.
- **Make the requests in parallel.** The list would be faster, but one
  request that hangs or fails would still fail it.
- **Return a type with no `Egress` field from `Instances`.** The compiler
  would then stop a caller from reading a fence that is not there. But
  callers pass listed VMs to `State`, `Start`, and `Destroy`, which take an
  `Instance`. Each caller would have to convert the listed VM to an
  `Instance`, and its `Egress` would again be nil. Section 4 removes the
  dangerous use of that nil without a second type.
- **Leave the fence out only on Archil and Daytona.** The field's meaning
  would depend on the driver. Code tested on fake or boxd would read a
  fenced Archil VM as open.
- **Require a caller to look a VM up again before it starts it**, in place of
  section 4. A caller that forgot would start a boxd VM without its fence
  checks, and nothing would report it.

## Consequences

- One VM whose `/network` request fails or hangs no longer fails the list on
  Archil or Daytona.
- A nil `Egress` has two meanings, and the type does not tell them apart. A
  caller that must know a VM's fence calls `Instance`.
- On Archil, a nil `Egress` from `Instance` can still be wrong. If `/network`
  answers 404, a fenced VM reads as open (section 2).
- `Engine.Get` by ID makes one more lookup. It fails when that VM's fence
  cannot be read, as a lookup by name does.
- boxd may make one more request at each boot, to read the fence itself.
- This change does not alter the Go types or the served wire format, and
  discobox needs no code change for it. But the change is built on #404, which
  removes API that discobox uses, such as `machine.EgressAllow` and
  `Capabilities.Networks`. discobox therefore gets this change only together
  with its move to #404's API.
- The code changes on top of #404, which rewrites the same functions and
  changes the type of `Egress`. The change also adds a note to the status of
  ADR 26-12-17-180 that points here.
- `docs/drivers/archil.md`, which says that `Instances` lists each VM's
  fence, changes with the code.

## Deferred

- **Daytona's other request for each VM.** Daytona's listing can show a
  sandbox that was already deleted, so the driver reads each listed sandbox
  again by its ID, 8 at a time (`listed` in
  `pkg/machine/daytona/daytona.go`). One of those reads that fails or hangs
  still fails the list. Revisit this when such a read is seen to fail a
  pool's list, or when Daytona's listing stops showing deleted sandboxes.
