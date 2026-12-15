# 26-12-15-101 — CI takes the krun kernel and runtime prebuilt by the hash of their inputs, and only main publishes them

- **Status**: Proposed (would supersede in part, since they have shipped:
  [26-11-03-530](26-11-03-530-libkrun-runs-linux-vms-through-a-launcher-in-a-runtime-pulled-by-digest-that-brings-its-own-libc.md)
  §5, the kernel built in a stage of the guest image's build; and §9, the
  libkrun CI job booting a runtime and a kernel built in the same run)
- **Date**: 2026-12-15

## Context

The `libkrun` job in `.github/workflows/ci.yml` takes 13 to 16 minutes on
every pull request, and it is the slowest job (issue #137). It runs
`go tool task test:libkrun`, whose dependencies `build`, `build:krun-runtime`,
and `build:linux-guest GUEST_ARCH=amd64` build in parallel
(`Taskfile.yml`). Then it runs `machinetest` and `internal/e2e` on libkrun,
and `test:libkrun:pinned` boots the published runtime. The triage on #137
measured two green `main` runs from 2026-11-14:

| | fast run | slow run |
|---|---|---|
| Nix and `ci:kvm` | 67 s | 94 s |
| the three builds, wall clock | 409 s | 690 s |
| the krun kernel's compile, inside `build:linux-guest` | 369 s | 640 s |
| the guest's root file system, beside the kernel | about 77 s | about 79 s |
| `build:krun-runtime` | 216 s | 342 s |
| `build` and `build:linux-agent`, Go with no cache | about 20 s | about 25 s |
| `go test ./pkg/machine/libkrun` | 117 s | 98 s |
| `go test ./internal/e2e` | 82 s | 70 s |
| the `test:libkrun` step | 613 s | 865 s |

Those runs predate the move from Debian sid to Ubuntu (#185, 2026-12-01).
On `main` at `b564aa3` (run 49011953577), the `test:libkrun` step took
740 s and `test:libkrun:pinned` 15 s, so the split has not changed in kind.
The kernel is the critical path in every run, and the runner's speed causes
most of the variance between runs. The runtime comes second. If only the
kernel were reused, the runtime would become the critical path at 216 to
342 s. The tests take a steady 3 to 3.5 minutes.

What is true today:

- **The kernel is a stage of the guest image's Dockerfile.** The
  `krun-kernel` stage in `pkg/guest/linux/Dockerfile` downloads libkrunfw and
  the kernel it names, each pinned by SHA-256 (`LIBKRUNFW_*`, `KERNEL_*`). It
  applies libkrunfw's patches and `krun-kernel-poweroff.patch`, merges
  `krun-kernel.config`, and builds `vmlinux` on the build platform,
  cross-compiling when that is not amd64. The `assemble` stage copies its
  `/out/` in as `krun/vmlinux` and `krun/version` (ADR 26-11-03-530 §5). The
  stage starts from `UBUNTU_IMAGE`, the Taskfile's one dated Ubuntu pin, and
  full-upgrades from Ubuntu's live pockets before it installs the compiler
  (the root `DESIGN.md`, Ubuntu).
- **The runtime is its own build context.** `pkg/machine/libkrun/runtime`
  holds a Dockerfile and `launch.c`. `build:krun-runtime` builds them with
  `UBUNTU_IMAGE` and `RUNTIME_VERSION` (default `dev`) into
  `build/krun-runtime` (ADR 26-11-03-530 §3). Its Rust is Ubuntu's own, and
  moves with the LTS.
- **The runtime's release publishes what booted.** `krun-runtime.yml`, on a
  `krun/v*` tag, runs `test:libkrun` with `RUNTIME_VERSION` set to the tag,
  then `release:krun-runtime`, which pushes the same build from the runner's
  local BuildKit cache. `release:linux-guest` builds on Depot with
  `--no-cache`, because the Depot project's cache is shared with every pull
  request's build, a fork's included.
- **The job runs on GitHub's own `ubuntu-24.04`**, because it needs
  `/dev/kvm` and Depot's runners are not known to offer it. `.repocheck.yaml`
  waives `ci.runners` for `ci.yml` and `krun-runtime.yml` on that ground.
  There is no `actions/cache` in the job (#104 is closed), and repostd's
  `ci.no-actions-cache` rules it out.
- **Depot builds the kernel in about a minute, and has not been seen to
  reuse it.** CI's `linux-guest` job builds the same Dockerfile on Depot,
  each architecture on its own 16-core builder. In both runs below, the amd64
  `krun-kernel` stage ran from scratch. The steps reported `CACHED` were the
  arm64 builder's, whose kernel stage does nothing.

  | run | the kernel stage's apt step | the kernel's compile | the whole job |
  |---|---|---|---|
  | `main`, 49011953577 | 57 s | 51 s | 2.5 min |
  | #347 from `ibuildthecloud-bot`'s fork, 49004634679 | 141 s | 55 s | 5.4 min |

  Every pull request the bot opens comes from that fork. Depot ran #347's
  build after an OIDC challenge, so a fork's pull request can build there.
- **The repository is public**, so a fork's pull request runs with a
  read-only `GITHUB_TOKEN` and no `packages: write`. A pull request from a
  branch of this repository can ask for `packages: write`, and so can any
  workflow a writer pushes.

## Decision

### 1. The kernel is its own build target, and the guest image takes it as a context

The `krun-kernel` stage moves out of `pkg/guest/linux/Dockerfile` into a
build context of its own, `pkg/guest/linux/krun-kernel/`, which holds its
Dockerfile, `krun-kernel.config`, and `krun-kernel-poweroff.patch`. Its
final stage is `FROM scratch` with `krun/vmlinux` and `krun/version`, the
same files the guest image carries today.

- The guest image's build takes the kernel as a named context, and the
  `assemble` stage copies it from there for `linux/amd64`, as it copies the
  stage today. The guest image's published contents do not change.
- **CI's `linux-guest` job and `release:linux-guest` build the kernel from
  source on Depot**, as part of the same Depot run as the image. So every pull
  request still checks that the kernel builds on Ubuntu's live pockets. The
  release still builds with `--no-cache` (§6). Whether that is a bake file or
  two Depot builds is left to implementation.

The split gives the kernel a build context that holds its inputs and nothing
else, so §2 can key it by that context. As a stage of the guest's
Dockerfile, any edit to the guest would change its key.

### 2. Each is keyed by a hash of its build context, its build arguments, and its platforms

A key is the SHA-256 of a short text:

```
<artifact> <key format version>
tree <git tree hash of the build context at HEAD>
platform <the target platform> build <the build platform>
<each build argument the Taskfile passes, by name and value>
```

| artifact | build context | build arguments |
|---|---|---|
| `krun-kernel` | `pkg/guest/linux/krun-kernel` | `UBUNTU_IMAGE` |
| `krun-runtime` | `pkg/machine/libkrun/runtime` | `UBUNTU_IMAGE`, `RUNTIME_VERSION` |

- **The git tree hash covers every file in the context**, so a key cannot
  leave a file out. An edit to a comment in the context changes the key too,
  which costs one build from source.
- **The platforms are in the key**, since the build platform decides between
  a native and a cross compiler for the kernel.
- **The build arguments are the Taskfile's**, the same values the build
  target passes. A build argument added to a build target is added to its
  key in the same change, and `REVIEW.md` says so.
- **The key format version** changes whenever the text's layout changes, so
  a new format never matches an old tag.
- **A context with uncommitted changes has no key.** That includes an
  untracked file in it, since the build would send that file too. Its tree
  is not what `HEAD` names, so the build runs from source.
- **Ubuntu's live pockets are outside the key.** A prebuilt kernel or runtime
  was compiled with the packages Ubuntu had on the day `main` built it. A
  build from source of the same key may install newer ones. The sources and
  configuration are the same, and `go tool task ubuntu:bump` changes the
  key. §4's weekly run and §1's Depot build catch a source that stops
  building on newer packages, and releases build from source (§6).

### 3. Prebuilts live in one GHCR package, tagged by artifact and key

Each prebuilt is a `linux/amd64` image whose one layer is the build's
output, pushed as `ghcr.io/discobox-ai/disco-vm-ci:<artifact>-<key>`. For
example, `disco-vm-ci:krun-kernel-<key>` holds `krun/vmlinux` and
`krun/version`.

- **The package is public**, so a fork's pull request pulls it with no
  credential.
- **It is CI's, not a release line.** Nothing in disco-vm pins it or pulls it
  at run time. `libkrun.DefaultRuntime` and `linuximage.DefaultBase` still
  name the `krun/v*` and `linux/v*` releases, by digest.
- **The publisher writes a tag once.** It skips a key whose tag exists, and
  never overwrites one.

### 4. Only main publishes, and it publishes what booted

A new workflow, on a push to `main`, on `workflow_dispatch`, and on a weekly
schedule, is the only one that asks for `packages: write`. Its one job runs
only when `github.ref` is `refs/heads/main`, on GitHub's `ubuntu-24.04` for
`/dev/kvm`. Its steps are Taskfile targets:

1. It computes both keys, and stops if both tags exist. That is a registry
   lookup, and the usual case on a push.
2. It builds each missing artifact from source, and takes each present one
   prebuilt.
3. It runs `test:libkrun` on them.
4. It pushes the missing ones only if that passed, as `krun-runtime.yml`
   pushes the build that booted.

- **The weekly run builds both from source** and boots them, whether or not
  their tags exist, and pushes nothing that exists. A runtime that no longer
  builds on Ubuntu's newer packages fails there within a week, not at the
  next key change.
- **Pull requests read and never write.** `ci.yml` keeps its top-level
  `contents: read`, and its `libkrun` job gains no permission.
- **The trust is the repository's writers.** GHCR tags can be moved, and
  pull requests pull by tag. A writer could push a workflow that overwrites
  a tag, so a writer could make the job boot a kernel or runtime that is not
  its source. A writer can already change `ci.yml` itself on a branch, and
  make the job report anything. A fork cannot write the package. The
  release lines stay pinned by digest in code, so nothing shipped depends on
  a tag here.
- **A failed publish costs time, not correctness.** Until a later push to
  `main` or a manual run publishes the key, pull requests build it from
  source.
- **One publish runs at a time**, in a concurrency group. Two pushes that
  share a key do not race on its tag.

### 5. The target that writes each directory decides prebuilt or source

For each artifact, one target writes its directory, `build/krun-kernel` or
`build/krun-runtime`, and nothing else does. `test:libkrun`, the guest
image's local build, and a developer all go through it.

- **It computes the key.** When the context is clean and the tag exists, it
  pulls the image. Otherwise it builds from source.
- **It empties the directory first**, and records the key there when it is
  done. A target reading the directory refuses one whose recorded key is not
  the current one. buildx's local output does not clear its directory, so a
  kernel left from an older key cannot be booted as if it were tested.
- **A variable forces both builds from source.** Its name is left to
  implementation.
- **The log names, for each artifact, its key and whether it came prebuilt
  or was built**, so a slow run is easy to explain.
- How the image is pulled and unpacked is left to implementation. It must
  retry a failed pull, as `pull:ubuntu` does, and build from source when
  every attempt fails.

The guest's root file system still builds from source on every run (§7).
A pull request that changes a kernel or runtime input has a new key, which
no tag has yet, so it builds and boots that input from source. That is #137's
third condition, and it holds by construction.

### 6. Releases never take a prebuilt

- **`krun/v*`** builds with `RUNTIME_VERSION` set to the tag, which is in the
  runtime's key, and no publish ever uses that value. So its `test:libkrun`
  always builds the runtime from source, and `release:krun-runtime` still
  pushes the build that booted. The release workflow also sets §5's variable,
  so the release keeps that property if the key's arguments change.
- **`linux/v*`** builds the kernel from source on Depot with `--no-cache`, as
  it builds the rest of the image today (§1).

### 7. The guest's root file system keeps building from source

The root file system takes about 80 s, and runs in parallel with the Go
build once the kernel and runtime come prebuilt. It installs from Ubuntu's
live pockets, so each build tests the packages the next `linux/v*` release
would ship. A prebuilt root keyed by its context would freeze those packages
until its key changed.

#137's second condition asks that the job build neither the kernel nor the
guest image from source. This decision meets it for the kernel and the
runtime, and keeps building the root. The owner accepts that departure by
accepting this ADR, or rejects it, and §7 moves to a prebuilt root keyed as
§2 keys the others.

With both prebuilt, the job should take about 6.5 minutes: Nix and `ci:kvm`
(about 90 s), the root (about 80 s, with the Go build beside it), the tests
(about 200 s), and `test:libkrun:pinned` (15 s). The implementing pull
request records the real time, as #137 asks.

## Alternatives rejected

- **Build the guest image and the runtime on Depot for every pull request,
  with no cache**, and copy the output to the KVM runner. There is no key,
  no package, no publishing workflow, and no new trust. Depot's builders
  already take a fork's pull request. On #347 the whole guest image,
  kernel included, took about 3.5 minutes of a 5.4-minute job. The runtime
  has not been measured on Depot. On the runner, libkrun's `make` alone takes
  141 to 239 s. The job would come to about 8 to 9 minutes, against about 6.5
  for this decision, and spends Depot minutes on every pull request.
  It loses on time alone. If the owner prefers fewer moving parts to the 2
  minutes, this is the design to take instead.
- **Build on Depot now, and add prebuilts later**, when the job stays over
  about 8 minutes once measured. It defers this decision's machinery until
  it is needed. It also means the implementing pull request moves the build
  to Depot, and a later one moves it off again for the two artifacts, so the
  work is done twice if the measurement comes in as estimated.
- **Depot's shared BuildKit cache**, with the builds run on Depot. Neither
  run above reused the amd64 kernel, so the gain is unproven. Any pull
  request a fork opens can write that cache, the trust problem behind
  repostd's `ci.shared-cache`.
- **A BuildKit registry cache on GHCR**, written with `--cache-to` from
  `main` and read with `--cache-from` by pull requests. BuildKit would
  compute the keys itself, and the trust is the same as §4's. But the
  kernel's `RUN` layer holds the kernel's source tree and every object built
  in it, not only `vmlinux`, so each hit downloads all of it, and the
  runtime's holds Cargo's build tree. Cache export needs buildx's
  docker-container driver, which pulls `UBUNTU_IMAGE` itself, without
  `pull:ubuntu`'s retries (the root `DESIGN.md`, Ubuntu).
- **`type=gha`, the BuildKit cache in GitHub's Actions cache.** It is the
  service `ci.no-actions-cache` keeps out of CI, and any pull request can
  write it.
- **The publish step in `ci.yml`'s `libkrun` job**, with no second job to
  boot the same build on a push to `main`. A job's permissions apply to
  every event that runs it, so `packages: write` there would also go to a
  pull request from a branch of this repository. A separate workflow keeps
  every pull request read-only. It costs a second KVM job on a push that
  changes a key, which is rare.
- **The kernel on its own release line, pinned by digest**, as the runtime
  is. A kernel change would need a tag and a second pull request to move the
  pin. The pull request that changes the kernel's configuration could not
  boot it before the release, against #137's third condition, unless it
  also built from source. That is §5's rule with a manual pin added.
- **The published `krun/v*` runtime when the runtime's context matches the
  last release.** A runtime context changed on `main` since the last release
  matches nothing, and the job would build it from source on every pull
  request until the next release. A key needs no release to reuse a build.
- **A key over a hand-kept list of input files.** A file left out of the
  list would let a pull request boot a stale kernel or runtime while
  reporting it tested. A git tree hash of a context that holds only the
  inputs cannot leave one out. Keying the kernel by the whole of
  `pkg/guest/linux` would rebuild it on every guest edit.
- **Provenance checked on every pull**, an attestation that the tag was
  pushed by the publishing workflow from `refs/heads/main`. It would close
  §4's writer gap for this package. That gap is no wider than a writer's
  power over `ci.yml`, so it adds a tool and a network check to every run
  for no change in who can subvert the job (Deferred).
- **A Depot runner with KVM**, which would also remove the `ci.runners`
  waivers. #137's triage called it worth checking first. Nobody has
  confirmed that Depot offers `/dev/kvm`, and a faster runner still compiles
  the kernel and runtime on every pull request (Deferred).
- **Splitting or parallelizing the tests.** They take a steady 3 to 3.5
  minutes against the builds' 7 to 11. Splitting them would leave the
  critical path where it is.

## Consequences

- **The guest image's Dockerfile loses its kernel stage**, and the kernel
  gains a build context and a Dockerfile under `pkg/guest/linux/krun-kernel`.
  `check:ubuntu` (`scripts/ubuntu-pin.sh`) checks every Dockerfile git
  tracks, so it covers the new one with no change.
- **disco-vm gains a GHCR package**, `disco-vm-ci`. An owner makes it public
  once, after its first push, since GHCR makes a new package private.
- **A new workflow publishes from `main`**, with `packages: write`, on
  GitHub's runner. It needs a `ci.runners` waiver in `.repocheck.yaml`, on
  the same ground as the two that exist.
- **`test:libkrun` gains a key computation and a pull** for each artifact,
  and `krun-runtime.yml` sets the variable that forces a build from source.
- **A pull request that changes an input still takes the full time**, and
  so does the push to `main` that merges it, once, to publish.
- **The weekly run costs one KVM job a week.**
- **ADR 26-11-03-530** gains the supersession note on its §5 and §9 when this
  is accepted. `DESIGN.md` gains the prebuilts beside the release lines, and
  `REVIEW.md` the rule that a build argument added to the kernel's or the
  runtime's build target is added to its key.

## Deferred

- **Removing old tags from `disco-vm-ci`.** Keys change only with a pin bump
  or an input edit, so the package grows slowly. Revisit when its size or
  its tag list becomes a problem.
- **Provenance checked on pull.** Revisit if a person who is not a writer
  gains a way to push to the package, or if `ci.yml` stops being something a
  writer can change without review.
- **A Depot runner with KVM.** Revisit if Depot documents `/dev/kvm` on its
  runners. It would drop both `ci.runners` waivers and this decision's, and
  give the builds from source Depot's speed.
- **A prebuilt guest root.** Revisit if the owner rejects §7, if the root's
  80 s becomes the largest part of the job, or if the root moves to a
  snapshot of Ubuntu's archive, which would make it fully determined by its
  context.
