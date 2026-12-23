# 26-12-23-657 — boxd's own refusal of a create for the org's VM limit is `ErrCapacity`, whether or not the limit can be read

- **Status**: Proposed (would supersede in part, since it has shipped:
  26-11-15-274 §3's second read of the limit as the only way to know that a
  create was rejected for a full org, and its rejection of matching boxd's
  code or message)
- **Date**: 2026-12-23

## Context

boxd limits how many machines an org may have. It rejects `CreateVm` and
`CreateVmFromSnapshot` when the org is at the limit. A disco-vm driver must
report that rejection as `machine.ErrCapacity`, so a caller can tell a full
org from any other failure.

ADR 26-11-15-274 §3 decided how the boxd driver recognizes the rejection.
boxd documents no gRPC code or message for it. So after any rejected create,
the driver reads the org's limit again with `GetOrgMachineLimit`. It returns
`ErrCapacity` only if the machine count, `vm_count`, has reached the limit,
`max_vms`. The ADR rejected matching the code or the message because neither
was documented. `atLimit` in `pkg/machine/boxd/account.go` implements this.

A full org can get a plain error instead of `ErrCapacity`:

- A credential that may not read the limit gets `PermissionDenied` or
  `Unimplemented` from `GetOrgMachineLimit`. The driver then treats the org
  as not full.
- Any other failure of the second read has the same result.
- A machine destroyed between the rejected create and the second read lowers
  the count below the limit.

What boxd answers is now known from two reports on issue #428:

- discobox-ai/discobox#2868 reports a create rejected with
  `code = ResourceExhausted`, `Org VM limit reached (100/100)`.
- On 2026-12-23 in `nyc`, with a `member` key, boxd rejected four creates
  with `code = ResourceExhausted`,
  `Org VM limit reached (100/100). Destroy an org VM first.` Three were
  `CreateVm` and one was `CreateVmFromSnapshot`. None became `ErrCapacity`.

The same key could read the limit: `disco-vm info`, run in `fra` a few
minutes after the first rejections, reported 100. So an unreadable limit does
not explain the 2026-12-23 failures. The second read after each rejection
either failed or counted fewer than 100 machines. The report did not record
which.

boxd still documents neither the code nor the message.

## Decision

1. **A create that boxd rejects with code `ResourceExhausted` and a message
   containing `VM limit reached` is `machine.ErrCapacity`.** Both must
   match. This applies to `CreateVm` and to `CreateVmFromSnapshot`.
2. **A matching rejection decides alone.** The second read of the limit
   cannot turn it back into a plain error, whether the read fails, returns no
   limit, or counts fewer machines than the limit.
3. **The second read only adds detail to a matching rejection's error.** When
   it answers, the error names the org and its machine count. When it does
   not, the error has neither. The error must not call a count below the
   limit the limit. It keeps boxd's own error in both cases. The second read
   also updates the `MaxMachines` the driver keeps, as it does today.
4. **A rejection that does not match is handled as ADR 26-11-15-274 §3 says.**
   The driver reads the limit again, and returns `ErrCapacity` when
   `vm_count` has reached `max_vms`. If boxd rewords its message, the driver
   behaves as it does today.
5. **The fake boxd API answers what boxd answered**: `ResourceExhausted` with
   `Org VM limit reached (N/M). Destroy an org VM first.` Tests cover a
   rejected create for each of these:
   - The limit cannot be read.
   - The second read counts one machine below the limit.
   - boxd answers `ResourceExhausted` with other text, on an org below its
     limit. The result is not `ErrCapacity`.
   - boxd answers a rejection that does not match, on an org at its limit,
     with the limit readable. The result is `ErrCapacity`.

The rest of ADR 26-11-15-274 stands, including `MaxMachines`, when `Check`
reads the limit, and a credential that may not read the limit having no cap.

No new run against a full org on boxd is required to deliver this. The
rejections recorded above are the evidence.

## Alternatives rejected

- **Only reading the limit again, as today.** boxd rejected real creates for
  the limit, and the driver reported none of them as `ErrCapacity`.
- **Letting the second read overrule a matching rejection.** The read
  describes the org at a later moment, after other members may have
  destroyed a machine. boxd's rejection describes the create that failed.
- **Matching the code `ResourceExhausted` alone.** It would survive a
  reworded message. But gRPC and boxd may use the code for other limits, and
  a caller would then be told to destroy a VM when that would not help.
- **Dropping the second read.** boxd documents neither the code nor the
  message, so it may change either without notice. The second read can then
  still recognize a full org, when it succeeds and counts the org at its
  limit.

## Consequences

- A create on a full org is `ErrCapacity` even with a credential that may not
  read the limit.
- The error for a full org may name no org and no count. boxd's own message,
  which the error keeps, has given both numbers.
- If boxd rewords the message, the driver again depends on the second read.
  A full org then gets a plain error whenever that read fails or counts fewer
  machines than the limit, with any credential. The 2026-12-23 rejections
  show that this happens with a readable limit. No test against the fake API
  can detect a rewording.
- The implementation updates
  [the boxd driver doc](../drivers/boxd.md) and
  `pkg/machine/boxd/DESIGN.md`, which both say boxd documents no code and
  describe the second read as the only check. It also adds this ADR to the
  status of ADR 26-11-15-274.
