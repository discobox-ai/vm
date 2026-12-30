# Architecture Decision Records

Nygard-style ADRs: the decision, its context, and the alternatives rejected.
Follow `template.md` and the `repostd` skill.

- Write one only when a plausible alternative was rejected for a non-obvious
  reason, or something was deferred with a condition for revisiting it.
- Land it as `Proposed` before implementation; flipping it to `Accepted` is
  the decision gate.
- Amend while nothing has shipped against it; supersede after.
- ADRs are history. `DESIGN.md` is current state.

## Index

The index is printed from the ADR files, never kept in a file:
`repocheck adr` (`go tool repocheck adr` in a Go repo) prints every ADR's ID,
title and status, and `repocheck adr -status proposed` only those whose
status starts so. Never add an index table or a list of ADRs here: every
ADR pull request would add a line to it, and each one merged would leave
every other open one conflicting.
