# 26-12-04-517 — Install, View and caches are optional interfaces a driver implements only if it can

- **Status**: Proposed
- **Date**: 2026-12-04

## Context

Three ADRs made these required methods of `machine.Driver`, each answered by
`ErrUnsupported` (or no caches) on a driver without the capability:

- 26-11-02-180: `Caches`, `SaveCache` and `DeleteCache`.
- 26-11-11-746 §1: `View` and `ViewInstall`, replacing the optional
  `machine.Viewer`. It rejected keeping the optional interface because it
  went against `AGENTS.md`, and because a caller learned only by trying
  whether a driver opens a window.
- `Install` was required from the start. 26-11-03-868 kept `Commit` required
  "as `Install` does", and rejected an optional `machine.Committer`: a type
  assertion shows nothing in `disco-vm info`, and it would split what a
  driver can do between two places.

Since then, every remote driver has had to stub them. archil, boxd and
served stub all six methods, docker stubs `Install`, `View` and
`ViewInstall`, and a new remote driver (daytona, #263) has to write the same
stubs again. Only `local` implements all of them, and docker the cache
methods. None of them is behavior the system requires of every driver: each
belongs to a driver that runs VMs on this host.

## Decision

1. **`machine.Driver` loses `Install`, `View`, `ViewInstall`, `Caches`,
   `SaveCache` and `DeleteCache`.** They become three optional interfaces:
   `machine.Installer` (`Install`), `machine.Viewer` (`View`,
   `ViewInstall`) and `machine.Cacher` (`Caches`, `SaveCache`,
   `DeleteCache`). A driver that can never do one leaves it out. `local`
   implements all three and docker implements `Cacher`, each checked at
   compile time.
2. **`Capabilities` stays the one place a caller reads what a driver does.**
   `Install`, `View` and `VolumeCache` keep their meaning, and `disco-vm
   info` prints them as before. A driver that implements an interface still
   refuses, with `ErrUnsupported`, what its `Capabilities` does not list, as
   `local` does on a hypervisor without a window.
3. **The two places can't disagree unnoticed.** The conformance suite fails
   a driver that reports `Install`, `View` or `VolumeCache` without the
   interface.
4. **The engine finds each interface by type assertion.** Without one it
   answers as the stubs did: `ErrUnsupported`, or no caches.

`IssueKey`, `IssuedKeys`, `RevokeKey`, `Commit`, `Upgrade` and `Listen` stay
required: discobox calls the key methods and `Listen` on a
`machine.Driver`, boxd issues keys, and every remote driver commits or
answers its own `Listen`. `local.Hypervisor` keeps `View` and `ViewInstall`
(746 §1).

This supersedes in part 26-11-02-180 (its three required cache methods) and
26-11-11-746 §1 (`View` and `ViewInstall` on `machine.Driver`).

## Alternatives rejected

- **Keep them required (the current design).** It costs every remote driver
  six or three stubs that say nothing `Capabilities` doesn't already say.
  746 and 868's reasons are met here: `Capabilities` still answers up
  front, and the conformance suite keeps the two places in step.
- **Optional interfaces with no capability.** A caller outside the Go
  process would see nothing (868), and `local` would have to answer for its
  hypervisor at run time anyway.
- **A shared base type remote drivers embed for the stubs.** `AGENTS.md`
  rules out helper wrappers that only avoid touching call sites, and the
  stubs would still be on the core interface.

## Consequences

- A remote driver writes none of these methods.
- A type that wraps a `Driver` by embedding `machine.Driver` hides the
  interfaces unless it implements them too. Three tests here needed that
  (`noVolumes`, `noAcrossPools`, the fake's leak test).
- This goes against `AGENTS.md`'s rule on optional interfaces, read as
  covering every driver behavior. It holds only if the rule is read as this
  ADR reads it: these are not behaviors the system requires of every
  driver.
- discobox calls none of the six methods on a `machine.Driver`.
