# 26-12-15-101 — CI takes the krun kernel and runtime prebuilt by the hash of their inputs, and only main publishes them

- **Status**: Accepted (supersedes in part, since they have shipped:
  [26-11-03-530](26-11-03-530-libkrun-runs-linux-vms-through-a-launcher-in-a-runtime-pulled-by-digest-that-brings-its-own-libc.md)
  §5, the kernel built in a stage of the guest image's build; and §9, the
  libkrun CI job booting a runtime and a kernel built in the same run; §1's
  kernel context holding its inputs and nothing else, and §2's key hashing
  the build context alone, superseded by
  [26-12-18-293](26-12-18-293-a-prebuilts-key-hashes-each-named-directory-context-its-build-reads-and-refuses-any-other-named-context.md))
- **Date**: 2026-12-15

Accepted by merging #349, 2026-12-16.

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
- **Depot compiles the kernel in about a minute, and runs its stage in 2 to
  3.** CI's `linux-guest` job
  builds the same Dockerfile on Depot, each architecture on its own 16-core
  builder, with the Depot project's shared cache and no `--no-cache`. In
  both runs below, the amd64 `krun-kernel` stage ran from scratch. The steps
  reported `CACHED` were the arm64 builder's, whose kernel stage does
  nothing. Nothing guarantees that a later run will not take the stage from
  that cache.

  | run | the kernel stage's apt step | the kernel's compile | the task step, both architectures |
  |---|---|---|---|
  | `main`, 49011953577 | 57 s | 51 s | 143 s |
  | #347 from `ibuildthecloud-bot`'s fork, 49004634679 | 141 s | 55 s | 316 s |

  Every pull request the bot opens comes from that fork. Depot ran #347's
  build after an OIDC challenge, so a fork's pull request can build there.
- **The repository is public**, so a fork's pull request runs with a
  read-only `GITHUB_TOKEN` and no `packages: write`. A pull request from a
  branch of this repository can ask for `packages: write`, and so can any
  workflow a writer pushes. Three workflows ask for it today: `agent.yml` on
  a push to `main` or a `v*` tag, `krun-runtime.yml` on a `krun/v*` tag,
  and `linux-guest.yml` on a `linux/v*` tag. A writer can push any of those
  tags to a commit that is not on `main`.

## Decision

### 1. The kernel is its own build target, and the guest image takes it as a context

The `krun-kernel` stage moves out of `pkg/guest/linux/Dockerfile` into a
build context of its own, `pkg/guest/linux/krun-kernel/`, which holds its
Dockerfile, `krun-kernel.config`, and `krun-kernel-poweroff.patch`. Its
final stage is `FROM scratch` with `krun/vmlinux` and `krun/version`, the
same files the guest image carries today.

- The guest image's build takes the kernel as a named context, and the
  `assemble` stage copies it from there for `linux/amd64` only, as it
  copies the stage's output today. The guest image's published contents do
  not change.
- **An arm64 guest gets no kernel, as today.** Built alone
  (`build:linux-guest GUEST_ARCH=arm64`), its context is an empty directory,
  so it neither pulls nor builds the amd64 kernel. In the two-platform Depot
  build, the kernel is built once, and the arm64 `assemble` ignores it.
- **A build from source stays one BuildKit graph.** The guest image's build
  takes the kernel either from the kernel's build target in the same graph,
  as a bake file's target context does, or from §5's pulled directory. So
  the kernel and the root still build in parallel, as they do today, on
  every path that builds the kernel from source: a pull request that changes
  its key, the push that merges it, the weekly run, a release, and a
  developer's `test:libkrun`. Building the kernel into a directory first and
  the guest after would add the root's 80 s to each of those.
- **CI's `linux-guest` job and `release:linux-guest` build the kernel from
  source on Depot**, in the same graph as the image. The release builds with
  `--no-cache` (§6). The pull request job uses Depot's shared cache, so it
  may or may not read Ubuntu's pockets again. §4's weekly run is what
  guarantees that.

The split gives the kernel a build context that holds its inputs and nothing
else, so §2 can key it by that context. As a stage of the guest's
Dockerfile, any edit to the guest would change its key.

### 2. Each is keyed by a hash of its build context, its build arguments, and its platforms

A key is the SHA-256 of a short text:

