# 26-12-10-732 — A driver reports an instance as typed components, each with its health and details

- **Status**: Accepted
- **Date**: 2026-12-10

Accepted by the owner by merging #319, 2026-12-10.

## Context

When an archil guest's systemd is gone, every guest operation returns
`machine.ErrGuestNotRunning`, and nothing an embedder can call says why
(vm#294). Archil's supervisor knows: `archil-client services get`,
`events`, and `logs` of `disco-vm-systemd`, run outside systemd's
namespaces. discobox-ai/discobox#2276 was diagnosed only by running them by
hand.

The first design (PR #309 as first proposed) added
`Driver.Supervisor(ctx, inst) (SupervisorReport, error)`: three bounded
command outputs of the service that runs the guest's init, and
`ErrUnsupported` from every driver but archil. The owner asked why systemd
or a supervisor should be special: a driver knows other things about an
instance worth showing (daytona's toolbox process, a provider's own
health), and a caller wants to show them, and perhaps act on them, without
a method per thing.

## Decision

1. **`Driver.Report(ctx, inst) (Report, error)`, required of every
   driver**, says what the driver can find out about an instance beyond
   its `State`, as it is now. A `Report` is a list of `Component`s. A
   driver with nothing to say returns an empty report without asking its
   provider, not `ErrUnsupported`: every caller reads every driver the same
   way. A driver that asks reports an instance the provider no longer has
   as `ErrNotFound`, a provider that cannot be asked as an error, and a
   caller's context that ended as its error, never a component's health.
   Anything less is a component's to say: a
   component the driver could not read is reported with health `unknown`
   and the error in its details, so one failure costs no other component.
   A component that needs a running machine is left out of the report of
   a stopped or paused instance.
2. **A component is typed.** `Kind` says what it is. Kinds the seam
   names (`ComponentGuestInit`, `guest-init`: the service that runs the
   guest's init) mean the same on every driver, so a caller can act on
   them without knowing the driver. A driver's own kinds are prefixed
   with its name and a dot (`<driver>.<kind>`), so they never collide
   with the seam's or each other's. `Name` says which one
   (`disco-vm-systemd`). `Health` is one of `ok`, `degraded` (working,
   but not as it should: starting, restarting), `down`, or `unknown`.
   `Summary` is one line for a person.
3. **A component's details are what a person needs to see why.** Each
   `Detail` has a `Name`, the `Source` it was read from (a command line,
   an API path), a `MediaType` so a viewer can render its `Text`
   (`application/json`, `application/x-ndjson`, `text/plain`), and an
   `Error` when it could not be read. `Text` is its last
   `ReportDetailLimit` bytes (64 KiB), so a report stays small however long
   a log is; text cut there starts at a whole line. `MediaType` is what the
   text is: a structured type only when the text is that.
4. **archil reports a `guest-init` component** for `disco-vm-systemd`
   while the sandbox runs: its details are `archil-client services get`,
   and `events` and `logs` with `--lines 1000`, run at once in Archil's
   own namespaces, never systemd's, so they answer once systemd has
   exited, each bounded in the guest and in time. Its health is read from
   the supervisor's state: `active` is `ok`, `activating` `degraded`,
   anything else, or a service the supervisor does not have, `down`, and a
   state that could not be read `unknown`.
5. **Every other driver reports nothing yet**, and a served driver's
   client reports nothing: no operation carries a report across the
   stream until a served driver has something to report.
6. **`disco-vm inspect` shows the report**, beside the guest's info, as
   `report` in its JSON, so a person sees why a running VM's guest does
   not answer. A report that could not be read is `reportError`, and the
   rest of inspect still shows: it is run when something is wrong.

## Alternatives rejected

- **A method per thing a driver can tell, `Supervisor` first.** Each new
  thing (daytona's toolbox process, a provider's health) would grow the
  seam by a method and every driver by an `ErrUnsupported`, and a caller
  would need to know each one to show it. A report of typed components
  carries each without changing the seam.
- **Untyped key-value details or free text.** A caller could show them
  but not act on them: it would have to parse a driver's words to learn
  that the guest's init is down. The seam's kinds and the four healths are
  what a caller acts on; the details are what a person reads.
- **`ErrUnsupported` from a driver with nothing to report.** It makes a
  caller special-case drivers for a read that cannot fail for want of a
  capability, and it would have to change to an empty report the day a
  driver gains its first component.
- **Failing the report when one detail cannot be read.** The report is
  read when something is already wrong; a supervisor's state that did
  answer must not be lost because its log did not.

## Consequences

An embedder (discobox's pool agent, discobox-ai/discobox#2283) calls
`Report` and shows its components, or acts on a seam kind's health with
the operations it already has (a `guest-init` that is `down` restarts the
VM). A driver adds what it knows as a component of its own kind without a
seam change; a kind every driver could report is named in the seam first.
`machinetest` holds every driver's report to the contract: valid kinds and
healths, and a running instance's `guest-init`, where one is reported,
`ok` or `degraded` with no detail failed.

## Deferred

- **Actions on a component.** A component carries no actions, and nothing
  runs one: a caller acts on a seam kind with the operations it has. A
  driver-defined action (restart a supervisor's service in place) is added
  when a caller needs one those operations cannot do, as a list of named
  actions on the component and a method to run one.
- **daytona's toolbox process** as a `guest-init` component (#297).
- **A served operation for the report**, when a served driver reports a
  component.
