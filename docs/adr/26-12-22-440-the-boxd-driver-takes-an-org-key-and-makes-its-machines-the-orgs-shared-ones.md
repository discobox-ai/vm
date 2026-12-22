# 26-12-22-440 — The boxd driver takes an org key, and makes its machines the org's shared ones

- **Status**: Accepted (supersedes in part, since both have shipped:
  26-10-24-562 §3, boxd always reporting that it issues `member` keys, and
  its rejection of an `org` key; and 26-11-15-274 §5, `Check` refusing every
  boxd credential whose secrets it has not checked)
- **Date**: 2026-12-22

Accepted by merging #406, 2026-12-22.

## Context

boxd has two kinds of API key. Both are fenced to one org.

- **A `member` key** acts as the person who made it. The driver requires this
  kind today. Its machines are private to that person.
- **An `org` key** belongs to no person. Only an org admin can make one, and
  it keeps working after that admin leaves. It reaches only the org's shared
  machines, which every member of the org can open a shell on.

Darren asked for `org` keys to work, because a `member` key can make only
personal machines (#405).

At `5e31920` an `org` key fails `Check`, and could not make a usable machine
if it passed:

- `Check` lists the org's secrets (`pkg/machine/boxd/account.go:70`). boxd
  answers an `org` key `PermissionDenied`, "env/secret operations need a member
  credential" (discobox-ai/discobox#2644, against boxd, 2026-12-17 to 19).
  The calls `Check` makes before that one, `Whoami` first, did not fail.
- `Create` never sets `CreateVm`'s `shared` field. Our copy of boxd's proto
  does not have it.

Issue #405 proposed reading the key's kind from boxd's key listing. That
cannot work. boxd answers `ListApiKeys` only for a `boxd login` session, and
refuses it to every API key.

boxd's documentation (docs.boxd.sh, read 2026-12-22) says this about shared
machines:

- `CreateVm` takes `shared`. `CreateVmFromSnapshot` has no such field, and a
  machine made from a snapshot is private to its creator. The documentation
  does not say what a restore by an `org` key makes. It does say that a fork
  by an `org` key is always shared.
- A snapshot of a shared machine is visible to the whole org.
- `GetVm`'s `org` field names the org a machine is shared with, and is empty
  for a private machine.
- An org's secrets of scope `shared` and `all` reach its shared machines.
  `shared` is the default scope.

A program on a boxd machine can also use that machine's own token. On a shared
machine the token is limited to the org's shared machines, like an `org` key,
and boxd refused it `Whoami`, snapshots, and egress allowlists
(discobox-ai/discobox#1090, 2026-11-13). An `org` API key is a different
credential: boxd did not refuse it `Whoami`. Nobody has yet tried snapshots or
egress allowlists with one.

## Decision

1. **The driver learns the kind from the secrets listing.** There is no
   setting for it. boxd documents that a `member` key may list secrets and an
   `org` key may not, and `Check` already makes the call.
   - `ListVars` succeeds: the credential is a `member` one. A `boxd login`
     token counts as `member`.
   - `ListVars` answers `PermissionDenied`: the credential is an `org` one.
   - Any other error leaves the kind unknown, and the operation fails with
     that error. An outage or a revoked key is never read as a kind.
   - boxd puts the kind in a machine token's `scope_kind` claim. If the token
     in use has that claim and it disagrees with the listing, the operation
     fails. The driver does not depend on the claim, which boxd does not
     document.

   The driver remembers the kind for the key it read it with, and reads it
   again when the key changes. `Create` and the key operations need the kind,
   so they read it themselves if `Check` has not run. Error messages say which
   kind of key the driver found.
2. **With an `org` key, every machine is shared.** `Create` sets `shared` on
   `CreateVm`. After a fresh create or a restore, the driver reads `GetVm`'s
   `org`. If the machine is not shared, `Create` destroys it and fails. The
   driver never calls `ShareVm` or `UnshareVm`. Listing, starting, stopping,
   and destroying work as they do today, on the machines whose names carry the
   pool's prefix.
3. **With a `member` key, nothing changes.** Machines stay private, and `Check`
   still refuses a key whose host-bound secrets reach them.
4. **With an `org` key, no key is issued.** `Capabilities.Keys` is `KeysNone`,
   and `IssueKey`, `IssuedKeys`, and `RevokeKey` return `ErrCannotIssue`.
   `Capabilities` makes no calls, so it reports a `member` key's values until
   the kind is known. A caller runs `Check` first, as it already must for
   `MaxMachines`.
5. **With an `org` key, `Check` passes without checking secrets.** boxd lets a
   machine reach the hosts of a host-bound secret in its scope, whatever its
   egress allowlist says. The driver cannot see whether an org has one. The
   key's description and `docs/drivers/boxd.md` say that the org must hold no
   host-bound secret of scope `all` or `shared`, and that disco-vm cannot
   check it. The owner chose this on 2026-12-22: "in boxd we should not have
   any host bound secrets".
6. **Commit, egress fences, and networks are reported with an `org` key only
   if a run against boxd shows they work.** The run is the first step of the
   implementation. It uses an `org` API key, in the home region and in one
   other region.

   | Operation | If boxd refuses it to an `org` key |
   |---|---|
   | `CreateVm` with `shared`, list, get, exec, start, stop, resize, delete, and the idle timer and proxy calls `Create` makes | The driver cannot support `org` keys as decided here. This ADR is revised. |
   | `CreateSnapshot`, or a restore that is shared | `Capabilities.Commit` is false. |
   | `SuspendVm` | `Capabilities.Pause` is false. |
   | `SetVmEgressAllow` | `Capabilities.Egress` is empty. |
   | `networks` on `CreateVm`, or `SetVmNetworks` | `Capabilities.Networks` is false. |
   | `GetOrgMachineLimit` | `MaxMachines` is unset, as today for a refused read. |

   An operation reported as missing returns `ErrUnsupported`, as on any other
   driver. The results go in `docs/drivers/boxd.md`, and the fake API answers
   an `org` key the way boxd did.
7. **`Capabilities.InMachine` says whether a machine this driver makes can run
   the driver on its own token.** It is a new required field. It is true for
   boxd with a `member` key, and false for boxd with an `org` key and for every
   other driver. `Definition.InMachine` only says that the driver has such a
   setting, which does not depend on the key. A shared machine's own token is
   still refused by `Check`, at `Whoami`.
8. **A pool keeps the kind of key it was made with.** An `org` key cannot see
   private machines, so a pool switched to one looks empty while its old
   machines still exist and are still billed. The driver keeps no state (ADR
   26-10-23-417) and cannot detect this. The documentation says to destroy the
   pool's VMs before switching, or to make a new pool.

## Alternatives rejected

- **A setting that names the key's kind.** It can disagree with the key, and
  the owner asked for the driver to tell from the key.
- **Trying `CreateVm` as private and reading the refusal.** boxd does not
  document that it refuses. It may make a shared machine without saying so.
- **Matching the text of boxd's error message.** boxd can reword it. The
  status code of a call that is documented to differ is enough.
- **Making a private machine, then sharing it.** Only a machine's owner can
  share it, and an `org` key owns none.
- **Making shared machines with a `member` key.** It would give the org's
  members access to the machines, but the pool would still stop working when
  the person who made the key leaves the org.
- **Refusing an `org` key because its secrets cannot be checked.** boxd refuses
  the listing to every `org` key, so none would ever work.
- **Reporting no egress fence with an `org` key.** discobox requires a fence
  for its sandboxes, so no discobox pool could use one.
- **A setting in which an admin states that the org has no such secret.** The
  exposure is the same, and the statement goes stale as soon as a member adds
  a secret.

## Consequences

- **Every member of the boxd org can open a shell on every machine**, discobox
  sandboxes and the credentials in them included. The owner accepted this
  on #405 (2026-12-22): "The org should be trusted and managed properly by the
  discobox admin/user". The documentation recommends an org used for nothing else,
  whose members are all trusted with every sandbox.
- **A fenced machine may reach more than its fence allows** if a member adds a
  host-bound secret of scope `all` or `shared`. Nothing in disco-vm reports it.
- **An `org` key reaches every shared machine in the org**, other pools'
  included. The pool's name prefix keeps pools apart by convention only, as
  with a `member` key.
- **discobox needs its own change before its boxd pools can use an `org`
  key.** Its pool machine runs the driver on the machine's own token
  (discobox ADR 26-11-11-080 §9), and a shared machine's token cannot fence
  or commit. When `Capabilities.InMachine` is false, the pool machine needs
  another credential. That ADR already describes one: a stand-in key, which the
  pool's proxy replaces with the real key at boxd's token exchange. discobox
  also requires fences and networks, so its pools depend on §6's run.
- `machinetest` and the fake API run with both kinds of key. The proof table in
  `DESIGN.md` gains the `org` key's rows, marked with what §6's run showed.
- The served driver's capabilities carry the new `InMachine` field.
- ADR 26-12-17-180 would replace the egress and network parts of the driver
  interface. If it ships first, §6's egress and networks rows become one: with
  an `org` key, boxd reports a fence to one instance only if the run shows it
  holds.

## Deferred

- **Checking an org's secrets with an `org` key.** Revisit if boxd lets an `org`
  key list secret names and hosts, or reports on a machine which hosts its
  secrets admit. §5 then becomes the same refusal a `member` key gets.
- **Moving a pool from one kind of key to the other.** Revisit if someone needs
  to keep a pool's machines. boxd lets a machine's owner share it, but its
  documentation says that a snapshot of a private machine stays private.
