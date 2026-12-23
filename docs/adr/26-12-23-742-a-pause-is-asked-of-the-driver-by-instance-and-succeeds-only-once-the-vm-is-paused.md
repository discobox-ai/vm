# 26-12-23-742 — A pause is asked of the driver by instance, and succeeds only once the VM is paused

- **Status**: Proposed (would supersede in part, since it has shipped:
  26-11-21-438 §2, `Machine.Pause`; §4, how `Engine.Pause` attaches and
  pauses; `Machine.Pause` where §§1 and 8 name it; and its rejection of
  `Pause` on `machine.Driver`)
- **Date**: 2026-12-23
- **Issue**: #388
- **Relates to**: 26-11-21-438 (a driver can pause a running machine)

## Context

`Engine.Pause` can report success for a VM that is not paused
([discobox-ai/vm#388](https://github.com/discobox-ai/vm/issues/388)).

The archil and daytona APIs report a sandbox as `pausing` while they pause it.
Under ADR 26-11-21-438 §3, `Driver.State` reads a `pausing` sandbox as paused,
and `Driver.Attach` returns `ErrPaused` for it. Under §4 of that ADR,
`Engine.Pause` returns nil for either answer. So a pause of a VM that is still
`pausing` succeeds at once.

Archil can abandon a pause, and the sandbox goes from `pausing` back to
`running` (seen 2026-12-19,
[discobox-ai/vm#387](https://github.com/discobox-ai/vm/issues/387)). The
caller was told the VM is paused, and it runs on.

archil's and daytona's `Machine.Pause` already wait for a `pausing` sandbox.
`Engine.Pause` cannot call it, because `Attach` returns no `Machine` for a
paused or `pausing` VM.

The served driver has the same defect. Its server answers success when
`Attach` returns `ErrPaused` (`pause` in `pkg/machine/served/server.go`).

## Decision

### 1. `Pause` moves from `machine.Machine` to `machine.Driver`

```go
// Pause pauses the instance's machine whole, and returns nil only once its
// provider says it is paused.
Pause(ctx context.Context, inst Instance) error
```

`machine.Machine` loses `Pause`, so there is one way to pause. The method is
required of every driver.

### 2. What `Driver.Pause` returns

| The VM | `Driver.Pause` |
|---|---|
| any VM, on a driver without `Capabilities.Pause` | returns `ErrUnsupported`, and asks the provider nothing |
| paused | returns nil, and asks for no pause |
| being paused | waits for that pause. Returns nil once the VM is paused, and an error if the provider abandons the pause |
| running | pauses it, waits, and returns as for a VM being paused |
| starting, on archil and daytona | waits until it runs, then pauses it |
| stopped, committed, or gone | returns `ErrNotRunning` |

- `Driver.Pause` never resumes or starts a VM.
- A wait ends when the caller's context ends, or at the driver's own limit,
  whichever comes first. The error says the VM is not yet paused. The limits
  are the ones the drivers have today: 5 minutes on boxd, and 10 minutes for
  each wait on archil and daytona.
- A pause that fails leaves the machine running, or says why the driver
  cannot tell.
- A shim of another build still returns `ErrStale`.

For each driver:

- **archil** reads the sandbox's status and then does what its
  `Machine.Pause` does now.
- **daytona** does the same, with one change. A sandbox it has read as
  `pausing` and then reads as `running` is a pause Daytona abandoned, and
  `Pause` fails at once. Today that wait ends only at the 10 minute limit. A
  `running` read just after Daytona takes the pause, before any `pausing`
  read, does not count: Daytona has answered an earlier status after a start,
  so it may do the same after a pause. An earlier `running` answer read after
  `pausing` would fail a pause that then completes. That error is accepted,
  because the opposite mistake reports a running VM as paused. Whether to ask
  for a second `running` read first is left to the implementation.
- **boxd** and **docker** read the machine's or container's status and then do
  what their `Machine.Pause` does now. boxd asks to suspend a `starting`
  machine at once. What boxd reports while it suspends a machine is not known.
  If boxd reports a status of its own, the implementation treats that status as
  a pause under way. If boxd reports `running`, `Pause` sends `SuspendVm` again
  and waits for `suspended`, and an abandoned suspend fails only at the 5
  minute limit. What boxd answers to a second `SuspendVm` is also not known,
  and the implementation settles how to handle the answer.
- **hcs, vz, and fake** send the shim's `/pause` without asking first whether
  the machine is paused. A VM still booting has no shim that answers, so it is
  `ErrNotRunning`, as now. vz reads a machine it is still pausing as paused. The
  hypervisor's `Pause` holds a lock until the pause ends and does nothing to a
  paused machine, so a second caller waits for the first pause. If the first
  pause fails, the second caller's request asks again.
- **libkrun** returns `ErrUnsupported`.

### 3. `Engine.Pause` calls `Driver.Pause`

`Engine.Pause` keeps its signature. It refuses a driver without
`Capabilities.Pause`, as it does now, and otherwise calls `Driver.Pause`. It
no longer reads `Driver.State` or attaches. A stopped VM's error says the VM
is not running and wraps `ErrNotRunning`.

### 4. The served driver keeps its request

`POST /v1/vms/{name}/pause` and `OpPause` do not change. The server calls its
driver's `Pause` and answers with the result, so `ErrPaused` from `Attach` no
longer becomes success. The client's `Driver.Pause` sends the request.

### 5. `State` and `Attach` do not change

A `pausing` VM still reads as `StatePaused`, and `Attach` still returns
`ErrPaused` for it. There is no new state. Only a nil from `Pause` says the
provider finished pausing.

### 6. Tests

- On archil's fake API and on daytona's, a pause through the engine of a
  `pausing` sandbox returns nil only once the sandbox is `paused`, and returns
  an error when the sandbox goes back to `running`.
- A pause through the served client of a VM its server's driver is still
  pausing waits and returns that driver's result.
- `machinetest` calls `Driver.Pause`. It checks that a second pause of a
  paused VM returns nil, and that a pause of a stopped VM is `ErrNotRunning`.
  On a driver without `Capabilities.Pause`, it checks that `Driver.Pause`
  returns `ErrUnsupported` and the VM still runs.

## Alternatives rejected

- **A `pausing` state that `Driver.State` reports, which the engine polls.**
  Every reader of `machine.State` would have to handle the new value,
  discobox included. The served client rejects a state it does not know, so an
  older client would fail against a newer server. The archil and daytona
  drivers already contain the wait.
- **Keep `Machine.Pause` and add a `Driver` method that waits.** A caller
  would have to choose between two ways to pause one VM, and every driver
  would implement both.
- **`Attach` returns a `Machine` for a `pausing` VM.** `Engine.Pause` could
  then call `Machine.Pause`. But every other caller of `Attach` would get a
  machine that may be paused a moment later, and could run a command in it or
  dial it. ADR 26-11-21-438 §3 hands out no machine so that nothing but
  `Start` acts on a paused VM.
- **Keep `Pause` on `Machine`**, as ADR 26-11-21-438 decided. It rejected a
  driver method because the method would repeat `Attach`'s lookup in every
  driver. A VM being paused has no `Machine` to call, so the lookup has to be
  in the driver's `Pause`.

## Consequences

- A nil from `Engine.Pause` or `disco-vm pause` means the provider said the VM
  is paused. A pause of a VM already being paused now takes as long as that
  pause.
- discobox's pool calls `Engine.Pause`, which keeps its signature. A wrapper
  that embeds `machine.Driver` gets the new method. A type outside this
  repository that implements `machine.Driver` itself has to add it.
- A served client and server must both be upgraded. The server refuses a
  client whose `Version` differs from its own. Where an embedder gives an old
  build and a new build the same `Version`, the old build keeps the defect. An
  older client's `Engine.Pause` reads the VM as paused and returns without
  sending a request. An older server answers success.
- `disco-vm ps` still prints `paused` for a VM being paused, including one
  whose pause the provider later abandons.
- The implementation updates the status of ADR 26-11-21-438, and the
  `DESIGN.md` files and driver documents that name `Machine.Pause`.
