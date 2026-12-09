# docker driver (Linux guests as containers that look like machines)

**Scope:** `pkg/machine/docker` and the hidden `disco-vm docker-init`
command, a guest container's PID 1. The daemon owns running guests,
containers and images. Fresh and cloned workspaces live on the container
root (ADR 26-12-09-169).

**Done means:**

1. `machinetest.Run` passes against a real Docker daemon: `TestConformance`
   with `DISCO_VM_DOCKER_IMAGE` set, which it configures as the base.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=docker`.
3. A fresh VM from the configured base is shaped through `exec`, stopped,
   and committed, and a VM is created from the committed one.

Status, 2026-10-09: all three held on Docker 29.8 (runc 1.5, containerd
snapshotter, cgroup v2), on Linux 7.0, when images were built from a spec
and a registry image was installed as a base layer. Since ADR 26-11-03-606
the base is configured, and there are only VMs; see "Confirmed" below for
what has run since.

## What the guest is

A Docker container whose init is systemd, in a user namespace of its own. In
the guest, root is uid 0 with every capability. `systemctl` works,
`systemctl is-system-running` says `running`, `useradd` and `su` work, and
packages start their services. On the host, every guest process is an
unprivileged uid: guest uid N is host uid 16777216+N (`UIDBase`). The
container runs without `--privileged` and without any added capability.

It is not a VM, and it shows:

- **The kernel is the host's.** No modules, no kernel of the guest's choosing,
  and `uname -r` is the host's.
- **`/proc` shows the host's resources.** `free`, `nproc`, and
  `/proc/uptime` report the host's memory, CPUs, and uptime, not the
  container's limits. sysbox and LXC hide this with lxcfs; this driver does
  not yet.
- **The network is Docker's.** The guest shares the container's network
  namespace, which belongs to the host's user namespace, so the guest's root
  cannot change interfaces or routes (`ip link set` is refused). `/sys` is
  Docker's read-only sysfs for the same reason. Outbound traffic, DNS from `/etc/resolv.conf`, and
  listening on ports all work.
- **`/etc/hosts`, `/etc/hostname`, and `/etc/resolv.conf` are Docker's.**
  Docker bind-mounts them over the guest's, and they belong to the host's
  root, so the guest reads them but cannot change them.
- **Every guest shares one uid range.** Guests are kept apart by their
  namespaces, not by distinct host uids.

## Why there is an init, and what it does

Docker offers a user namespace only for a whole daemon (`userns-remap` in
`daemon.json`), not per container. `docker run --userns` accepts only `host`
(checked on 29.8). Turning on remapping changes every container on the daemon,
needs a restart and a separate image store, and keeps `--privileged` from
being used without `--userns=host`. So the driver makes the namespace itself,
from inside an ordinary container. The image's entrypoint is
`/usr/local/libexec/disco-vm docker-init` (`Init`). It runs as the container's
root (host root, with Docker's default capabilities) and:

1. **Delegates the cgroup.** It moves itself into a leaf (`/init`), enables
   every controller below the container's cgroup, and chowns `/guest` to the
   guest's root, for systemd. It also chowns the container's root
   directory to the guest's root: Docker makes that directory itself for
   every container, as the host's root, so the readied image's shift does not
   reach it, and without it the guest's root cannot make `/nix`.
2. **Starts the guest.** It re-runs itself in new user, mount, pid, cgroup,
   uts, and ipc namespaces, mapping guest uids 0-65535 to 16777216 and up, as
   uid 0 of that namespace. That side mounts a new `/proc`, the guest's
   cgroup2, a tmpfs on `/run`, its own devpts, and an mqueue, then execs
   systemd with `container=disco-vm`.
3. **Links the guest for the relay.** It points
   `/run/disco-vm-relay/guest` at `/proc/<guest pid>/root`. `relayDir` is a
   tmpfs only the container's root can open, and the guest's `/run` hides it.
4. **Waits.** systemd's power-off ends the guest; Init exits 0, so the
   container stops and `Done` closes with no error. A reboot (SIGHUP) starts
   the guest again. `docker stop` (SIGTERM) asks systemd to power off.

Two kernel details shaped it:

- A child cloned into a new user namespace keeps its parent's uid, which is
  unmapped there, so it execs with no capabilities. The guest is started with
  an explicit credential of 0:0, as `unshare --setuid 0` does.
- `mount(2)` refuses to put a filesystem on a mount point whose top mount is
  the same filesystem (EBUSY), and Docker's `/sys/fs/cgroup` is cgroup2. The
  guest's cgroup2 is mounted with the new mount API (`fsopen`, `fsmount`,
  `move_mount`), which does not check.

The container relaxes four of Docker's protections and adds nothing:

| setting | why |
|---|---|
| `seccomp=unconfined` | the default profile refuses to create namespaces without `CAP_SYS_ADMIN` |
| `apparmor=unconfined` (and `label=disable`) | `docker-default` refuses `mount`, and the guest mounts `/proc`, `/run`, and the rest |
| `systempaths=unconfined` (empty `MaskedPaths` and `ReadonlyPaths`) | the kernel mounts a new `/proc` only where the existing one is not partly hidden |
| `writable-cgroups=true`, `--cgroupns=private` | Init writes the container's own cgroup subtree, to hand it to the guest |

What protects the host is the user namespace, as with rootless Podman or an
unprivileged LXC container. Guest code never runs on the container's side:
only Init and the `disco-vm pipe` relays do. With seccomp off, a guest process
reaches syscalls the default profile would block, but as an unprivileged uid.
A seccomp profile that is Docker's default plus namespace creation and `mount`
would narrow that, and is not written yet.

## The base is shifted once for each fresh VM

Image files belong to uid 0 on the host, which the guest's namespace does not
map, so unshifted, the whole root filesystem would be `nobody`'s. Create of
a fresh VM moves every file of the base's image into the guest's range
once: `docker-init --shift` (`Shift`) walks the readying container's
root filesystem and chowns uid N to 16777216+N. chown clears setuid and
setgid bits and file capabilities, so it puts them back. It shifts a hard
link once, and leaves an id already in range alone. A committed VM is
written by the guest, so it is in range already, and `docker commit` keeps it
that way.

Idmapped mounts would avoid the copy, but making one takes `CAP_SYS_ADMIN` on
the container's side, and Docker does not offer one per container. Shifting
costs disk: on overlay, a chown copies the file up, so an instance's readied
image stores the base's files a second time (debian:trixie with
systemd: 434 MB on disk). The offset is in every committed VM, so all of a daemon's
guests share it.

## How the seam maps

| seam | docker |
|---|---|
| `Install` | not offered (`Capabilities.Install` is off): a fresh VM is readied from the base. |
| base | `machine.Config.Base` (the command line's `$DISCO_VM_BASE`), an image reference; none is configured by default, and a fresh `Create` is then `ErrUnsupported`. Declared `machine.OCIImage`, so an embedder sets it to an image of its own. The caller never names a base at create (ADR 26-11-03-606). |
| `Create`, fresh | refused at once for a name the pool's committed VMs or containers hold. Pull the base if the daemon lacks it; in a container from it (`dvm-<pool>--base-<random>`, labeled as a VM of the pool's, so one a crash leaves is listed and `rm` removes it), as root: install systemd and dbus if missing (apt-get, dnf, or zypper), install the agent (`$DISCO_VM_AGENT`, or this binary on linux; its CPU must be the daemon's) as `disco-vm-guest.service`, mask units a container cannot run, remove Docker's `policy-rc.d`, empty `/etc/machine-id` and make D-Bus's copy a link to it, and shift; commit with `docker-init` as the entrypoint as `disco-vm-base:<pool>--<name>--<random>` (the random end keeps two creates racing for one name apart), and create the container from it as below. |
| `Create` from a committed VM | the container of the committed VM's Docker image, by its ID. |
| `Create` | create the container, with the settings above, named `dvm-<pool>--<name>`, with the VM's name as its hostname, labeled `ai.discobox.vm.instance` (the name), `.pool`, `.from` (the committed VM it came from, or empty), `.cpus`, and `.memory`, and `.committed` blank over its image's, publishing 7302/tcp on `127.0.0.1` at a port the daemon picks at each start. A name the daemon has is `ErrExists`, and so is one a committed VM took meanwhile, checked once the container is made. Cold only. With `Start` (ADR 26-11-23-458), the container is started as `Start` does, and removed where that fails. |
| committed VM | a Docker image `disco-vm-vm:<pool>--<name>`, labeled `ai.discobox.vm.committed`, `.instance`, `.pool`, `.from`, `.cpus`, and `.memory` by the commit (`LABEL` changes, which also blank the volume labels the container carried). Its ID is the Docker image's, `sha256:...`, which is how the driver tells it from a container's bare hex ID; the seam reports no committed mark, which is the caller's to record (ADR 26-11-03-606). |
| VM | `Instances` lists the pool's committed VMs' images and its containers; `Instance` inspects the committed VM's tag, then the container. A container whose name a committed VM holds is what a failed commit left, and is not listed. Containers and images from before ADR 26-11-03-606 are not read: a container whose `ai.discobox.vm.image` label names an image, which since then only a readying container (`base-<6 hex>`) carries, and the `disco-vm-layer:` and `disco-vm/` tags. Remove them with `docker`, a container's readied `disco-vm-layer:<pool>--base-*` image with it. |
| `Service` | listen on `tcp:0.0.0.0:7302`; the ingress URL is `http://127.0.0.1:<published port>` while the container runs, and the pool URL `http://<the container's address on its network>:7302`, which another container dials. `Egress` is refused. |
| `Boot`, `Start`, `Commit` of a committed VM | `ErrCommitted`: an image has no container to run. `Attach` and `Service` answer `ErrNotRunning`. |
| `Boot`, `Start` | size the container (`docker update`: CPUs, and memory with no swap) and start it, or unpause one someone paused, then wait for the agent; a container that stops meanwhile (inspected every 2s) ends the wait. The daemon owns the container, so `Start` is `Boot`, but for a paused container, which `Start` unpauses and `Boot` refuses with `ErrPaused`. One unpaused whose agent does not answer is killed, as a container started is, and the error says it resumed and was stopped. |
| `State` | inspect the container: one someone `docker pause`d is paused, one running is running, and stopped, gone, or committed is stopped. Reading it unpauses nothing. |
| `Pause` | `docker pause`; one already paused is left so, and one not running is `ErrNotRunning`. A container shares its host's clock, so it is current once `Start` unpauses it (`Capabilities.Pause`). |
| `Attach` | inspect the container: running is a machine, paused is `ErrPaused`, left paused, and stopped or gone is `ErrNotRunning`. A guest that powered itself off has already stopped its container, because Init exits with it. |
| `Machine.Done` | waiting starts on the first `Done`, `Err`, or `Kill`, so a machine attached only to run a command leaves nothing running. The daemon's `wait` on the container: exit 0 is a power-off. A failed wait (the daemon restarted) inspects and waits again. |
| `Machine.Kill` | SIGKILL to the container. |
| `Machine` guest operations | the agent (`guest.Client`), each connection a docker exec of `disco-vm pipe unix:/run/disco-vm-relay/guest/run/disco-vm/agent.sock`, on the container's side. |
| volumes | The workspace is part of the root. Legacy volumes must be migrated. |
| `Upgrade` | Refused with `ErrUnsupported`, since a root replacement would discard the workspace. |
| `Commit` | refuse a running container; empty its `/etc/machine-id`, so every VM created from it makes its own, `docker commit` it as `disco-vm-vm:<pool>--<name>`, then remove the container as `Destroy` does. `docker commit` never holds a bind mount. |
| `Destroy` | Removes the container or committed image and cleans up unused base images. Legacy volume-backed VMs must be migrated before removal. |

