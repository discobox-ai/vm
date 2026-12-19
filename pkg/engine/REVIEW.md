# pkg/engine review notes

- **A bound the engine puts on a driver call does not rely on the driver
  honouring its ctx.** `machine.Machine` does not require a call to return
  when its ctx ends, and some do not (vz's and libkrun's `Kill` wait for their
  VM to end), so the engine waits in a `select` on the call's result and its
  own deadline (`forceOff`). Passing a bounded ctx alone moves an unbounded
  wait into the driver, which is how `Engine.Stop` hung for 47 minutes
  (vm#255).
- **The engine's bound on a kill is the driver's.** A forced stop waits
  `Capabilities.KillLimit`, through `Engine.booted` and `Engine.killBudget`,
  never a fixed time of the engine's own: a minute abandoned Archil stops
  that take two, and left the sandbox running (vm#385). A driver whose
  `Kill` has its own bound longer than the engine's default minute reports
  `KillLimit` past that bound; boxd's five-minute bound was missed once.
- **What follows a call made past the caller's ctx is read past it too.** A
  kill detached from an ended ctx, then a state read on that ended ctx, reports
  `Unknown`, and the caller is told the instance may still be running right
  after it was forced off.
