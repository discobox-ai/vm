# 26-12-07-276 — Use pools to recover provider resources

- **Status**: Accepted
- **Date**: 2026-12-07
- Accepted with #277

## Context

An interrupted run can lose its server state. Its provider may still hold a
machine and a pending snapshot of the same VM, an Archil replacement
sandbox, or a data disk created before its sandbox. Logical VM listings
can combine or omit those records.

## Decision

The embedder assigns a dedicated ordinary pool ID and keeps it stable
across runs that need to recover each other's resources. The pool ID stays
in the runner's configuration outside transient server state. Runs sharing
a pool coordinate teardown and can use distinct VM names when needed.

Boxd and Archil expose `PoolResources` on their concrete drivers. It lists
provider records for the configured pool and region using the existing
pool names and labels. Boxd lists machines and snapshots independently.
Archil returns each pool-labeled sandbox and each pool-named data disk.
Each record carries its kind, provider ID and name, logical VM name, and
status when available. The embedder queries each configured region.

The embedder uses Boxd's existing `IssuedKeys` and `RevokeKey` with an
account credential that can manage keys. Key inventory is account-level
and independent of regional resource inventory. The embedder uses
`Destroy` for the corresponding pool and VM name, preferring a snapshot
record when Boxd returns both kinds for one name. It reads the pool again
to confirm cleanup, and waits for in-progress deletions to settle.

## Alternatives rejected

A separate validation namespace duplicates the pool's ownership role and
requires a new convention in every provider. A manifest kept in transient
server state disappears in the failure this needs to recover from.
Extending the logical VM list to return multiple records for one name
would change the meaning of that list for its existing callers.

## Consequences

The runner must retain the configured pool ID and region list. Providers
keep the same names and labels for all pools, and the driver keeps no
additional state.
