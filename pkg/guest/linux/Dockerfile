# check=skip=InvalidDefaultArgInFrom
# disco-vm's Linux guest image (ADR 26-10-31-990): a base vz boots with
# VZLinuxBootLoader, and hcs will with direct kernel boot.
#
# It is discobox's vm-image pipeline (discobox ADR 0062 §6, §8; ADR 0101) with
# disco-vm's content: a general Ubuntu machine with systemd and nftables,
# whose root is the instance's own and writable, and which runs the disco-vm
# agent a boot hands it in its initrd. No Docker, nothing of discobox's, and no
# agent baked in: a boot appends the host's, so the protocol ships to both ends
# at once.
#
# The final stage is the artifact set: vmlinux (uncompressed), initrd.img, and
# root.ext4 (raw). Built for linux/arm64 (vz on Apple silicon) and linux/amd64
# (hcs; an Intel Mac), with no per-architecture branch but the kernel's form.
# The amd64 variant also carries krun/vmlinux, the kernel libkrun boots (ADR
# 26-11-03-530 §5), built in krun-kernel/, its own build context (ADR
# 26-12-15-101 §1). This build takes it as the named context krun-kernel:
# that target in the same bake graph when built from source, or a directory
# holding krun/ (CI's prebuilt, or an empty one for arm64). go tool task
# build:linux-guest passes it.
#
# Every stage is Ubuntu 26.04 LTS (resolute), its apt reading the release's
# live pockets from the ordered mirror list for its architecture (the root
# DESIGN.md, Ubuntu), and the kernel vz and hcs boot is Ubuntu's
# linux-image-virtual. libkrun's kernel is the one exception: libkrunfw's,
# built in krun-kernel/ on Ubuntu. Build through go tool task, which passes
# UBUNTU_IMAGE, and go tool task check:ubuntu holds every copy of the mirror
# list setup to one text.
# UBUNTU_IMAGE has no default, so the Taskfile names it alone (the check
# directive above skips the warning that gives).
ARG UBUNTU_IMAGE

