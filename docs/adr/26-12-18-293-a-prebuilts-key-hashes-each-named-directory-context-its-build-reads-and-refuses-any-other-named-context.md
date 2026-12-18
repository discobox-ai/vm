# 26-12-18-293 — A prebuilt's key hashes each named directory context its build reads, and refuses any other named context

- **Status**: Accepted (supersedes in part, since they have shipped:
  [26-12-15-101](26-12-15-101-ci-takes-the-krun-kernel-and-runtime-prebuilt-by-the-hash-of-their-inputs-and-only-main-publishes-them.md)
  §1, the kernel's build context holding its inputs and nothing else; and
  §2, the key's text as a hash of the build context alone)
- **Date**: 2026-12-18

Accepted by merging #379, 2026-12-18.

## Context

ADR 26-12-15-101 keys the krun kernel's and the libkrun runtime's prebuilts
by the SHA-256 of a short text (§2):

```
<artifact> <key format version>
files <a hash of every file in the build context: its path, mode, and content>
platform <the target platform> build <the build platform>
args <the build's arguments, as the Taskfile passes them to buildx>
```

§1 gives the kernel a build context, `pkg/guest/linux/krun-kernel`, that
"holds its inputs and nothing else", so that §2 can key it by that context.
Both have shipped. On `main` at `2fde466`, `internal/prebuilt/prebuilt.go`
has `keyFormat = 1`. Its `KeyText` hashes the bake target's `context` with
`HashFiles`, then writes the platforms and the bake target's JSON as text.
The bake targets are the Taskfile's `KRUN_KERNEL_TARGET` and
`KRUN_RUNTIME_TARGET`, and each names one `context` and no other.

PR #366 (issue #364, a flake in `build:linux-guest` when Ubuntu's mirrors
are mid-sync) moves the Ubuntu apt setup into one shared script,
`scripts/ubuntu-apt/setup`, with `scripts/ubuntu-apt/apt-get-retry` beside
it. The owner asked for that on the PR: "Put in a shared script that all
dockerfiles can use". Each of vm's Dockerfiles builds from its own package
directory, so none of them can `COPY` a file from `scripts/`. Each one reads
the script from a named build context instead:

```dockerfile
RUN --mount=type=bind,from=ubuntu-apt,target=/tmp/ubuntu-apt \
    sh /tmp/ubuntu-apt/setup
```

Every build in the Taskfile passes that context. The two prebuilt targets
pass it in their bake JSON as `"contexts":{"ubuntu-apt":"scripts/ubuntu-apt"}`.
A build that does not pass it fails at once: buildx reads `ubuntu-apt` as an
image and looks for `docker.io/library/ubuntu-apt`.

So the kernel and the runtime now read a directory outside their build
context. The key's `args` line holds the bake JSON, so it names the path
`scripts/ubuntu-apt`, but no line hashes the files in it. An edit to the
shared script would leave both keys as they were, and CI would pull a
prebuilt built with the old script and report it as tested. That is the
stale prebuilt 26-12-15-101 exists to rule out. #366 extends the key to
cover it, and this ADR records that extension before #366 merges.

The co-owner chose a superseding ADR first, in #factory on 2026-12-18:
"OK. Do 2."

## Decision

### 1. A prebuilt's build reads its own context and the named directory contexts its target lists

The kernel's build context holds the kernel's own inputs: its Dockerfile,
`krun-kernel.config`, and `krun-kernel-poweroff.patch`. An input shared with
other builds, today `scripts/ubuntu-apt`, comes from a named context that
the bake target lists under `contexts`. The runtime is built the same way.

This replaces §1's sentence that the kernel's context holds its inputs and
nothing else. The rest of §1 stands. The guest image still takes the kernel
as the named context `krun-kernel`, from `target:krun-kernel` in the same
graph or from §5's pulled directory. That context is in the guest image's
build, which has no key, so §3 below does not apply to it.

### 2. The key hashes each named context by name

The key's text gains one line for each named context in the bake target,
between `files` and `platform`:

```
<artifact> <key format version>
files <a hash of every file in the build context>
context <name> <a hash of every file in that named context>
platform <the target platform> build <the build platform>
args <the bake target, as the Taskfile passes it>
```

