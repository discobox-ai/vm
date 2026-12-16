# pkg/guest

The guest agent (`disco-vm guest`), its client, and the shim's relay. Where
the agent listens is in [pkg/machine](../machine/DESIGN.md#ports-not-guids).

## HTTP between host and agent

Where a driver has an agent, the agent protocol is HTTP/1.1
(`pkg/guest/proto.go`), as every discobox guest service already is.
`guest.Client` is that driver's `machine.Guest`, and the shim serves the same
protocol from its machine (`guest.Relay`) to other processes:

| endpoint | purpose |
|---|---|
| `GET /v1/health`, `GET /v1/info` | readiness, OS/arch/hostname |
| `POST /v1/exec` | upgrades to a framed stream: stdin, stdout, stderr, exit, and a kill and its answer; a request for a terminal is refused (ADR 26-12-03-648) |
| `GET`/`PUT /v1/files` | tar out of and into the guest |
| `POST /v1/shutdown` | orderly power-off or reboot |

Errors before response headers carry a machine sentinel's code in
`Disco-Vm-Error-Code`, shared with served's JSON through `machine.ErrorCode`
and `ErrorSentinel`. The client preserves the message and wraps the named
sentinel for ordinary requests and exec refusals before upgrade. Missing or
unknown codes remain message-only errors; older clients ignore the header,
so `Protocol` stays unchanged. An exec's `FrameError` carries the same code
after its message and a NUL (`errorPayload`), so a sentinel a relayed
process's `Wait` returns (`machine.ErrGuestNotRunning`) reaches the
client's `Wait`; an older client reads the code as part of the message, and
the agent sends none. Other errors after streaming starts remain stream
errors. Relay health calls the machine's `Info`, so an unreachable or stale
machine does not read as healthy.

An exec's `Close` says whether the process is gone (ADR 26-12-09-731): the
client sends `FrameKill`, and the agent answers `FrameKilled` with
`os.Process.Kill`'s result, an exited process being gone (on Windows, which
refuses to terminate one exited and not yet reaped, its handle is asked,
and one the session reaped is gone without a kill).
`FrameExit` and `FrameError` promise the process no longer runs, so a
`Close` after either is nil with no kill. The client waits for the answer
up to `killWait` (45 s), sending the kill and reading the frames itself when
no `Wait` is; a stream that broke first, or no answer, is an error, but a
send that fails still reads what came, since a guest that sent the exit and
hung up fails it (on a Unix socket or vsock; after a TCP reset, Windows has
dropped what was not read). `disco-vm exec`'s first Ctrl-C waits for that
answer, and a second ends it at once. The
relay answers `FrameKill` with its machine's `Close`, and when its
machine's `Wait` fails it closes the process before its `FrameError`,
sending a `FrameKilled` with the error first if that close failed. The
agent and the relay say they answer with `Disco-Vm-Exec-Kill: 1` on their
101 (`KillHeader`), so `Protocol` stays 1: to one from before, which still
kills when the connection closes, a `Close` sends no kill and says at once
that it cannot confirm one.

The guest, not the hypervisor, powers itself off: the agent where there is
one, systemd on boxd. A vz stop request reaches macOS as a power-button press,
and macOS answers it by sleeping. HCS has no graceful path for a stock Windows
guest at all. So Kill is only the fallback.

The agent is a boot-start service (SYSTEM on Windows, root launchd daemon on
macOS). It is up before any user logs on, and a command can drop to a user
with `exec -u`. On Windows it builds each process's environment from the registry
(`CreateEnvironmentBlock`), so a toolchain one `exec` installs is on
PATH for the next.

`/v1/info` reports `guest.Protocol`, the protocol's own version, which moves
whenever a host and an agent on either side of a change cannot work
together. A driver that hands the guest its agent at every boot (vz's Linux
guests) refuses an agent that reports another (`guest.CheckProtocol`). It is
not the build's version, which is the main module's: an embedder's in a
program that embeds the engine.

## The Linux guest image

`pkg/guest/linux` is disco-vm's Linux base (ADR 26-10-31-990): a Dockerfile
whose final `FROM scratch` stage is the artifact set `vmlinux`
(uncompressed), `initrd.img`, and `root.ext4` (raw), for `linux/arm64` (vz)
and `linux/amd64` (hcs; an Intel Mac). It is discobox's `vm-image` pipeline
with disco-vm's content:

