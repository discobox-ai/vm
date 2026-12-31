---
name: verify-recipes
description: How to verify a disco-vm change at runtime — the CLI against real boxd, Archil, or a real Docker daemon (run, exec, cp, stop, start, ps, rm, commit, create --from), including from inside a discobox whose boxd credential is a stand-in (which needs the egress to swap it where the driver sends it). Read before verifying anything that touches the engine, the CLI, or the boxd, archil, or docker driver.
---

# Verifying disco-vm

The surface is the `disco-vm` CLI. Drive it against a real driver; the fake
driver is CI's (`go tool task test`), not evidence that a guest behaves.

## Build

```bash
go tool task build:linux-agent     # build/linux-amd64/disco-vm, static
```

boxd puts nothing of disco-vm's in its guests, so any build drives it. Docker
needs this static one (below). `go tool task build` and `go tool task
install` are static too, off macOS.

Keep the file named `disco-vm`. Inside a discobox, the credential judge reads
the command literally, and a binary called anything else is refused.

To test against the behavior before a change (an instance an older binary
started, say), build the base commit too: `git archive <ref> | tar -x` into a
directory of its own, then, since an older tree may not have the target,

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o <its own dir>/disco-vm ./cmd/disco-vm
```

## boxd

- Safety rules, for `BOXD_API_KEY` and `BOXD_TOKEN` alike. A run on boxd
  itself needs the user's approval, and a credential of a throwaway boxd org
  that holds nothing but test machines. Without one, use the fake API
  (`go test ./pkg/machine/boxd`) and report boxd itself unverified.
  - A `bxd_` key, in either variable, puts a real credential in the box. boxd
    answers the key exchange with a token that can list, create, exec in, and
    delete every machine the key reaches in its org. The egress does not swap
    that token, so any code in the box can read it. Any code in the box can
    also make the exchange itself.
  - The token lives for an hour. It stays valid until then, even after the
    grant ends or the secret is unbound.
  - Ask the person who grants the credential to confirm that its org is a
    throwaway. Only they can: a key does not see other members' private
    machines.
  - Then look for yourself before you make anything. List the machines and
    the snapshots (`ListVms` and `ListSnapshots`, from a scratch Go test in
    `pkg/machine/boxd`) in every region the org has enabled, since each
    region lists only its own. `disco-vm ps` is not enough, since it shows
    one pool in one region. If anything is not from a test, stop, and tell
    the user which credential it was.
  - When the run ends, ask the user to revoke the credential and delete the
    org's machines. Say in the report that a real token was in the box.
- With a `BOXD_API_KEY` inside a discobox, ask `discobox-access` for it with
  the one route `POST app.boxd.sh/api/v1/auth/token body=/api_key`. Say in
  the justification that it must be of a throwaway org. Then run
  `eval "$(discobox-access env)"`, and run the CLI and `TestConformance`
  directly. For `internal/e2e`, exchange the key once first (below).
  If every call stops at `exchange API key: 401`, look at the POST in
  `discobox-access audit`, and check that the route has `body=`.
- With a stand-in from `discobox-access` in `BOXD_TOKEN` that is a token and
  not a `bxd_` key (host `boxd.sh`), ask for a use naming disco-vm and boxd
  broadly, and run every command as
  `discobox-access run --use <id> -- disco-vm ...`. Each run gets a sentinel
  that lives five minutes, which is too short for the suites. The token goes
  as the gRPC bearer header, which a header swap covers; whether one can be
  asked for is unchecked. Spell commands as the use names them: `ps`, not its
  alias `ls`, and no `--debug`, or the judge may refuse the run.
  `unset BOXD_API_KEY` first: a box may carry a stale one, and the driver
  reads it before `BOXD_TOKEN`, so every call is a 401. A use that says it
  makes only `dvm-*` machines gets a name refused unless the VM's name
  starts with `dvm-` too (`run dvm-dev`), although the machine is named
  `dvm-<pool>--...` either way.
- Check the key's kind before a run that is meant to prove one: `disco-vm
  info` reports `keys.mode` `none` for an `org` key.
- A fence's target must hold the account: `BOXD_ACCOUNT_IN_GUEST=true
  disco-vm create target`, then `disco-vm create box --egress-to target`
  without the variable. `info` reports `inMachine` `true` only with the
  variable set and a `member` key.
- boxd exchanges at most 30 API keys a minute from one address, and every CLI
  command exchanges the key again. `internal/e2e` with `BOXD_API_KEY` fails
  with 429s from a fast box. Exchange the key once (POST `{"api_key": ...}` to
  `https://app.boxd.sh/api/v1/auth/token`), then run with that token as
  `BOXD_TOKEN` and with `BOXD_API_KEY` unset. The token lives an hour. Keep it
  in a file only you can read, outside the repository, and delete it after.
  This is a real token, so the safety rules above apply to it.
