# Working on disco-vm

Read [DESIGN.md](DESIGN.md) first. If you are implementing a driver, your
brief is [docs/drivers/hcs.md](docs/drivers/hcs.md),
[docs/drivers/vz.md](docs/drivers/vz.md),
[docs/drivers/libkrun.md](docs/drivers/libkrun.md),
[docs/drivers/boxd.md](docs/drivers/boxd.md),
[docs/drivers/docker.md](docs/drivers/docker.md),
[docs/drivers/archil.md](docs/drivers/archil.md), or
[docs/drivers/daytona.md](docs/drivers/daytona.md). What the remote drivers
share, their configuration, keys, and runs against the real provider, is in
[docs/drivers/remote.md](docs/drivers/remote.md).

## Rules

- **Platform code lives below the seam.** Hypervisor code belongs only in
  `pkg/machine/<driver>`. Guest-OS code belongs only in `pkg/guest/*_windows.go`
  or `*_unix.go`. Nothing in `pkg/engine` or
  `internal/cli` may be build-tagged or check `runtime.GOOS` to pick a
  hypervisor behavior. If a driver seems to need an engine change, make it
  OS-neutral, express it through `machine.Capabilities`, and update
  `DESIGN.md`.
- **The fake driver stays green on every OS.** `go tool task test` must pass on
  Windows, macOS, and Linux, and CI runs all three. A change to the seam or the
  protocol must keep fake, `machinetest`, and `internal/e2e` passing.
- **One binary.** The CLI, the guest agent, and the shim are one `disco-vm`.
  Don't add a second binary.
- **Report what was verified, and how.** A claim about guest behavior needs a
  run in a real guest. Say which layers of the proof table in `DESIGN.md` a
  change moves, and update the table.

## Project Structure

- Root module `github.com/discobox-ai/vm`: disco-vm, which runs VMs on Host
  Compute Service (hcs), Virtualization.framework (vz), libkrun on KVM
  (libkrun), boxd, Archil (archil), or Daytona (daytona), or as Docker
  containers that boot systemd (docker), and commits them for copying.
- The root holds only top-level containers (`cmd`, `pkg`, `internal`, `docs`,
  `test`, `scripts`), never packages.
- `cmd/disco-vm`: the `disco-vm` binary: CLI, guest agent, and shim.
- `pkg/engine`: the OS-neutral core above the seam. It keeps no state: every
  image, tag, and instance is the driver's (ADR 26-10-23-417).
- `pkg/machine`: the driver seam; `pkg/machine/<driver>` holds each
  hypervisor, `pkg/machine/local` the store and shim that hcs, vz, libkrun,
  and fake share, `pkg/machine/linuximage` the Linux guest image vz and
  libkrun boot, `pkg/machine/agent` the published agent and the check every
  hypervisor makes of one, `pkg/machine/internal/execcopy` the copy over
  exec that a driver with no file-copy API makes its `CopyTo` and `CopyFrom`
  with, `pkg/machine/internal/copyin` the fakes' play of it in Go, and
  `machinetest` the conformance suite.
- `pkg/guest`: the guest agent.
- `internal/cli`: the command line. `internal/e2e`: the CLI lifecycle test.
- `internal/tokenfile`: the command line's cache of the token a driver
  exchanges its key for, in files only their user can open (ADR
  26-12-21-618).
- `internal/release`: what a release publishes beside its binaries (checksums,
  the stamped `install.sh` and `install.ps1`, the Homebrew formula), and
  `internal/cmd/disco-vm-release`, the repo-only tool that publishes it.
  Its GitHub client also opens the prebuilt workflow's failure issue.
- `internal/prebuilt`: CI's prebuilt krun kernel and libkrun runtime, keyed
  by the hash of their inputs (ADR 26-12-15-101), and
  `internal/cmd/disco-vm-prebuilt`, the repo-only tool the Taskfile's
  `build:*` and `prebuilt:*` targets run.
- `internal/cmd/disco-vm-moddownload`: the repo-only tool `mod:download`
  runs, which fetches every module before anything builds, retrying when
  the module proxy fails in transit.
- `scripts/codesign-exec`: the `go test -exec` wrapper vz tests need.
- `scripts/ubuntu-apt`: the Ubuntu apt setup every Linux stage runs from the
  `ubuntu-apt` build context, and `apt-get-retry`, which it installs.
- `test/ubuntuapt`: the tests of `apt-get-retry` and of `check:ubuntu`.
- `test/dockerfetch`: the test that every `curl` in a Dockerfile retries a
  dropped connection.