- **Ubuntu 26.04 LTS (resolute), its kernel too**, on the Taskfile's pin
  (the root [DESIGN.md](../../DESIGN.md#ubuntu-one-lts-read-from-fast-mirrors)):
  the image built from this tree gives vz and hcs Ubuntu's
  `linux-image-virtual` (7.0 in `resolute-updates`), and the root's apt reads
  the mirror list its build read. libkrun boots libkrunfw's kernel instead.
  Ubuntu's `ubuntu` account (uid 1000, in sudo) is removed. The published
  `linuximage.DefaultBase` is `linux/v3`, built from this source.
- **A general Ubuntu machine** with systemd, nftables, and nothing else: no
  Docker, nothing of discobox's. A caller shapes it through exec and copy, as
  discobox applies its pool-agent bundle (discobox ADR 26-10-23-551). Its
  apt keeps the build's mirror list, and `/usr/local/sbin/apt-get-retry`,
  which the build's apt steps ran through, stays beside it; nothing in the
  guest calls it (the root DESIGN.md, Ubuntu). The published `linux/v3`
  predates the script.
- **nftables**, so a caller can fence the guest's network before it comes
  up (discobox ADR 26-11-11-963 §6): the `nft` tool, the kernel's nf_tables
  with connection tracking (a module of Ubuntu's kernel, built into
  libkrun's), and the package's `nftables.service` enabled, which loads
  `/etc/nftables.conf` before `network-pre.target` on every boot. The image
  keeps the package's own `nftables.conf`, which admits everything; a caller
  saves its rule set there. The unit only wants `network-pre.target`, so a
  rule set that fails to load leaves the network up with no fence: a caller
  reads it back, and orders what depends on it after `nftables.service` with
  a `Requires=` of its own (discobox ADR 26-10-31-206 §1).
- **No agent baked in.** A boot appends the host's agent to the initrd. The
  init-bottom hook `disco-vm-agent` moves it to `/run/disco-vm`, a tmpfs of
  its own because initramfs-tools mounts `/run` noexec and the root keeps
  that mount, with the `cp` and `chmod` a build hook puts in the initrd, since
  one with no busybox has neither (Ubuntu's `initramfs-tools-core` depends on
  `busybox-initramfs`, so this one has busybox too, but the hook does not
  rely on it); `disco-vm-guest.service` runs it.
- **A writable root of the instance's own**, grown online into its disk
  (`x-systemd.growfs` on `/`), with an empty `/etc/machine-id` that the
  command line's `systemd.machine_id` fills.
- **DHCP by MAC** on `en* eth*`, and `systemd-networkd-wait-online` enabled
  but skipped when the command line says `disco-vm.nic=0`, so a guest with no
  network device reaches `network-online.target` at once instead of failing
  it 30 seconds in.
- **A wedged guest resets.** The command line (`linuximage.Cmdline`, the same
  for vz and libkrun) has `panic=5`, so a panicked kernel resets and the
  hypervisor sees a stop, and `nmi_watchdog=panic,1`, so a hard lockup (a
  CPU that takes no interrupt for 10 s) panics rather than leaving a guest
  that reports as running wedged for good: Ubuntu's kernel defaults it to a
  warning. The `1` turns the detector on where Linux turns it off, in an x86
  KVM guest (libkrun), for fear of false positives on an overcommitted host:
  a host that stalls one vCPU for 10 s while another runs resets the guest.
  Soft lockups (20 s) and RCU stalls (60 s on Ubuntu's kernel, 59 s on
  libkrun's) stay warnings, since a host can deschedule a vCPU past them.
  libkrun's kernel (from `krun-kernel.config`) detects hard lockups with the
  buddy detector: each CPU watches the next one's timer interrupts, so it
  needs two CPUs and no guest PMU, and catches a vCPU the host stops.
  Ubuntu's kernel, on both architectures, builds only the perf detector, a
  PMU counter's NMI on the CPU itself, which runs only where the hypervisor
  gives the guest a PMU whose interrupt it can take as an NMI. `linux/v3`
  on vz logs `watchdog: NMI not fully supported` and `Hard watchdog
  permanently disabled`, and reads `nmi_watchdog` 0. So **a vz guest of
  this image does not reset on a hard lockup**. Whether vz gives a PMU at
  all is unread: the same line prints when one exists and GICv3 pseudo-NMI
  is off, as it is without `irqchip.gicv3_pseudo_nmi=1`. The owner chose
  Ubuntu's kernel unchanged over building one with the buddy detector
  (2026-12-01, #185), giving up the reset #113 added on Debian's arm64
  kernel.
- **The clock** stepped from the PL031 RTC every 30 seconds where there is
  one, since a Mac that slept leaves the guest behind.
- **Hardware** is virtio and Hyper-V's synthetic devices: whole driver
  classes neither can attach are deleted, `drivers/scsi` (hv_storvsc) kept,
  and the initrd built from a module list with initramfs-tools (Ubuntu's
  default generator is dracut), compressed with zstd, which both Ubuntu's
  kernel and libkrun's unpack. arm64's bare-metal device trees (about
  100 MiB) are deleted too.

`assemble` builds the artifact set inside the image build (`mkfs.ext4 -d`
needs no loop device or privilege), extracting the amd64 ELF from its
bzImage, unwrapping the arm64 Image from Ubuntu's EFI stub (its `.linux`
section, an EFI zboot image whose payload is zstd), and leaving no kernel in
the root. It writes `packages.txt`, the root's packages, beside the
artifacts. `verify` then checks the kernel's form, that the root carries
none, the root's label, units, fstab, nftables, mirror list, and accounts,
`packages.txt`, and the initrd's hook, tools, and compression, so a broken image fails
its build rather than booting to a blank console. `go tool task build:linux-guest`
builds it for this host, and a `linux/vN` tag publishes both architectures
as `ghcr.io/discobox-ai/disco-vm-linux:vN` (`release:linux-guest`), whose
digest is pinned in `linuximage.DefaultBase` by hand. The release builds
both in one Depot build, each on a builder of its own architecture, never
under emulation: sid's systemd 262.2-1 postinst crashed binfmt qemu-aarch64
on an amd64 runner. CI makes the same build on every change
(`build:linux-guest:depot`), without the push. The image ships on its own
line, so a guest fix needs no disco-vm release. The command line, the hook's
path, and the unit are a contract
between the two: a change ships the base first, then the pin.
