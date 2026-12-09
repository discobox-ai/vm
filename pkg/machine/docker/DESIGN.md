# pkg/machine/docker

A Linux guest can be a container instead of a VM: systemd is its init, its
root has every capability over the guest, and on the host it is an
unprivileged uid. Docker offers a user namespace only for a whole daemon, so
the driver makes one per container, without `--privileged` or an added
capability. See [docs/drivers/docker.md](../../../docs/drivers/docker.md).

- **The container's PID 1 is `disco-vm docker-init`.** It hands the
  container's cgroup to the guest, starts systemd in new user, mount, pid,
  cgroup, uts, and ipc namespaces with guest uids 0-65535 at host uid
  16777216 and up, and ends the container when systemd powers off. The
  container runs with seccomp, AppArmor, and Docker's masked `/proc` paths
  off, and a writable cgroup: what protects the host is the user namespace.
- **The base is a configured registry image, shifted once per fresh VM**
  (`machine.Config.Base`, the command line's `$DISCO_VM_BASE`; ADR
  26-11-03-606). There is no install, and with no base a fresh VM is
  `ErrUnsupported`. A fresh Create pulls the image, adds systemd and the
  agent (the configuration's `agent`, `$DISCO_VM_AGENT` to the command line,
  which sets it to itself on linux and to the linux disco-vm it carries
  elsewhere; the driver falls back to nothing), chowns its files into
  the guest's uids, and commits that as the VM's own Docker image,
  `disco-vm-base:<pool>--<name>--<random>`, which Destroy removes with
  every other such tag of the name older than a readying could be that no
  container runs. The container that readies it is listed as a VM while it
  runs, so one a crash leaves can be removed. A committed VM is written by
  the guest, in its uids already, so `docker commit` is the commit. The
  container's root directory is the exception: Docker makes it for each
  container, as the host's root, so docker-init chowns it at every start.
- **A committed VM is a Docker image, and its container is removed.**
  Commit `docker commit`s the stopped container as
  `disco-vm-vm:<pool>--<name>`, labeled `ai.discobox.vm.committed` with
  its name, size, and the committed VM it came from, then removes the
  container and its directories. A VM created from it is a container of that
  image, by ID, so it stands alone: removing the committed VM removes its
  tag with `force`, which the daemon turns into an untag while a container
  runs it, and that container's Destroy removes the untagged image. A name
  is the pool's across containers and committed images: Create refuses
  one either holds, and checks again once its container is made. The
  driver tells a committed VM by its ID, the image's `sha256:...`; the
  seam reports no committed mark, which is the caller's to record. Boot,
  Start and Commit of one are `ErrCommitted`, and Attach and
  Service `ErrNotRunning`: an image has no container to run.
- **The daemon owns everything.** It owns a running guest, so there is no
  shim, and every command attaches by inspecting the container. A machine
  waits on the container only once something asks whether it stopped. And it
  keeps what the driver knows (ADR 26-10-23-417): a VM is a container
  `dvm-<pool>--<name>` labeled with its name, size, and the
  committed VM it came from, and a committed VM the Docker image above.
- **A pause is `docker pause`** (`Capabilities.Pause`): the daemon's cgroup
  freezer holds every process in the container, a paused container reads
  as paused, and `Start` unpauses it. A container reads its host's clock,
  so its time is current once unpaused.
- **The daemon is a connection the driver is given** (`Daemon`; ADR
  26-11-04-412 §3). `New` reaches the one its configuration's
  `host` names (`HostDaemon`: a Unix socket or plain TCP, its connections
  kept idle between requests; the command line reads `$DOCKER_HOST` for it,
  ADR 26-11-11-215); `NewWithDaemon` takes any other, and refuses a
  configuration that also names a host. Ordinary requests and
  hijacked exec streams both dial through it, and a connection must
  half-close. `GuestDaemon` reaches a daemon inside a running guest through
  its agent: each connection is an Exec of the guest's own `disco-vm pipe`
  to the daemon's address (`HostDaemonAddress` in a Docker host VM), ready
  once the relay writes `guest.PipeReady`, a relay that fails first a dial
  error with its exit status and stderr. Its requests keep no connection
  idle, and closing one kills and reaps its relay. It opens no port.
- **The guest's operations are the agent's**, reached by a docker exec of
  `disco-vm pipe` for each connection, on the container's side of the
  namespace, which reaches the agent's root-only socket through the guest's
  root directory. No other guest port is dialed: the service's ingress URL
  is a port the daemon publishes on its host's loopback, and none for a
  daemon reached over `tcp://` at a host that is not a loopback one, whose
  loopback this process does not reach (`Daemon.Remote`; ingress then
  `URLNever`),
  and its pool URL is the service port at the container's IPv4 address on
  its network, where another container dials it, and none for a container
  with no IPv4 address (ADR 26-10-29-129, ADR 26-11-14-610). There is no egress fence.
- **Workspaces live on the container root** (ADR 26-12-09-169). Commit
  captures the root. Boot, Commit and Destroy refuse legacy VM volumes
  or unfinished root replacements until migration. Old containers and
  images still resolve by their existing identities.
- **It is not a VM.** The kernel is the host's, `/proc` shows the host's
  resources, and the network namespace is Docker's, which the guest cannot
  reconfigure. The driver lists cold clones only, because a cold boot takes
  under a second.