The driver talks to the Docker Engine API over its `host` itself, not
through the docker CLI or SDK, as boxd's does. A caller that embeds it can
give it another daemon connection (`docker.NewWithDaemon`); `docker.GuestDaemon`
reaches a daemon inside a running guest through that guest's agent, each
connection an Exec of its `disco-vm pipe` to the daemon's socket, with no
port opened.

## Legacy storage

Inventory containers by `ai.discobox.vm.pool` and
`ai.discobox.vm.instance`. Inspect their mounts at `/.discobox/data` and
`/.discobox/cache`, and check the `ai.discobox.vm.data` and
`ai.discobox.vm.cache` labels. Old bind mounts and cache generations are
under the former driver root on the daemon host, `/var/lib/discobox` by
default. Earlier named volumes carry the pool and instance labels.
Export needed files and verify the root-backed replacement before
removing the legacy profile's `root` setting.

## Try it

On a Linux host with a rootful Docker daemon. Creating an instance of a
registry image copies the binary into it as the guest's agent and the
container's init, where it runs on the image's libc, so build it static:

```sh
CGO_ENABLED=0 go build -o disco-vm ./cmd/disco-vm   # or: go tool task build:linux-agent (amd64)
export DISCO_VM_DRIVER=docker

export DISCO_VM_BASE=debian:sid

./disco-vm info                                            # check: ok
./disco-vm run dev                                         # pulls, readies, and starts it
./disco-vm exec dev systemctl is-system-running            # running
./disco-vm exec dev sh -c 'apt-get update && apt-get install -y tree'
./disco-vm stop dev && ./disco-vm commit dev               # dev is frozen
./disco-vm run --from dev dev2
./disco-vm exec dev2 tree --version                        # dev2 has what dev had
./disco-vm stop dev2 && ./disco-vm start dev2
./disco-vm rm -f dev2 && ./disco-vm rm dev
```