- `docs`: driver briefs (`docs/drivers`) and ADRs (`docs/adr`).
- `DESIGN.md` / `REVIEW.md`: package-local design and review notes.

## Shared Libraries

<!-- repostd:shared-libraries -->
Look in [`github.com/discobox-ai/x`](https://github.com/discobox-ai/x)
before writing a generic helper: file locks, durable writes, front matter,
git, server configuration, server-sent events, IDs and more are there
already. Its README lists every package in a line; `go doc
github.com/discobox-ai/x/<pkg>` shows one. Take it with `go get
github.com/discobox-ai/x@main`.

Code moves into `x` only once it is shared in fact: a second repository
needs it now, not someday. Until then it stays in this repository's
`internal/`. When it moves, it moves whole, with its tests, and every
repository that had a copy switches to it.
<!-- /repostd:shared-libraries -->

## Git Workflow

Work directly on whatever branch is already checked out. Do not create new
branches or worktrees unless explicitly told to. Commit messages follow
Conventional Commits in discobox's style, `type(scope): a sentence`, for
example `feat(hcs): boot a prepared instance`.

## Commands

Use Taskfile targets through the Go tool-managed `task` binary:

```bash
go tool task --list
go tool task build      # compile into build/, static off macOS, signed on macOS
go tool task install    # go install, static off macOS
go tool task dev        # rebuild build/disco-vm on every change (watchnbuild)
go tool task test       # run tests (-race)
go tool task check      # vet and repovet (every OS), golangci-lint, repocheck, shellcheck, actionlint
go tool task generate   # regenerate generated files
go tool task verify     # fmt, go.mod, generated and managed files are current
go tool task ci         # everything CI runs: verify, check, test
go tool task test:vz    # vz conformance on a Mac (DISCO_VM_VZ_BASE)
go tool task test:libkrun  # libkrun conformance and e2e on Linux amd64 with KVM
go tool task test:libkrun:pinned  # boot the pinned libkrun runtime and guest through the CLI (KVM)
go tool task test:boxd     # boxd conformance and e2e against boxd itself (BOXD_API_KEY, BOXD_REGION)
go tool task test:archil   # archil conformance and e2e against Archil itself (ARCHIL_API_KEY, ARCHIL_REGION, DISCO_VM_ARCHIL_IMAGE with systemd)
go tool task test:archil:container  # archil's systemd guest against its fake, in Docker containers
go tool task test:daytona    # daytona conformance and e2e against Daytona v2 itself (DAYTONA_API_KEY, DAYTONA_REGION, DISCO_VM_BASE with systemd)
go tool task test:driver DRIVER=daytona  # the new-driver harness for one remote driver (fails a local one), offline; LIVE=1 with its key adds conformance and e2e against the provider
go tool task test:e2e:vz
RELEASE_TAG=v0.0.0-alpha.0 go tool task release:build  # this platform's release binaries
```

At the end of a code-changing task, run `go tool task ci`. Add Taskfile
targets instead of documenting ad hoc commands here.

A test that needs a real hypervisor is gated on an environment variable naming
an installed image or a base, so CI skips it and a developer machine runs it.

## Implementation Quality

Prefer proper structural changes over compatibility shims or narrow patches.

- Do not introduce optional interfaces for behavior the system requires. Add
  required methods to the core interface and update all implementations.
- Do not add wrapper types, adapter layers, or helper wrappers just to avoid
  touching callers. Change the call sites.
- Treat existing databases and persisted state as durable. Design schema
  changes with a safe upgrade path.
- When the correct fix crosses package boundaries, update the model,
  interfaces, implementations, tests, and call sites together.
- Keep abstractions justified by durable ownership or meaningful complexity
  reduction.

## Package Design Docs

`DESIGN.md` explains the design of a package and its subdirectories;
`REVIEW.md` lists its review rules and pitfalls. Read them from the root down
to the package you are changing; closer files override parents. Keep them
short and directive, describe current state only, and update them in the same
change as the code. See the `repostd` skill for the rules.

## Architecture Decision Records

`docs/adr` records decisions and the alternatives rejected. Write an ADR only
when a plausible alternative was rejected for a non-obvious reason, or
something was deferred with a condition for revisiting it. Land it as
`Proposed`; `Accepted` is the go-ahead. ADRs are immutable once shipped
against: supersede, never edit. See `docs/adr/README.md`.
