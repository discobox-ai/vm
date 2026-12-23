# 26-12-23-370 — A report carries the provider's own record of a VM as a provider component

- **Status**: Proposed (would supersede in part, since it has shipped:
  [26-12-10-732](26-12-10-732-a-driver-reports-an-instance-as-typed-components-each-with-its-health-and-details.md)
  §1's empty report, without asking the provider, from a driver with nothing
  to say; §1's and §2's meanings of `unknown` and `degraded`, for the
  `provider` kind alone; and §5's reporting nothing from every driver but
  archil)
- **Date**: 2026-12-23
- **Issue**: [vm#391](https://github.com/discobox-ai/vm/issues/391)

## Context

`Driver.State` answers `running`, `paused`, or `stopped`. It doesn't say what
the provider says of the VM. When Archil fails a sandbox, `State` answers
`stopped`. The sandbox's `status` (`failed`) and `exit_reason` reach a caller
only inside the error text of an operation that was waiting on the sandbox
(`pkg/machine/archil/archil.go`, `guest.go`).

discobox's pool agent takes a diagnostic snapshot when a VM's power operation
fails or stalls
([discobox-ai/discobox#2445](https://github.com/discobox-ai/discobox/issues/2445)).
It can't record why the provider ended a machine.

`Driver.Report` (26-12-10-732) is a required method that returns a list of
components. Each has a kind, a health (`ok`, `degraded`, `down`, or
`unknown`), a summary, and details. archil and daytona report a `guest-init`
component for a running VM. boxd, docker, the local driver (hcs, vz, libkrun,
and fake), and the served client report nothing.

vm#391 and section 6 of discobox's ADR 26-12-12-243 ask for a new method that
returns the provider's view. The owner chose a component in `Report` instead
([triage](https://github.com/discobox-ai/vm/issues/391), answer "B").

## Decision

### 1. A `provider` component, named in `pkg/machine`

`pkg/machine` names a second component kind, `ComponentProvider`
(`provider`). It is the provider's record of the VM.

Every driver reports exactly one `provider` component, first in the list, for
a VM it finds. It reports the component for a running, paused, stopped,
committed, or failed VM. A VM the driver can't find is `ErrNotFound`, and a
provider that can't be asked is an error, as `Report` already says.

`Component.Name` is the provider's name for the record. `Summary` is one line
with the status and, when there is one, the exit reason.

There are two exceptions: the served client (§5), and a daytona VM whose commit
was interrupted (§2).

### 2. The record is four fields under fixed keys

The component has one detail, named `provider`, with media type
`application/json`. Its text is one JSON object:

```json
{"id": "...", "name": "...", "status": "...", "exitReason": "..."}
```

`pkg/machine` defines the Go type that every driver encodes, so the keys can't
differ between drivers. All four keys are always present. A field the provider
doesn't have is an empty string.

The values are the provider's own. A driver doesn't translate a status into
`machine.State` or reword an exit reason. A driver copies these four fields
and nothing else from the provider's response, because a whole response can
carry tokens or environment values and a report ends up in a diagnostic
snapshot. A driver keeps only the last 4 KiB of an exit reason, so the text
stays valid JSON under `ReportDetailLimit`.

| Driver | `id` and `name` | `status` | `exitReason` |
| --- | --- | --- | --- |
| archil | `sandbox_id`, `name` | `status` | `exit_reason` |
| daytona | `id`, `name` | `status` | `error` |
| boxd, a machine | `vm_id`, `name` | `status` | empty |
| boxd, a committed VM | `snapshot_id`, `name` | the snapshot's `status` | empty |
| docker, a container | `Id`, `Name` | `State.Status` | `State.Error` |
| docker, a committed VM | the image's ID and the VM's name | `stopped` | empty |
| hcs, vz, libkrun, fake | the instance's ID and name | the `State` value | empty |

`id` is the ID of the record the driver read. It can differ from
`Instance.ID` where a driver already finds a VM by name, as archil and daytona
do.

A daytona VM whose commit was interrupted is several forks and no single
record. Its report stays empty.

### 3. Health says whether the provider reports a failure

The health of a `provider` component doesn't say whether the VM is running.
`State` says that. A VM that a person stopped is `ok`.

| Health | When |
| --- | --- |
| `down` | The provider says it failed or lost the VM: `failed` on archil and boxd, `failed` or `lost` on daytona, `dead` on docker, or a docker container that isn't running and has a `State.Error`. A boxd snapshot that is `failed` is also `down`. |
| `ok` | Every other status the driver knows. This includes stopped, paused, and the statuses on the way into and out of them, such as boxd's `starting` or daytona's `booting` and `stopping`. |
| `unknown` | A status the driver doesn't know. |

No driver reports a `provider` component as `degraded` today, because no
provider status the drivers handle means that a VM works but not as it should.

`provider` differs here from the other components. [26-12-10-732](26-12-10-732-a-driver-reports-an-instance-as-typed-components-each-with-its-health-and-details.md)
calls a component that is starting or restarting `degraded`, and calls a
component `unknown` when the driver couldn't read it. A `provider` component
is `ok` while its VM starts, so a normal start doesn't look like a fault. It
is `unknown` when the driver read the record and doesn't know the status. A
record the driver can't read at all is an error from `Report` (§1).

Health comes from the status, and on docker also from `State.Error`. It never
comes from the text of `exit_reason` or daytona's `error`, which a provider may
fill on a normal stop. Docker's `OOMKilled` sets neither health nor the exit
reason. Docker sets it when any process in the container was killed for memory,
so a VM that lost one build process and was later stopped by a person would
read `down`.

A local driver has no provider status, so its component is always `ok`.

`machinetest` checks that a running VM and a VM the test stopped each have one
`provider` component with health `ok` and a record with all four keys. It skips
that check for the served client.

### 4. A slow guest never costs the `provider` component

One `Report` call returns the `provider` component and the driver's other
components. archil and daytona read `guest-init` from the guest, which may
hang, and daytona first waits for a starting sandbox to settle.

A driver ends that wait and those reads early enough to return before the
caller's deadline. It then returns the `provider` component, and `guest-init`
as `unknown` with the error in its details. The driver's own limits on the wait
and the reads still apply, including for a caller with no deadline. A caller
that cancels still gets its context's error and no report, as today. A deadline
too short to read the provider's record is also an error.

daytona's `provider` component holds the latest record the driver read. A start
that fails during the wait is reported as `failed`, with its `error`, and
health `down`. A wait that runs out of time reports the last status read, such
as `booting`.

`Report` is a diagnostic read. It isn't meant to be polled for progress,
because on archil and daytona each call for a running VM also reads the guest.

### 5. The served client gets no report operation yet

The served client keeps returning an empty report. It doesn't build a
`provider` component from `State`, which would hide the status and exit reason
of the driver on the server. A caller reads a missing `provider` component as
not available.

discobox is the caller that needs the record, and its pool agent and server
compile in the archil and boxd drivers and no served client.

### 6. discobox's ADR 26-12-12-243 changes to match

In that ADR:

- Section 6 no longer adds a method to `machine.Driver`. It says that
  disco-vm's `Report` carries a `provider` component whose `provider` detail is
  the JSON object in §2, on every driver but the served client. It no longer
  offers the read to discobox-ai/discobox#2476 as a progress signal, because
  `Report` isn't meant to be polled (§4).
- The pool agent gives `Report` a context with a deadline inside the capture's
  30 seconds, so a hung guest costs `guest-init` and not the `provider` section.
- The `provider` row of section 3's table reads the four fields from that
  detail. The row's Docker runtime sentence doesn't change, because it
  describes discobox's own Docker runtime.
- The consequence "disco-vm's `machine.Driver` gains a required method in
  every driver" is removed.

The change is made in discobox-ai/discobox, not in the pull request that
implements this ADR.

## Alternatives rejected

- **A new required method** that returns ID, name, status, and exit reason as
  Go fields. It gives a caller typed fields without decoding JSON. The owner
  chose the component: `Report` already exists to carry what a driver can tell
  beyond `State`, and 26-12-10-732 rejected a method for each such thing.
- **The provider's whole response as the detail.** It would keep fields nobody
  thought to copy, such as a docker exit code. A response can also carry
  tokens and environment values into a diagnostic snapshot.
- **Extra keys for each driver.** A caller would have to know the driver to
  read them.
- **`down` for every stopped VM.** Every VM a person stops would look like a
  fault.
- **Health from whether an exit reason is present.** Providers don't promise
  that the field is empty after a normal stop.
- **A second call for the guest reads.** It would keep a slow guest away from
  the record without a time limit inside `Report`. A caller would need a new
  method, and the bound in §4 keeps one call.
- **Docker's `OOMKilled` as a failure.** It would name the cause when memory
  kills a container. It is also set after any one process is killed in a
  container that keeps running.
- **The served operation now.** No caller would use it, and it adds a protocol
  operation and an allow-list entry that must then be kept.

## Consequences

Every `Report` of boxd, docker, and the local driver now reads the provider or
the driver's store, and can fail with `ErrNotFound` or a provider error.
`disco-vm inspect` shows a `report` for every VM it can read.

`ok` doesn't mean the VM ended normally. A provider that stops a VM and calls
it stopped reads `ok`. A docker container whose init crashed with an exit code
and no error also reads `ok`, and so does one that was killed for memory.

A provider that deletes a VM it ended leaves nothing to report. `Report`
returns `ErrNotFound` then.

An exit reason is provider text. A reader treats it as untrusted.

The implementation changes every driver, `machinetest`, the archil fake, and
`DESIGN.md`. A test fails an archil sandbox and reads `failed`, the exit
reason, and health `down`.

## Deferred

- **A served report operation.** Add it when a caller reads `Report` through
  the served client of a driver that has a status or exit reason to lose.
- **An exit reason for the local driver.** The local driver records none when
  a VM ends on its own. Add it when a caller needs to know why a local VM
  ended.