On linux the command line is its own agent. A release for macOS or Windows,
and `go tool task build` on a Mac, carries the linux disco-vm of its own
build for the host's CPU, which the command line writes out once and names
as the agent (ADR 26-11-14-352). For a daemon of another CPU, or from a
plain `go build` off linux, the agent must be built for the daemon's OS and
CPU, static:
`CGO_ENABLED=0 GOOS=linux go build -o disco-vm-linux ./cmd/disco-vm`, and
`DISCO_VM_AGENT=$PWD/disco-vm-linux` (an absolute path). The driver falls
back to nothing: given no agent, it refuses. Create checks only the CPU, so a binary
linked against a libc the base lacks fails at create, where the readying
script runs it to shift the image's owners (exit 127), before any guest
boots.

## Configuration

The driver's own fields (`docker.Config`, ADR 26-11-11-215) are flags,
environment variables, or `--driver-config` keys; `disco-vm --help=docker`
lists them. The driver reads none of the variables itself: the command line
does, and an embedder sets `machine.Config.DriverConfig`. `New` refuses a
`host` that is not `unix://` or `tcp://`, and an `agent` that is
not absolute; the agent is checked a regular ELF file before it is read.
Both fields are privileged: they choose the daemon and what runs as root in a guest.

| key | flag | env | default | |
|---|---|---|---|---|
| `host` | `--docker-host` | `DOCKER_HOST` | `unix:///var/run/docker.sock` | `unix://` or `tcp://` without TLS. Docker contexts, `ssh://`, and TLS are not read. |
| `agent` | `--docker-agent` | `DISCO_VM_AGENT` | set by the command line: itself on linux, the linux disco-vm it carries elsewhere | the absolute path of the static linux disco-vm, for the daemon's CPU, that Create puts in the base |

