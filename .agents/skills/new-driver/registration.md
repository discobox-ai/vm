# Where a driver is registered

Don't name a driver after a task that exists under `test:` in
`Taskfile.yml` (`driver` and `agent` are not drivers): its `test:<name>` task
would collide, and some checks below would pass on the other task's lines.

Outside its own package, a new driver appears in these places. Those
marked **checked** fail the harness (`go tool task test:driver`) when
missing: the registration stage
(`TestEveryRemoteDriverIsRegisteredEverywhere`), or the definition stage for
the `pkg/machine` tables. The rest are on you and the reviewer.

## Code

- `pkg/machine/drivers/drivers.go`: a blank import. The driver's `init()`
  calls `machine.Register`. **Checked**: an unregistered name is "not
  found" in the registration, refusals and definition stages.
- `pkg/machine/drivers/refusals_test.go`: covered for every registered
  driver (the refusals stage). Add the name to `bootsLookUpFirst` only if
  its `Boot` reads the VM before refusing a window.
- `pkg/machine/secret_test.go`: `TestSecrets` (**checked**, definition
  stage) and a `TestSecretSends` case (**checked**, registration stage).
  The check looks for the case's opening, `{"<name>", ` and then a
  backtick: the configuration is a raw-string literal, as in daytona's
  cases. A case written with `"..."` fails with "has no case".
- `pkg/machine/config_test.go`: `TestPrivileged` and `TestBaseFormat`
  (**checked**, definition stage). Every driver is listed in both, with
  `""` in `TestBaseFormat` for one that takes no base format.
- `pkg/machine/sizes_test.go`: `TestSizes` (**checked**, definition stage;
  every driver is listed, `false` for one that doesn't size a machine).
- `internal/e2e/e2e_test.go`: nothing, while the generic target
  (`DISCO_VM_E2E_REMOTE=1`) fits. Otherwise the driver's guest layout in
  the `target` switch, and its cases in `TestURL` and the service file's
  `want` map.

## In the driver's package

- `TestConformanceFakeAPI` (runs in CI) and `TestConformance` (skips
  without the key). **Checked**.
- Its own `secret_test.go`. **Checked** that it exists.

## Tasks and docs

- `Taskfile.yml`: a `test:<name>` task whose preconditions check the key
  and every other variable a live run needs (a region, a base),
  and whose e2e step sets `DISCO_VM_E2E_REMOTE=1` if it uses the generic
  target. **Checked**: the task, and a precondition naming the key's env
  (`$KEY` or `${KEY}`).
- `docs/drivers/<name>.md` (**checked**), and a row in
  `docs/drivers/remote.md`'s run table (**checked**).
- The root `DESIGN.md`: the proof table's column (**checked**), a link to
  `docs/drivers/<name>.md` in the driver doc list (**checked**), and where
  its state is kept.
- `pkg/machine/DESIGN.md`: the capability table's column (**checked**) and
  the design notes link.
- Both tables' checks read only the header row, but every row needs the
  new cell, or the markdown table breaks. Add one to each row, ⬜ with why
  where it hasn't run.
- `README.md` (**checked**: links `docs/drivers/<name>.md`; also add the
  provider to the introduction's list of where Linux guests run, and the
  package to its package list) and `AGENTS.md` (**checked**: its commands
  list `test:<name>` followed by a space, as the others are; also add the
  provider to "Project Structure" and the brief to its list of driver
  briefs).
- Files that name drivers in a sentence, where it applies to this one:
  `internal/cli/instances.go` (what `url` prints), and for a driver with a
  region, `pkg/engine/DESIGN.md` and `pkg/machine/REVIEW.md`.
- `pkg/machine/DESIGN.md` is at repocheck's 600 lines: add the column and
  the link without adding a line, and put the rest in the driver's own
  `DESIGN.md`.
