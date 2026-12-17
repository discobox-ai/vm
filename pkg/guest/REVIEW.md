# pkg/guest review

- **A tool an initrd hook runs is one a build hook copies in, never one
  assumed from busybox.** initramfs-tools without busybox ships klibc's tools
  alone, which have no `cp` or `chmod`: a hook that needs a tool puts it in
  with `copy_exec` from a build hook (`linux/disco-vm-agent-hook`), and
  `verify` checks the initrd holds it. The first boot of the sid base found
  this. Ubuntu's `initramfs-tools-core` depends on `busybox-initramfs`, so
  today's initrd has busybox, but whether a distribution brings it is not a
  constant.
- **The Linux base's initrd compression is what `verify` reads, not what
  `initramfs.conf` says.** `update-initramfs` falls back to gzip, with only a
  warning, when the compressor `COMPRESS` names is not in the root: the base
  shipped gzip under `COMPRESS=zstd` until its root carried `zstd`. A change to the root's packages
  or to `COMPRESS` is judged by `verify`'s check of the built initrd.
- **A `verify` check reads its tool's own exit status, never a pipeline's,
  and is shown failing on a bad artifact as well as passing on a good one.**
  `sh` has no `pipefail`, so `$(tool | tail | cut) || fail` sees only `cut`.
  The initrd's compression check first walked early archives with GNU `cpio`
  in 512-byte blocks, which sid's mkinitramfs (3cpio, 4-byte padding) broke,
  and its 3cpio replacement first ignored 3cpio's own failure.
- **Nothing runs from `/run` in the Linux base.** initramfs-tools mounts it
  noexec, and the root keeps that mount. The agent runs from `/run/disco-vm`,
  a tmpfs the init-bottom hook mounts for it; a second boot of the base found
  this.
- **Nothing pulls in `network-online.target` in the base itself**, so
  `systemd-networkd-wait-online` runs only once a unit wants that target (a
  bundle's). A check of its condition starts the target, or it proves
  nothing.
- **`guest.Protocol` moves with any change a host and an agent of either
  side cannot both speak.** vz's Linux guests refuse an agent of another
  protocol at every boot, so forgetting to move it is a guest that answers
  and then misbehaves.
- **`hardlockup_panic` reading 1 does not mean a hard lockup resets the
  guest.** The sysctl is set by the command line whether or not a detector
  runs: Linux turns the detector off in an x86 KVM guest, and the perf
  detector does not start without a guest PMU. Check `nmi_watchdog` reads 1
  and dmesg shows the detector starting, and prove the reset by stopping one
  vCPU thread from the host (the buddy detector catches that; the perf one
  cannot, since its NMI runs on the stopped CPU).
- **A kernel boot line names a hardware cause only after it is read against
  the source that prints it.** arm64's `NMI not fully supported` prints with
  no PMU and with a PMU while GICv3 pseudo-NMI is off, so it alone does not
  say a hypervisor gives no PMU. Read `hw perfevents` in dmesg or
  `/sys/bus/event_source/devices/armv8_pmuv3*` before saying so. This is the
  second watchdog claim in the proof table that went past its evidence.
- **An exec session's relay never closes its connection with the client's
  frames unread.** A close over unread input resets the connection, and
  Windows then drops what the client has not read yet: the last frame, an
  exit code or a `FrameError` and its sentinel. `relayExec` closes its
  sending side, drains until the client hangs up (`relayDrain` at most),
  and closes then. A relay test whose process returned at once lost its
  `FrameError` on Windows CI alone (vm#244).
- **`FrameExit` and `FrameError` promise the process no longer runs.** The
  client's `Close` is nil after either without a kill, so a sender that
  cannot promise it (the relay, after its machine's `Wait` failed) closes
  the process first and sends a `FrameKilled` with the close's error before
  the end frame. A new sender of either frame keeps that promise.
- **Nothing `Close` waits on is unbounded.** Its kill shares the session's
  send lock with stdin, and a guest that stops reading the session (its
  process not reading stdin) holds a `Write` there for good: the first
  version of `FrameKill` sent under that lock before `killWait` started,
  and hung `Close`, and with it a cancelled `machine.Run`, for ever.
- **A test never reads past a reset.** Windows drops what a connection
  received but did not read once a reset arrives, so a test that resets
  (`SetLinger(0)`) and then expects the last frame passes on Linux and fails
  on Windows CI. The relay's drain (vm#244) and `Close`'s read after a
  failed send (vm#292's first test) both met this: make the hang-up a
  connection whose writes fail instead.
- **A raw socket call here retries `EINTR` itself.** Package net does that for
  its own sockets, and `listen_unix.go`'s vsock ones are not its. Linux's
  `AF_VSOCK` answers a pending signal with `EINTR` from a non-blocking
  `accept` with nothing queued, whatever `SA_RESTART` says, and the agent
  takes `SIGCHLD` and `SIGURG` all the time. One reached `http.Server.Serve`,
  which ended the agent, and every stream was reset until systemd started it
  again (vm#305).
- **A test's Unix socket goes in a short `os.MkdirTemp` directory, never
  `t.TempDir()`.** Darwin's socket path is 104 bytes at most, and a macOS
  `TMPDIR` with a long test name in it is over.
- **A failed `accept(2)` is returned as a `*net.OpError`, as package net does.**
  `http.Server.Serve` retries only a `net.Error` that says it is temporary,
  asserted and not unwrapped; any other ends the server, and with it the
  agent.