| env | default | |
|---|---|---|
| `DISCO_VM_BASE` | none | the base, an image reference such as `debian:sid` (`machine.Config.Base`); with none, a fresh VM is refused |

`Check` refuses a daemon on cgroup v1, one that runs Windows containers, and a
rootless one, whose user namespace has too few uids to map the guest's 65536.

## Confirmed

On this host (Docker 29.8.2, runc 1.5.1, containerd snapshotter, cgroup v2,
Linux 7.0.11), 2026-10-09, when a registry image was installed as a base
layer and images were built from a spec; what an install did, Create of a
base now does, for each instance:

- `TestConformance` passes from `debian:trixie`: install (about 30 s), boot,
  write, commit, clones that run at once and do not see each other's writes,
  kill, and attach (another process reaches a running guest, and finds one
  that powered itself off stopped).
- No shim: after `run`, no `disco-vm shim` process runs and the instance has
  no `shim.json`. `exec`, `start`, `stop`, and `rm` each attach. A guest's own
  `systemctl poweroff` shows as stopped in the next `ls`.
- `internal/e2e` passes with `DISCO_VM_DRIVER=docker`, about 40 s, and leaves
  no container or image behind. (`TestURL` came after this run.)
- An image built from the since-removed `docs/examples/docker.yaml` runs through `run`, `exec`, `exec -t` (a
  TTY on the guest's own devpts), `exec -u`, `cp`, `stop`, `start`, `rm`, and
  `rmi`. A cold `run` takes 0.6 s, `stop` 0.4 s, and `start` 0.5 s. Writes and
  users survive a stop and start, and another instance of the image sees none
  of them. `apt-get install cron` in a build step leaves cron `active` in the
  instance.
- In the guest, systemd is PID 1 and `systemctl is-system-running` says
  `running`, with journald, logind, and dbus up and no failed units. On the
  host, `ps` shows those processes at uids 16777216 and up.
- An orderly shutdown through the agent powers systemd off, Init exits 0, and
  the container stops.
- A guest's own `systemctl reboot` comes back in the same container, in a
  cgroup made anew, with its writes kept and `systemctl is-system-running`
  `running`.
- Every instance has its own machine ID, of a built image and of the base
  alike, and keeps it across a reboot and a stop and start.

Since ADR 26-10-23-410 (2026-10-24, Docker 29.9, Linux 7.1):
`TestConformance` from `debian:trixie` as a base, readied at Create (about 3
minutes with apt), every subtest but the listed bases'; `internal/e2e` with
the static binary, e2e/base a snapshot of debian:trixie; and by hand, two
generations of snapshots with the first removed and the second run with
both writes, and nothing left on the daemon.

Since ADR 26-11-02-180 (2026-11-02, Docker 29.9.2, Linux 7.1):
`TestConformance` from `debian:trixie`, a-data-volume and a-cache-volume
included, and `internal/e2e` TestVolumes with the static binary; no volume
or container left behind.

Since ADR 26-11-03-606 (2026-11-03, Docker 29.9.2, containerd snapshotter,
Linux 7.1): `TestConformance` with `debian:trixie` as the configured base,
every subtest but the fence's and the ports', which docker refuses (68 s);
by hand, a VM created from a committed one booted and read its writes after
the committed VM was removed, and its own Destroy removed the untagged
image. Nothing was left on the daemon. ⬜ `internal/e2e`.

Since ADR 26-11-03-782 (2026-11-03, Docker 29.9.2, Linux 7.1), with
`$DISCO_VM_DOCKER_ROOT` a scratch directory: `TestConformance` from
`debian:trixie`, a-data-volume, a-cache-volume, and an-upgrade included
(177 s), and `TestUpgradeInterrupted`, an upgrade stopped after each step,
then finished and destroyed (40 s). By hand: a VM made with named volumes
by the binary before the ADR saved its cache, was upgraded to a fresh root,
and read its data (a file of guest uid 1000, kept) and cache with its old
root's writes gone and its named volumes removed; and, under the default
`/var/lib/discobox`, a file the guest's root wrote to its data volume was
uid 16777216 on the host, and `rm` removed the VM's directory. Nothing was
left on the daemon but empty pool directories and keys' locks.

## Not verified yet

- Docker Desktop on macOS and Windows, a remote `tcp://` daemon, and arm64;
  under Docker Desktop, whether its file sharing lets a container bind-mount
  `/var/lib/discobox` in its VM.
- Two helpers on one key at once (the flock), and an upgrade interrupted by
  a crash rather than a failed step.
- SELinux hosts (`label=disable` is passed, but not run against).
- Load: each connection to the agent is a docker exec, and every engine call
  on an instance inspects its container first.

## A pool's host and its members

docker holds no pool's boundary (`Capabilities.Members` is empty): a
container's network is not one. `machine.New` refuses `--pool-host`.

## Not done

- **Proxies.** The docker CLI hands containers the proxy settings in
  `~/.docker/config.json`, but systemd starts services with a clean
  environment, so the agent's `exec` does not see them. `exec -e` passes
  them to a command.
- **No shared directories.** A bind mount would show the guest the host's
  owners, which it does not map; it needs an idmapped mount.
- **No forward** (guest to host), no display.
- **`/proc` virtualisation and a network namespace of the guest's own**, which
  would make the guest look more like a machine. Both are possible without
  `CAP_SYS_ADMIN`: an lxcfs-style FUSE `/proc`, and a network namespace the
  guest owns, joined to the container's by a veth or slirp.
- **sysbox.** Where the daemon has `sysbox-runc`, it could run systemd
  directly, with `/proc` virtualised and a uid range per container. The
  driver does not use it.
