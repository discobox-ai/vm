# 26-12-08-286 — Revoke one listener credential by its handle

- **Status**: Accepted (its revoke of a pool member's credential on its host withdrawn by vm#350, with the pool host design; a credential revocable alone by its handle superseded for Boat by [26-12-08-916](26-12-08-916-a-boat-vm-is-a-sandbox-its-labels-name-and-its-guest-is-reached-over-ssh.md) §8)
- **Date**: 2026-12-08
- Accepted with #287

## Context

`Driver.Service` and `Driver.Reach` mint a credential for a VM's listener
(`machine.Credential`) and return no handle to revoke it. Archil can delete
one port token, but the driver uses that only to clean up after itself, and
destroying a VM revokes every token of its sandbox.

That is not enough for a caller that holds a credential per build (vm#286,
discobox-ai/discobox#2184). A pool member's credential is minted by `Reach`
on the *host's* sandbox, so committing or destroying the member leaves it
honored until it expires, 24 hours (`tokenLife`). Revoking all of the host's
tokens would also cut the running sandboxes the host serves. Archil lists a
token's ID, port and times, nothing that names who it was minted for, and the
driver keeps no state, so the caller has to hold the handle.

## Decision

1. `machine.Credential` gains `ID`, a non-secret handle that Archil sets on
   every credential `Service` and `Reach` mint: the sandbox the token is on
   and the token's own ID, `<sandbox>:<token>`. A caller may log it and keep
   it past a restart.
2. `machine.Driver` gains a required `RevokeCredential(ctx, id)`. It takes
   the handle alone, never an instance, so it works after the VM was
   committed or destroyed and for a member's credential on its host. It is
   idempotent: a token, sandbox, or VM already gone is not an error. A handle
   that is malformed, or names a sandbox that is neither the pool's nor the
   pool's host, is refused. A token Archil no longer lists reads as already
   revoked, so a mistyped token ID of a real sandbox is not told from an
   expired one. A driver whose `Capabilities.URLs.Credential` is
   unset mints none and returns `ErrUnsupported`, as boxd, docker, and the
   local drivers do.
3. The engine exposes it (`Engine.RevokeCredential`), and `served` carries
   it as the allow-listed op `revoke-credential`, `DELETE /v1/credentials/{id}`,
   which a server grants beside `service` or `reach`. The driver refuses a
   handle of another pool's sandbox, but within the pool and its host the
   handle alone is the authority: a client allowed the op that knows a handle
   can revoke it, including the host's own listener token. Handles are not
   secret and not discoverable by a guest; a deployment that must keep a
   member from revoking withholds the op from it. Scoping a handle to the
   instance it was minted for was rejected (below).
4. Token life stays 24 hours. #206 asked for a caller-chosen life and was
   withdrawn (no token-life option in disco-vm), so this adds revocation only.
5. `machinetest` checks that a credential carries an ID, that IDs differ, that
   revoking twice agrees, and that a revoked credential is refused; and that
   a driver with no credential returns `ErrUnsupported`.

## Alternatives rejected

A revoke that takes the instance (`RevokeCredentials(inst)`) fails for a
member's credential, which is on the host, and once the VM is gone. Revoking
every token of a sandbox cannot retire one build, since the host's listener
serves running sandboxes too.

A token life chosen by the caller was rejected by the owner (#206) and leaves
a credential live until it expires, so it cannot require a revoke.

Checking the handle against one instance's sandbox cannot cover a member's
credential, which is on the host, nor a VM already gone; it would also need
the caller to name an instance, which revoking by handle is meant to
avoid.

Having the driver record who each token was minted for needs state the driver
does not keep, and Archil has nowhere to put it.

## Consequences

Every driver implements one more method. A caller can mint a credential per
build, keep its ID on the trusted side, and revoke it before publishing the
image, also after an interruption.

A credential minted when the caller dies before it records the ID can only
expire. Revoking by handle cannot close that gap; a caller that must close it
mints, saves the ID, and only then hands the token on.

Expiry and, so far as known, revoke do not cut a connection already open:
Archil's behaviour here has not been checked against Archil itself. A caller
that needs open connections gone stops the guest's listener as well.

## Deferred

Daytona revokes no single header token (ADR 26-12-04-945). A driver for it
returns an ID only where it can revoke that credential alone, and
`ErrUnsupported` from `RevokeCredential` where it cannot, which a caller
reads as "this credential only expires". Revisit when Daytona lands.
