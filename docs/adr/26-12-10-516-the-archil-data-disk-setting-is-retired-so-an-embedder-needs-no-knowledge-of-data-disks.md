# 26-12-10-516 — The archil data disk setting is retired, so an embedder needs no knowledge of data disks

- **Status**: Accepted (supersedes in part ADR 26-12-09-454 and ADR
  26-12-09-169: their refusal of an Archil configuration that has `dataDisk`)
- **Date**: 2026-12-10

Accepted with #331, which carries its implementation (the owner chose the fast
track for #326, 2026-12-11).

## Context

ADR 26-12-09-169 removed the `dataDisk` setting and refused a configuration
that still had it, and ADR 26-12-09-454 kept it refused when it let an
existing VM with a data disk keep working. An embedder such as discobox
stores a provider's driver object and opens the driver with it, so every pool
made with the key fails to open until the embedder rewrites its stored rows.
A driver's fields can't change while it has pools, so an owner can't remove
the key either. The owner decided that data disks are disco-vm's business and
an embedder knows nothing of them (discobox-ai/discobox#2366).

## Decision

`dataDisk` is a retired field with no replacement: a configuration that has
it, `true` or `false`, opens as one without it, with a warning. The command
line reads `ARCHIL_DATA_DISK` the same way and has no flag for it. A new VM
has no data disk whatever the key says, and nothing in an instance, a
capability, or the engine says whether a VM has one.

The removed storage settings of other drivers stay refused.

## Alternatives rejected

- Keep `dataDisk` removed and have each embedder drop it. Every embedder would
  need to know about data disks, and rewrite stored configuration, for a
  setting that no longer does anything.

## Consequences

An embedder updates without moving data or rewriting a stored configuration.
A person who still sets `dataDisk`, expecting a disk, gets a warning rather
than an error.
