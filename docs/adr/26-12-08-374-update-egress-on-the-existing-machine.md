# 26-12-08-374 — Update egress on the existing machine

- **Status**: Superseded by [26-12-17-180](26-12-17-180-an-instances-egress-is-open-or-reaches-one-instance-and-allowlists-networks-and-forwards-leave-the-seam.md) (its pool member and pool host parts were withdrawn before that by vm#350, with the pool host design)
- **Date**: 2026-12-08
- Accepted with #282

## Context

After an Archil pool host is replaced, its members still allow the old
host's edge hostname. Recreating a member can discard its root files.
ADR 26-10-29-129 deferred an in-place update until a caller needed it.
discobox-ai/discobox#2173 needs it now.

## Decision

Require `Driver.SetEgress` to replace an existing instance's fence and read
it back from the provider. An empty allowlist denies all external egress.
The operation takes an explicit fence and cannot remove fencing. Drivers
without update support return `ErrUnsupported`.

Address the existing provider ID after resolving it within the driver's pool.
Change only the fence. Archil keeps ingress, provider mount rules, and
unrelated deny rules. It requires an already running sandbox and returns a
state error for stopped or paused sandboxes. Boxd uses its dedicated allowlist
API and keeps its existing DNS capability limits.

Archil pool members can be re-fenced to their current pool host alone, with
DNS closed, ingress off, and no data volume. The caller is responsible for
deciding whether the old hostname belonged to that pool. Boxd members may
only be fenced to deny all external egress. Served drivers require a separate
operation grant and check the instance identity after a pool-scoped lookup.

## Alternatives rejected

Recreating or upgrading the VM can replace its root and change its identity.
Starting a stopped Archil sandbox to apply the policy would run guest
processes under the old fence and change its power state. Deferring the
write to start would need durable pending policy and would leave the caller
without provider verification when the operation returns.

## Consequences

A caller can rotate the fence in place. A failed write or read-back leaves
the provider's current policy to be checked before the caller proceeds.
The API does not roll back a write whose outcome is uncertain. Archil
callers must coordinate policy changes with any out-of-band network writes
because the provider replaces a policy without compare-and-set.
