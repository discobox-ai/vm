# Where a driver is registered

Outside its own package, a new driver appears in these places. The
registration check (`go tool task test:driver`) fails on any that's
missing.

## Code

- `pkg/machine/drivers/drivers.go`: a blank import. The driver's `init()`
  calls `machine.Register`.
- `pkg/machine/drivers/refusals_test.go`: covered automatically for every
  registered driver. Add the name to `bootsLookUpFirst` only if its `Boot`
  reads the VM before refusing a window.
- `pkg/machine/secret_test.go`: `TestSecrets` and `TestSecretSends`.
- `pkg/machine/config_test.go`: `TestPrivileged`, and `TestBaseFormat` if
  the base is an OCI image.
- `pkg/machine/sizes_test.go`: `TestSizes`.
- `internal/e2e/e2e_test.go`: the driver's guest layout in the `target`
  switch, and its cases in `TestURL` and the `Listen` map if its URLs
  differ.

## In the driver's package

- `TestConformanceFakeAPI` (runs in CI) and `TestConformance` (skips
  without the key).
- Its own `secret_test.go`.

## Tasks and docs

- `Taskfile.yml`: a `test:<name>` task whose precondition checks the key.
- `docs/drivers/<name>.md`, and rows in `docs/drivers/remote.md`'s run
  table.
- The root `DESIGN.md`: the proof table's column, the driver doc list, and
  where its state is kept.
- `pkg/machine/DESIGN.md`: the capability table's column and the design
  notes link.
- `README.md` and `AGENTS.md`, where drivers are listed.