# The stages on the target platform start here, with apt reading the mirror
# list. Every entry is plain http: the image has no CA certificates to check
# TLS with before apt installs them, and apt verifies every index against
# Ubuntu's archive key, whichever host served it. Ubuntu's Release files carry
# no Valid-Until, so the moving pockets (-updates, -security) get
# Valid-Until-Max: apt refuses one dated more than a week ago, so no host can
# replay an older, validly signed index of them. The frozen release pocket is
# dated its release day and stays out of that. The guest keeps the list, so
# its own apt reads the same mirrors.
FROM ${UBUNTU_IMAGE} AS ubuntu
RUN set -eu \
    && case "$(dpkg --print-architecture)" in \
        amd64) first=http://mirrors.edge.kernel.org/ubuntu second=http://ftp.osuosl.org/pub/ubuntu third=http://azure.archive.ubuntu.com/ubuntu ;; \
        arm64) first=http://mirrors.mit.edu/ubuntu-ports second=http://azure.ports.ubuntu.com/ubuntu-ports third=http://ports.ubuntu.com/ubuntu-ports ;; \
        *) echo "no Ubuntu mirror for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac \
    && mkdir -p /etc/apt/mirrors \
    && printf '%s\tpriority:1\n%s\tpriority:2\n%s\tpriority:3\n' "$first" "$second" "$third" > /etc/apt/mirrors/ubuntu.list \
    && printf '%s\n' 'Types: deb' 'URIs: mirror+file:/etc/apt/mirrors/ubuntu.list' \
        'Suites: resolute' 'Components: main universe' \
        'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' '' \
        'Types: deb' 'URIs: mirror+file:/etc/apt/mirrors/ubuntu.list' \
        'Suites: resolute-updates resolute-security' 'Components: main universe' \
        'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' 'Valid-Until-Max: 604800' \
        > /etc/apt/sources.list.d/ubuntu.sources \
    && printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "5";' > /etc/apt/apt.conf.d/80-disco-vm-apt \
    && printf '%s\n' \
        '#!/bin/sh' \
        '# apt-get-retry update | install | full-upgrade ARGS: apt-get, riding out an Ubuntu mirror that is down or mid-sync (disco-vm, DESIGN.md, Ubuntu).' \
        'set -u' \
        'list=${APT_RETRY_LIST:-/etc/apt/mirrors/ubuntu.list}' \
        'helper=${APT_RETRY_HELPER:-/usr/lib/apt/apt-helper}' \
        'attempts=${APT_RETRY_ATTEMPTS:-3}' \
        'limit=${APT_RETRY_LIMIT:-150}' \
        'pause=${APT_RETRY_WAIT:-10}' \
        'case "${1-}" in update | install | full-upgrade) ;; *) echo "usage: apt-get-retry update | install | full-upgrade ARGS..." >&2; exit 2 ;; esac' \
        'suite=$(sed -n "s/^VERSION_CODENAME=//p" /etc/os-release)' \
        'tmp=$(mktemp -d)' \
        'cp "$list" "$tmp/list"' \
        'restore() { cp "$tmp/list" "$list"; rm -rf "$tmp"; }' \
        'trap restore EXIT' \
        'trap "exit 130" INT TERM' \
        'order() {' \
        '  : >"$tmp/up"' \
        '  : >"$tmp/down"' \
        '  cut -f1 "$tmp/list" | grep . | while read -r mirror; do' \
        '    if timeout 5 "$helper" -o Acquire::Retries=0 -o APT::Sandbox::User=root download-file "$mirror/dists/$suite/InRelease" "$tmp/InRelease" >/dev/null 2>&1; then' \
        '      echo "$mirror" >>"$tmp/up"' \
        '    else' \
        '      echo "$mirror" >>"$tmp/down"' \
        '    fi' \
        '    rm -f "$tmp/InRelease"' \
        '  done' \
        '  if [ -s "$tmp/up" ]; then' \
        '    while read -r mirror; do echo "apt-get-retry: $mirror did not serve $suite InRelease within 5s; attempt $1 leaves it out" >&2; done <"$tmp/down"' \
        '  else' \
        '    echo "apt-get-retry: no mirror served $suite InRelease within 5s; attempt $1 reads them all" >&2' \
        '    cut -f1 "$tmp/list" | grep . >"$tmp/up"' \
        '  fi' \
        '  skip=$((($1 - 1) % $(wc -l <"$tmp/up")))' \
        '  { tail -n +$((skip + 1)) "$tmp/up"; head -n "$skip" "$tmp/up"; } | { i=0; while read -r mirror; do i=$((i + 1)); printf "%s\tpriority:%d\n" "$mirror" "$i"; done; } >"$list"' \
        '  echo "apt-get-retry: attempt $1 of $attempts reads $(cut -f1 "$list" | paste -sd" " -)" >&2' \
        '}' \
        'retry() {' \
        '  n=1' \
        '  refresh=' \
        '  while :; do' \
        '    order "$n"' \
        '    step=$1' \
        '    if [ -n "$refresh" ]; then' \
        '      step=update' \
        '      timeout --kill-after=10 "$limit" apt-get update --error-on=any && step=$1 && timeout --kill-after=10 "$limit" apt-get "$@" && return 0' \
        '    else' \
        '      timeout --kill-after=10 "$limit" apt-get "$@" && return 0' \
        '    fi' \
        '    status=$?' \
        '    why="failed with status $status"' \
        '    [ "$status" -ne 124 ] || why="took over ${limit}s"' \
        '    echo "apt-get-retry: apt-get $step $why, attempt $n of $attempts" >&2' \
        '    if [ "$1" != update ]; then refresh=1; [ "$step" = update ] || [ "$status" -ne 124 ] || refresh=; fi' \
        '    [ "$n" -lt "$attempts" ] || return "$status"' \
        '    sleep $((pause * n))' \
        '    n=$((n + 1))' \
        '  done' \
        '}' \
        'if [ "$1" = update ]; then' \
        '  retry update --error-on=any' \
        '  exit' \
        'fi' \
        'step=$1' \
        'shift' \
        'retry "$step" --download-only "$@" || exit' \
        'restore' \
        'trap - EXIT' \
        'exec apt-get "$step" "$@"' \
        > /usr/local/sbin/apt-get-retry \
    && chmod 0755 /usr/local/sbin/apt-get-retry \
    && echo "apt reads $first, then $second, then $third"

FROM ubuntu AS rootfs
ARG TARGETARCH

RUN printf '%s\n' \
        'path-exclude /usr/share/doc/*' \
        'path-exclude /usr/share/info/*' \
        'path-exclude /usr/share/locale/*' \
        'path-exclude /usr/share/man/*' \
        > /etc/dpkg/dpkg.cfg.d/01-disco-vm-nodoc

# The kernel is Ubuntu's linux-image-virtual, the newest resolute-updates has.
# initramfs-tools is named because Ubuntu's default initramfs generator is
# dracut, and the initrd below is built from initramfs-tools' module list.
RUN cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry full-upgrade -y \
    && apt-get-retry install -y --no-install-recommends \
        ca-certificates \
        dbus \
        e2fsprogs \
        initramfs-tools \
        iproute2 \
        kmod \
        linux-image-virtual \
        nftables \
        systemd \
        systemd-resolved \
        systemd-sysv \
        udev \
        util-linux \
        zstd \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Ubuntu's kernel carries a module for every device Ubuntu supports. This