- **A named context is hashed the way the build context is.** The same
  `HashFiles` walks it: each file's path relative to the context, whether it
  is executable, and its content, and each link's target. A file added to
  `scripts/ubuntu-apt`, tracked by git or not, changes the key with no list
  kept by hand.
- **The lines are sorted by the context's name**, so the order of the keys
  in the bake JSON does not change the key.
- **The name is in the line.** Two contexts with the same files under
  different names give different keys, because the Dockerfile reads them by
  name.
- **The path stays in the `args` line**, as part of the bake JSON. Pointing
  a context at another directory with the same files still changes the key.
  That costs one build from source, as an edit to a comment does under §2.

The rest of §2 stands: the files are the directory's as buildx sends them,
the arguments come from the build command's own variable, the platforms are
in the key, and Ubuntu's live pockets are outside it.

### 3. A named context the key cannot hash is refused

Every named context in a prebuilt's bake target must be a directory in the
repository. The key refuses, with an error that names the artifact and the
context, a value that is:

- empty;
- `target:<name>`, another bake target's output;
- anything containing `://`, such as `docker-image://`, `oci-layout://`, or
  an `https://` URL.

buildx resolves each of those itself, so the key could hash only the
reference and never the content. Any other value is read as a directory,
and `HashFiles` fails on one that does not exist or is not a directory.

The refusal comes from the key, so it fails `test:libkrun`, Boot's lookup,
and Push before any of them builds or pushes. Both prebuilt targets pass
nothing but directories today.

### 4. Key format 2 is the first bump

26-12-15-101 §2 says the key format version changes whenever the text's
layout changes. The `context` line is the first such change, so
`keyFormat` becomes 2. No format 1 tag in `disco-vm-ci` matches a format 2
key, including a key for a target with no named contexts, so no tag built
without the shared script can be pulled as if it were built with it.

## Alternatives rejected

- **A copy of the apt setup in each build context.** The key would cover it
  with no change, since each copy is a file in its context. The owner
  rejected it on #366 and asked for one shared script. The copies can also
  drift apart, and the flake in #364 came from the setup that the copies
  would repeat.
- **A symlink in each build context to `scripts/ubuntu-apt`.** buildx sends
  a link as a link and does not follow it out of the context, so the build
  would not find the script. `HashFiles` hashes a link by its target's path,
  so an edit to the script would not change the key either.
- **The repository root as the build context**, as discobox builds its
  images. Every file in the tree would be in the key, so any commit would
  give a new key and rebuild the kernel and the runtime from source.
  Narrowing the root with a `.dockerignore` brings back the hand-kept list
  of inputs that 26-12-15-101 rejected, where a file left out lets a pull
  request boot a stale prebuilt.
- **Adding `scripts/ubuntu-apt` to the key by name**, a fixed extra path in
  `KeyText` or in the artifact's definition. That is a second list beside
  the bake target. A new named context added to the target would read files
  the key does not hash until someone edits the list. Reading the contexts
  from the bake target keeps the target as the one place a build's inputs
  are named.
- **Hashing a `target:` context through its target's own key.** It would let
  a prebuilt take another bake target's output. No prebuilt needs that
  today, and it would make one key depend on another's text (Deferred).

## Consequences

- **The first push to `main` after #366 merges builds both prebuilts from
  source**, and Push publishes them under format 2 keys. Until then each
  pull request's `libkrun` job finds no tag and builds both from source, as
  a pull request that changes an input does today.
- **The format 1 tags stay in `disco-vm-ci`**, unused. 26-12-15-101's
  deferred removal of old tags covers them.
- **A new shared input is a named context in the bake target.** A Dockerfile
  that reads one the target does not list fails its build, as shown above,
  so it cannot read an input from outside the key in silence.
- **#366 implements this.** Its first commit after this ADR merges marks it
  Accepted, and cites it in `internal/prebuilt`'s comment on `keyFormat` and
  in the root `REVIEW.md` note on the prebuilt key. 26-12-15-101's Status
  line, and its row in the README index, carry this supersession from this
  ADR's own pull request.

## Deferred

- **A `target:` context in a prebuilt's bake target.** Revisit when a
  prebuilt needs another target's output. The key would then hash that
  target's key text in place of a directory.
