# 26-12-08-279 — Lease Archil guest processes to their clients

- **Status**: Accepted
- **Date**: 2026-12-08
- Accepted with #280

## Context

Archil's process API lets a process survive a disconnected WebSocket.
In vm#279 a client restart left a copy-in tar waiting indefinitely for
stdin held open by Archil's supervisor. The driver's explicit kill needs
a live client.

## Decision

Wrap exec and both copy directions in a guest-side watchdog. Its lease
lives in an unlinked file held open by the wrapper. The client learns
the wrapper PID from its initial output and renews the file through a
separate process API call, after checking the original WebSocket with
a ping. During output backpressure the socket reader cannot receive a
pong. If the ping times out during backpressure, the live client renews
through the control connection alone until the reader makes progress.
A silent partition of just the original socket is ambiguous while the
caller keeps that reader blocked. A random token identifies the open file across PID reuse.
This leaves both process data streams and stdin EOF available to their
existing protocols.

The watchdog checks for a changed modification time every 15 seconds
and kills its own process group after six consecutive checks without
observing a renewal, within 105 seconds of the last renewal while the
guest is running. The client attempts a renewal every 15 seconds while the
connection is usable. A command can run indefinitely with a healthy lease.
Normal completion stops the watchdog, and explicit close still asks
Archil for immediate group teardown. Driver bootstrap and shutdown
commands retain their separate lifetime.

## Alternatives rejected

Archil's SDK documents disconnect as leaving the process running.
A provider-owned attachment lease would remove the extra command and
guest watchdog if Archil offers one with bounded expiry.

Timing out tar's input misses copy-out and exec, and would also abort
healthy copies during pauses in the producer. Looking for stale processes
on a later attach depends on someone reconnecting and knowing which
previous client died.

## Consequences

Each live guest command needs a wrapper, a watchdog, and periodic
process API connections. Archil must admit short renewal commands within
the lease window. A sandbox that keeps all attached exec slots occupied,
or loses the control plane or command socket for the window, can lose
otherwise healthy commands. A paused
sandbox can run its watchdog only when resumed. A killed copy can leave
a partially written destination. Processes deliberately detached into a
different process group are outside the watchdog's group, as with
Archil's explicit process kill.