```
<artifact> <key format version>
files <a hash of every file in the build context: its path, mode, and content>
platform <the target platform> build <the build platform>
args <the build's arguments, as the Taskfile passes them to buildx>
```

| artifact | build context | build arguments today |
|---|---|---|
| `krun-kernel` | `pkg/guest/linux/krun-kernel` | `UBUNTU_IMAGE` |
| `krun-runtime` | `pkg/machine/libkrun/runtime` | `UBUNTU_IMAGE`, `RUNTIME_VERSION` |

- **The files are the directory's, as buildx sends them**, tracked by git or
  not, committed or not. A key cannot leave a file out. An edit to a
  comment in the context changes the key too, which costs one build from
  source.
- **A working tree with changes just has a new key.** No tag holds it, so a
  developer who edits `krun-kernel.config` builds from source, as today
  (§5).
- **The platforms are in the key**, since the build platform decides between
  a native and a cross compiler for the kernel.
- **The arguments come from the build command itself.** Each build target
  keeps its buildx arguments, every `--build-arg`, `--target`, and anything
  else but the output, in one Taskfile variable. The build command and the
  key both read that variable. A build argument added to the target is in
  the key with no second edit, so no list is kept by hand.
- **The key format version** changes whenever the text's layout changes, so
  a new format never matches an old tag.
- **Ubuntu's live pockets are outside the key.** A prebuilt kernel or runtime
  was compiled with the packages Ubuntu had on the day `main` built it. A
  build from source of the same key may install newer ones. The sources and
  configuration are the same, and `go tool task ubuntu:bump` changes the
  key. §4's weekly run guarantees that a source which stops building on
  newer packages fails within a week, and releases build from source (§6).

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
- **A lookup has three outcomes.** A tag is present when the registry
  returns its manifest. It is absent when the registry answers that the
  manifest is unknown, or, for a lookup that holds `packages: read`, that
  the package itself does not exist yet. Any other answer is an error: a
  401 or 403, as an anonymous lookup gets while the package is still
  private, a 5xx, or a timeout. §4 and §5 each say what they do with an
  error, and neither reads one as absent.
- **The publisher writes a tag once.** It pushes only a key it found absent,
  and never overwrites one.
- **A bad prebuilt is replaced by hand.** A tag that passed the publisher's
  boot can still be wrong: a flaky pass, a bug the tests miss, or a tag a
  writer moved. Nothing compares it again until its key changes. The repair
  is that an owner deletes the tag's version from the package and runs the
  publisher by hand, which finds the key absent and builds it again. Bumping
  the key format version (§2) repairs every key at once.

### 4. Only main publishes, and it publishes what booted

A new workflow is the only one meant to write `disco-vm-ci`. Every job in
it runs only when `github.ref` is `refs/heads/main`. Each step is a Taskfile
target. It has three jobs.

1. **Boot**, on GitHub's `ubuntu-24.04` for `/dev/kvm`, with
   `contents: read` and `packages: read`. It computes both keys and looks
   each tag up, authenticated, so a package that is private or not yet
   created reads as absent, not as an error. A lookup error fails the job,
   so the publisher never reads an error as absent. Boot's lookup is the
   only decision: it tells each artifact's target to pull or to build, and
   the target makes no lookup of its own under Boot (§5). Boot then runs
   `test:libkrun` on them. If that passes, it uploads the directories of
   the artifacts it told to build, as a workflow artifact. A kernel built
   from source is in `build/krun-kernel` too, exported from the same graph
   as the guest it booted (§5), so what Boot uploads is what booted.
2. **Push**, after Boot, with `packages: write`. It downloads that artifact,
   looks each key up again, and pushes each one still absent as its image.
   It runs no build and boots nothing, so no code it pulled or built runs
   while it holds the token. This is how `krun-runtime.yml` keeps its token
   to the step that pushes, taken one step further.
3. **Report**, after Boot, only on the weekly run and only when Boot
   failed, with `issues: write`. It opens an issue, or comments on the one
   still open from an earlier failure. It builds and boots nothing, so like
   Push it holds its token with no code from the run.

Each trigger does this:

| trigger | Boot | Push | Report |
|---|---|---|---|
| a push to `main` | stops at once when both tags are present; otherwise as above | pushes what Boot booted | does not run |
| `workflow_dispatch` on `main` | as on a push | as on a push | does not run |
| a weekly schedule | builds both from source, whether or not their tags exist, and boots them | does not run | runs if Boot failed |

- **The weekly run is the guarantee against Ubuntu drift.** A runtime or a
  kernel that no longer builds on Ubuntu's newer packages fails there
  within a week, not at the next key change. It pushes nothing, so it needs
  no concurrency group, and a push to `main` cannot displace it.
- **A failed weekly run reaches the repository's issues** through Report.
  GitHub alone would mail only whoever last edited the schedule.
- **Pull requests read and never write.** `ci.yml` keeps its top-level
  `contents: read`, and its `libkrun` job gains no permission.
- **The trust is the repository's writers, and it covers CI alone.** GHCR
  tags can be moved, and CI pulls by tag. GHCR grants a package's Actions
  access per repository, not per workflow, so with this repository's access
  every workflow in it that holds `packages: write` can write the package:
  this one, `agent.yml`, and the tag-triggered `krun-runtime.yml` and
  `linux-guest.yml`, which a writer can run on a commit that is not on
  `main` by pushing a tag. The package grants Actions access to this
  repository alone.
- **A moved tag is wider than a writer's edit to `ci.yml`.** An edit to
  `ci.yml` on a branch changes that branch's runs, and shows in its diff. A
  moved tag changes the `libkrun` job on every pull request and on `main`,
  stays until §3's repair, and leaves nothing to review. It cannot reach a
  release, since the release lines stay pinned by digest in code and never
  take a prebuilt (§6). It cannot reach a developer's host, since only CI
  pulls (§5). The worst it does is make CI boot a kernel or runtime that is
  not its source, and report that as tested. §3's repair and the
  provenance check deferred below are the answers to it. A fork cannot
  write the package.
- **A failed publish costs time, not correctness.** Until a later push to
  `main` or a manual run publishes the key, pull requests build it from
  source.
- **One Push job runs at a time**, in a concurrency group that only Push
  jobs join. Two pushes that share a key do not race on its tag, and Push
  looks the key up again before it writes.

### 5. One target per artifact decides prebuilt or source

For each artifact, one target decides whether it comes prebuilt or from
source, and `test:libkrun`, the guest image's local build, and a developer
all go through it. The runtime's target writes `build/krun-runtime` either
way. The kernel's writes `build/krun-kernel` either way too. Pulled, the
guest build takes that directory as its kernel context, and reads it only
when its recorded key is the current one. Built from source, the kernel
goes into the guest image's graph (§1), and the same graph exports the
kernel target's output to `build/krun-kernel` beside the guest. That is the
kernel the guest carries, not a second build.

- **Pulling is opt-in, and only CI opts in.** One variable lets the target
  pull. `ci.yml`'s `libkrun` job and §4's Boot job on a push or a manual run
  set it, and nothing else does. Without it the target builds from source, as today. A
  developer's machine or a discobox box runs a runtime it built itself
  unless someone sets the variable by hand, so a moved tag never reaches a
  host by default. The variable's name is left to implementation.
- **It computes the key, and looks the tag up when pulling is allowed.**
  Present, it pulls the image. Absent, it builds from source at once, with
  no retry. An error is retried, as `pull:ubuntu` retries, and then the
  target builds from source and says so in the log.
- **Under §4's Boot it makes no lookup.** Boot passes it the outcome of
  Boot's own lookup, pull or build, and it does that. A pull that fails
  there fails the job, with no fallback to a build Boot would not know to
  upload.
- **It empties its directory before it writes it**, and records there the
  key and whether it pulled or built. A target reading the directory refuses
  one whose recorded key is not the current one. buildx's local output does
  not clear its directory, so a kernel left from an older key cannot be
  booted as if it were tested.
- **The log names, for each artifact, its key and whether it came prebuilt
  or was built**, so a slow run is easy to explain.
- How the image is pulled and unpacked is left to implementation. Outside
  Boot, a pull that fails after a present lookup is retried the same way,
  and then falls back to the build from source.

The guest's root file system still builds from source on every run (§7).
A pull request that changes a kernel or runtime input has a new key, which
no tag has yet, so it builds and boots that input from source. That is #137's
third condition. It holds by construction for any file in the context and
any argument the build command passes (§2).