# guest's hardware is virtio on vz and Hyper-V's synthetic devices on hcs, so
# whole classes describe hardware that cannot appear. drivers/scsi stays:
# Hyper-V's disk (hv_storvsc) is there. On arm64 the modules package also
# carries a device tree for every board the kernel boots on bare metal (about
# 100 MiB); a hypervisor describes this guest's hardware itself, so they go
# too. The virtual flavour's modules cover netfilter, conntrack, bridge, veth,
# overlay, vsock and virtio, so linux-modules-extra is not installed.
RUN set -eux; \
    modules=$(ls -d /usr/lib/modules/*); \
    for class in \
        drivers/ata drivers/atm drivers/bcma drivers/bluetooth drivers/firewire \
        drivers/gnss drivers/gpu drivers/iio drivers/infiniband drivers/isdn \
        drivers/leds drivers/media drivers/memstick drivers/mmc drivers/mtd \
        drivers/net/ethernet drivers/net/wireless drivers/nvme drivers/parport \
        drivers/pcmcia drivers/platform drivers/ssb drivers/staging \
        drivers/thunderbolt drivers/usb drivers/w1 sound; \
    do \
        rm -rf "$modules/kernel/$class"; \
    done; \
    depmod -a "$(basename "$modules")"; \
    rm -rf "/usr/lib/firmware/$(basename "$modules")/device-tree"
RUN rm -rf /usr/lib/udev/hwdb.bin /usr/lib/udev/hwdb.d

# Ubuntu's image carries a login account, ubuntu (uid 1000, in sudo). An
# account with sudo nobody asked for has no business in a general machine
# whose accounts are its user's.
RUN userdel --remove ubuntu

# The initrd mounts an ext4 root on a virtio disk (vz) or a Hyper-V one (hcs),
# and carries the hook that moves the agent a boot appends. Names built into
# the kernel on an architecture are ignored there. It is zstd, which both
# kernels unpack: update-initramfs falls back to gzip, with only a warning,
# when the root has no zstd, so the package list carries it and verify checks.
COPY --chmod=0755 disco-vm-agent /etc/initramfs-tools/scripts/init-bottom/disco-vm-agent
COPY --chmod=0755 disco-vm-agent-hook /etc/initramfs-tools/hooks/disco-vm-agent
RUN set -eux; \
    printf '%s\n' ext4 virtio_blk virtio_console virtio_mmio virtio_pci \
        hv_vmbus hv_storvsc \
        > /etc/initramfs-tools/modules; \
    sed -i 's/^MODULES=.*/MODULES=list/; s/^COMPRESS=.*/COMPRESS=zstd/' /etc/initramfs-tools/initramfs.conf; \
    grep -q '^MODULES=list$' /etc/initramfs-tools/initramfs.conf; \
    if ls /boot/initrd.img-* >/dev/null 2>&1; then update-initramfs -u -k all; else update-initramfs -c -k all; fi

# A headless guest has no seats or consoles to log in at; these fail or loop on
# the serial console, the one record a guest that never answered leaves.
# logind's varlink socket goes with it: systemd starts that socket on its own,
# and with the service masked it fails to listen, a red line on every boot.
RUN systemctl mask \
        console-getty.service \
        getty.target \
        systemd-firstboot.service \
        systemd-logind.service \
        systemd-logind-varlink.socket \
        systemd-networkd-persistent-storage.service \
    && : > /etc/machine-id

COPY 10-disco-vm.network /etc/systemd/network/10-disco-vm.network
COPY wait-online.conf /etc/systemd/system/systemd-networkd-wait-online.service.d/10-disco-vm.conf
COPY disco-vm-guest.service /etc/systemd/system/disco-vm-guest.service
COPY --chmod=0755 disco-vm-sync-clock /usr/local/sbin/disco-vm-sync-clock
COPY disco-vm-timesync.service /etc/systemd/system/disco-vm-timesync.service
COPY disco-vm-timesync.timer /etc/systemd/system/disco-vm-timesync.timer
COPY fstab /etc/fstab
# The explicit enable of wait-online is the guarantee: Ubuntu's preset enables
# it too, and a preset is a third party's switch. nftables.service loads
# /etc/nftables.conf before network-pre.target on every boot, so a rule set a
# user of the base saves there loads before the network comes up. A failed load
# does not hold the network back; a user that needs the fence requires the unit.
# The nftables package's own nftables.conf, which this base keeps, admits
# everything.
RUN mkdir -p /var/lib/disco-vm \
    && systemctl enable \
        disco-vm-guest.service \
        disco-vm-timesync.timer \
        nftables.service \
        systemd-networkd.service \
        systemd-networkd-wait-online.service \
        systemd-resolved.service

FROM ubuntu AS assemble
ARG TARGETARCH
# 3cpio is verify's, which reads the initrd's archives with it.
RUN cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry full-upgrade -y \
    && apt-get-retry install -y --no-install-recommends 3cpio e2fsprogs gzip initramfs-tools-core lz4 xz-utils zstd \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
COPY --from=rootfs / /rootfs
COPY --chmod=0755 assemble verify /usr/local/sbin/
# The krun-kernel context's krun/ alone, for amd64 alone: libkrun on arm64 is
# deferred (ADR 26-11-03-530 §10), and a prebuilt's directory holds a record
# beside krun/. verify fails an amd64 image without it.
RUN --mount=from=krun-kernel,target=/krun-in \
    TARGETARCH="$TARGETARCH" assemble /rootfs /out \
    && if [ "$TARGETARCH" = amd64 ]; then cp -r /krun-in/krun /out/krun; fi \
    && TARGETARCH="$TARGETARCH" verify /out

FROM scratch
COPY --from=assemble /out/ /