- Isolate state: `export DISCO_VM_POOL=<a scratch pool, e.g. vtest>
  DISCO_VM_DRIVER=boxd BOXD_REGION=fra` (or `nyc`: the region is required). boxd keeps
  everything (ADR 26-10-23-417): a committed VM is a snapshot and a VM a
  machine, both named `dvm-<pool>--<name>`, so the pool is what keeps
  a run apart.
- Start fresh: `run dvm-dev` makes a machine of boxd's default image
  (`$DISCO_VM_BASE` names another), about 6s. `stop dvm-dev` then `commit
  dvm-dev` is a cold boot and a snapshot (~40s), and the machine is deleted;
  `run dvm-dev2 --from dvm-dev` restores it.
- The suites: `go tool task test:boxd` runs `TestConformance` (pool
  `conformance`) and `internal/e2e` (pool `e2e`) against boxd itself, each
  making and removing billable machines. `TestConformance` alone took 8 to 9
  minutes (nyc, 2026-12-22). To run one of its cases, name
  `boot-write-commit` in `-run` too, since every later case needs it.

## docker

- Needs a rootful Docker daemon on cgroup v2; a discobox has one. Build with
  `go tool task build:linux-agent`, static, as for boxd: creating an
  instance of a registry image copies the CLI binary into it as the guest's
  agent and the container's init, where it runs on the image's libc. A plain
  `go build` links glibc dynamically (the devShell's from `/nix/store`), and
  it fails at create or boot on an image without that libc. Off linux,
  `go tool task build` on a Mac and a release carry the linux build and hand
  it over themselves; a plain `go build` needs `DISCO_VM_AGENT` to name the
  linux build, by an absolute path.
- Isolate state: `export DISCO_VM_POOL=<a scratch pool>
  DISCO_VM_DRIVER=docker DISCO_VM_BASE=debian:sid`. The daemon keeps
  everything: a committed VM is a Docker image `disco-vm-vm:<pool>--<name>`
  (and a fresh VM's readied base `disco-vm-base:<pool>--<name>--<random>`),
  and a VM a container named `dvm-<pool>--<name>`, labeled
  `ai.discobox.vm.*`. With no `DISCO_VM_BASE`, a fresh VM is refused.
- Start fresh from the base: `run dev`. Create takes 30s to 2 minutes (apt
  installs systemd); a commit costs a shutdown and a `docker commit`, and
  `run dev2 --from dev` is a container of it.
- `internal/e2e` against docker takes the static binary too:
  `DISCO_VM_TEST_BINARY=$PWD/build/linux-amd64/disco-vm DISCO_VM_DRIVER=docker
  go test ./internal/e2e` (about 2 minutes; debian:sid by default,
  `DISCO_VM_E2E_IMAGE` names another). Its own `go build` is dynamic,
  and readying debian fails with `exec: /usr/local/libexec/disco-vm: not
  found`.
- Inside a discobox, `exec` of anything that uses the network needs the
  proxy, because the guest's systemd starts services with a clean
  environment: `exec -e http_proxy=http://172.17.0.1:17008 -e
  https_proxy=http://172.17.0.1:17008 dev ...`. Readying the image needs
  nothing: the box's runc injects its CA and proxy into every container.
  Fedora is the exception, where that injection fails and `dnf` hangs.
- Worth driving beyond the common flows: `exec dev systemctl
  is-system-running` (`running`), `ps -eo uid,comm` on the host (the guest's
  processes at uid 16777216 and up), `cat /etc/machine-id` in two instances
  (different), a guest's own `systemctl reboot` (back, still `running`), and
  `docker kill` or `docker rm -f` on the container behind disco-vm's back,
  then `ls -a`, `start`, `rm -f`. No `disco-vm shim` process should exist.
- Clean up: `ls -a` lists nothing, and no `dvm-*` containers or
  `disco-vm-vm` and `disco-vm-base` images are left (`docker ps -a`,
  `docker images`). `rm` of a committed VM removes its tag; a container
  created from it keeps the image until it is removed too.

## archil

- Credentials: `ARCHIL_API_KEY`. Inside a discobox, ask `discobox-access`
  for it on `*.archil.com` alone (the control plane; the process API's URL
  is signed by Archil, and a sandbox's port hostname under `*.archil.app`
  takes a port token, never the key), then `eval "$(discobox-access env)"`.
  Any build drives it: nothing of disco-vm's goes in the guest.
- Isolate state: `export DISCO_VM_DRIVER=archil ARCHIL_REGION=aws-us-east-1
  DISCO_VM_POOL=<scratch> DISCO_VM_BASE=debian:sid` (the region is
  required). A VM is the sandbox `dvm-<pool>--<name>` and its workspace
  stays on its root. With no `DISCO_VM_BASE`, a fresh VM runs Archil's
  default image (`node:24-bookworm`).
- The flow: `run dev` (about 8 s), `exec dev -- sh -c '...'`, `stop`,
  `commit`, `run dev2 --from dev`. `rm dev` is refused with `ErrInUse`
  while `dev2`, its fork, exists.
- Conformance and e2e: set
  `DISCO_VM_ARCHIL_IMAGE=ghcr.io/discobox-ai/discobox-sandbox-base:v0.19.5`
  and run `go tool task test:archil`. It runs `TestConformance` in pool
  `conformance`, including the retained legacy disk case, from a fresh VM of
  that image. It then runs `internal/e2e` in pool `e2e`, from a fresh VM of
  `debian:sid`. Don't set `DISCO_VM_ARCHIL_IMAGE` to `debian:sid`: the image
  has no systemd, and a fenced VM reaches no mirror to install it from, so
  `egress-to` fails. Against the fake API, with no key:
  `go test ./pkg/machine/archil -run TestConformanceFakeAPI`.
- A guest's server through the ingress URL: run it under Archil's own
  supervisor so it outlives the exec, `exec dev /opt/archil/archil-client
  services create web --tcp-port 7302 -- <server>`, then `disco-vm url
  --credential dev` (the URL, then `X-Archil-Token: …`, then its expiry) and
  `curl --http1.1 -H '<that second line>' <the URL>`. Without the header it
  is `401`; with it, a request starts a stopped VM.
- Clean up: `ls -a` is empty, and the control plane lists no sandbox or disk
  of the pool (`GET /api/sandboxes`, `GET /api/disks` at
  `https://control.green.us-east-1.aws.prod.archil.com`).

## The Linux guest image, without a Mac

vz needs a Mac, but its Linux base (`pkg/guest/linux`) boots under QEMU/KVM
on a Linux box with `/dev/kvm` and `/dev/vhost-vsock` (a discobox has both),
the way vz boots it:

- `go tool task build:linux-guest` (amd64 here) and `go tool task
  build:linux-agent`; QEMU from `nix build --print-out-paths nixpkgs#qemu_kvm`.
- The boot initrd and command line are `linuximage.WriteBootInitrd` and
  `linuximage.Cmdline` (`pkg/machine/linuximage`): call them from a throwaway
  `_test.go` that writes the files, and delete it.
- Copy `root.ext4` to a scratch `disk.img` (`cp --sparse=always`, then
  `truncate -s 8G`), and boot: `qemu-system-x86_64 -enable-kvm -cpu host -m 2048
  -kernel vmlinux -initrd boot-initrd.img -append "<cmdline>" -drive
  file=disk.img,format=raw,if=virtio -device vhost-vsock-pci,guest-cid=42
  -nic none` (or `-nic user,model=virtio-net-pci`) `-device virtio-serial-pci
  -chardev file,id=c0,path=console.log -device virtconsole,chardev=c0
  -display none -daemonize`.
- Reach the agent with a throwaway Go program: `guest.NewClient` over an
  AF_VSOCK connect to CID 42 port 7300. `net.FileConn` refuses a vsock fd, so
  wrap the `*os.File` in a `net.Conn` of your own.
- `systemd.journald.forward_to_console=1` on the command line puts the
  agent's unit's failures in `console.log`.
- Nothing in the bare base wants `network-online.target`; `systemctl start
  network-online.target` before reading wait-online's result.

## libkrun (a Linux amd64 host with KVM)

A discobox has `/dev/kvm` and its user is in the `kvm` group, so libkrun runs
here for real, booting a VM in about two seconds:

- `go tool task build`, `go tool task build:krun-runtime`, and
  `go tool task build:linux-guest` (amd64). Point the CLI at them with
  `DISCO_VM_KRUN_RUNTIME=$PWD/build/krun-runtime` and
  `DISCO_VM_BASE=$PWD/build/linux-guest/amd64`, and use a scratch `--root`
  (`/dev/shm/...`). The driver is the Linux default.
- `go tool task test:libkrun` runs `machinetest` and `internal/e2e` on them in
  about a minute.
- A VM keeps the kernel it was made with, so after rebuilding the guest
  image, remove the old VMs and make new ones.
- This host has no IPv4 default route, so passt offers no DHCP lease: eth0
  comes up with only a link-local address. To see the lease and DNS, run the
  CLI inside `unshare -Urnm` after setting up a dummy interface with an
  address and a default route, and bind-mounting a `resolv.conf` over
  `/etc/resolv.conf`.
- A VM's console is `instances/<id>/machine/console.log`, which libkrun
  truncates at each boot (the boot before's is `console.prev.log`). The
  launcher's own errors are in the shim's log, `instances/<id>/shim.log`.
- A host half-close through libkrun's vsock resets the stream, so test `dial`
  with a request the guest answers and then closes (HTTP/1.0), not one that
  waits for EOF.

## A served driver (`pkg/machine/served`, no CLI)

It is a library surface: drive it from a program of its own outside the
tree (a scratch module with `replace github.com/discobox-ai/vm =>
/workspace/vm`, built with `GOFLAGS=-mod=mod`) that imports
`pkg/machine/drivers`, makes the libkrun driver for one pool with
`machine.New` (its `ShimCommand` is `build/disco-vm --root R --pool P
--driver libkrun --driver-config '{"agent":...,"runtime":...}' shim`, the
same configuration the driver has), serves it with `served.Handler` on a
Unix socket, and opens an engine on `served.New` over that socket. Drive
create, start, exec, cp, dial, stop, commit, create from it, rm; probe a
client of another version, a field off the list, the hook's refusal, and a
VM of another pool on the same root by name and by ID.

## Flows worth driving

- `run`, then `exec` and `cp` **more than five minutes later** (`sleep 330`):
  that is what proves nothing holds a stale credential.
- `stop`, `ls -a` (stopped), `start`, `exec`.
- A guest's own `systemctl poweroff` via `exec`, then `ls -a` (stopped), then
  `start` at once (boxd may still say `stopping`).
- Probes: `start` a running instance, `url` of a stopped one,
  `exec`/`stop` a stopped one, `rm -f` twice, two `exec`s at once.
- An instance started by the old binary: read its `instances/<id>/shim.json`,
  `ps -p <pid>`, then act on it with the new binary.
- Statelessness: everything one root or host made is seen from another (a
  second `DISCO_VM_ROOT`, the same pool).

## Gotchas

- Inside a discobox the Bash tool is zsh: `$VAR:refs` loses its colon, and an
  unquoted `$CMD` holding spaces is one word. Use `${VAR}` and functions.
- `pgrep -f '<pattern>'` matches the wrapper shell whose command line contains
  the pattern. Check a PID with `ps -p` instead.
- A command longer than five minutes can outlive its sentinel, and a wait on
  a guest that cannot be asked can hang rather than fail. Run long ones with
  a watchdog that kills a command whose output has been quiet for six
  minutes, and re-run.
- Clean up: `ls -a` should be empty at the end. A boxd machine left running is
  billed.