### 6. Releases never take a prebuilt

- **`krun/v*`** builds with `RUNTIME_VERSION` set to the tag, which is in the
  runtime's key, and no publish ever uses that value. So its `test:libkrun`
  always builds the runtime from source. The release workflow never sets
  §5's variable, so it would build from source even if the key's arguments
  changed.
- **`release:krun-runtime` reads the same variable** as `build:krun-runtime`,
  §2's, and adds only its tag, push, and metadata flags. Today it repeats the
  build's arguments by hand (`Taskfile.yml`), and pushes the build that
  booted only because those arguments hit the local cache the boot filled.
  If the two lists drifted, the release would push a fresh build that never
  booted, and nothing would show it.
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
  already take a fork's pull request. The whole guest image for both
  architectures, kernel included, took 143 s on `main` and 316 s on #347,
  counting the task step's own setup. The runtime has not been measured on
  Depot. It would build beside the
  guest image, and on the runner libkrun's `make` alone takes 141 to 239 s.
  With the guest image's range alone, the job would come to about 7.5 to
  10.5 minutes, against about 6.5 for this decision: 1 to 4 minutes more,
  and Depot minutes on every pull request. This decision takes the time.
  If the owner prefers no new package, workflow, or tag trust to those
  minutes, this is the design to take instead. The implementing pull request
  measures the runtime on Depot first, if the owner asks.
- **Build on Depot now, and add prebuilts later**, if the job stays over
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
  reporting it tested. A hash of every file in a context that holds only
  the inputs cannot leave one out. Keying the kernel by the whole of
  `pkg/guest/linux` would rebuild it on every guest edit.
- **Provenance checked on every pull**, an attestation that the tag was
  pushed by the publishing workflow from `refs/heads/main`. It would close
  §4's moved-tag gap for this package. A moved tag reaches CI alone, never
  a release or a developer's host, and §3's repair undoes it. So it adds a
  tool and a network check to every run for a gap that ships nothing
  (Deferred).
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
- **disco-vm gains a GHCR package**, `disco-vm-ci`. The first push to
  `main` after this lands creates it: Boot reads the package as absent,
  since its lookup is authenticated, and Push creates it with the first
  tags. GHCR makes a new package private, so an owner makes it public once,
  right after that push. Until then, a pull request's anonymous lookup is an
  error, which it retries and then builds from source, costing the retries
  and no correctness.
- **A new workflow publishes from `main`**, its Boot job on GitHub's
  runner and its Push job with `packages: write`. Boot needs a `ci.runners`
  waiver in `.repocheck.yaml`, on the same ground as the two that exist.
  Its Report job needs `issues: write`. Boot reads packages, so the code
  it boots can read what this repository's token can, and write nothing.
- **`test:libkrun` gains a key computation, and in CI a pull**, for each
  artifact. A developer's `test:libkrun` still builds both from source, as
  today, unless they set §5's variable.
- **A pull request that changes an input still takes the full time.** So
  does the push to `main` that merges it, twice: `ci.yml`'s `libkrun` job
  and §4's Boot job both build from source on that push.
- **The weekly run costs one KVM job a week.**
- **ADR 26-11-03-530** gains the supersession note on its §5 and §9 when this
  is accepted. `DESIGN.md` gains the prebuilts beside the release lines, and
  `REVIEW.md` the rule that the kernel's and the runtime's build targets,
  and `release:krun-runtime`, pass buildx no argument outside the variable
  the key reads but their output and push flags.

## Deferred

- **Removing old tags from `disco-vm-ci`.** Keys change only with a pin bump
  or an input edit, so the package grows slowly. Revisit when its size or
  its tag list becomes a problem.
- **Provenance checked on pull.** Revisit if a moved tag is ever found, if
  a person who is not a writer gains a way to push to the package, or if a
  prebuilt starts to reach anything outside CI.
- **A Depot runner with KVM.** Revisit if Depot documents `/dev/kvm` on its
  runners. It would drop both `ci.runners` waivers and this decision's, and
  give the builds from source Depot's speed.
- **A prebuilt guest root.** Revisit if the owner rejects §7, if the root's
  80 s becomes the largest part of the job, or if the root moves to a
  snapshot of Ubuntu's archive, which would make it fully determined by its
  context.
