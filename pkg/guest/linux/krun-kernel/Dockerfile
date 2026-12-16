# check=skip=InvalidDefaultArgInFrom
# The kernel libkrun boots (ADR 26-11-03-530 §5), in a build context of its
# own (ADR 26-12-15-101 §1), so a hash of this directory and the build's
# arguments keys it: libkrunfw's kernel source, patches, and configuration at
# a pinned release, with what the guest needs added (krun-kernel.config) and
# one patch of disco-vm's (krun-kernel-poweroff.patch: libkrun's machine has
# no ACPI, so a power-off is a reset, its one way out). libkrun boots no
# kernel without libkrunfw's patches, so it cannot boot Ubuntu's.
#
# Built for linux/amd64 (libkrun on arm64 is deferred, ADR 26-11-03-530 §10),
# on the build platform, cross-compiling when that is not amd64. The final
# stage is krun/vmlinux and krun/version, which the guest image
# (../Dockerfile) carries as its amd64 krun/. Another target platform installs
# and builds nothing and is empty: the two-platform Depot build gives the
# kernel the guest's platforms, since buildx takes a target as another's
# context only when both build on the same builders, and Depot builds each
# platform on its own. Build through go tool task,
# which passes UBUNTU_IMAGE: build:linux-guest builds it in the guest's own
# bake graph, or takes CI's prebuilt of its key.
# UBUNTU_IMAGE has no default, so the Taskfile names it alone (the check
# directive above skips the warning that gives).
ARG UBUNTU_IMAGE

FROM --platform=$BUILDPLATFORM ${UBUNTU_IMAGE} AS build
ARG TARGETARCH
ARG BUILDARCH
# libkrunfw and the kernel it names, each pinned by its SHA-256.
ARG LIBKRUNFW_VERSION=5.6.2
ARG LIBKRUNFW_SHA256=df45d649fcbd07a4d0ca03fa836b2f640fdcf9b40187f3eb7023259c6e83d582
ARG KERNEL_VERSION=6.12.109
ARG KERNEL_SHA256=5484e552a334e15019f4aeba89e5b58f04651cf2f4e24e04de9f152f1c38e3fa
# apt reads the mirror list, which every stage on the pin writes alike (the
# root DESIGN.md, Ubuntu); this stage runs on the build platform, so it
# writes its own.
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
# Another target platform installs nothing (see above).
RUN cat /etc/apt/mirrors/ubuntu.list \
    && if [ "$TARGETARCH" = amd64 ]; then \
        apt-get-retry update \
        && apt-get-retry full-upgrade -y \
        && apt-get-retry install -y --no-install-recommends \
            bc bison ca-certificates curl flex gcc libc6-dev libelf-dev libssl-dev make patch python3 xz-utils \
            $([ "$BUILDARCH" = amd64 ] || echo gcc-x86-64-linux-gnu) \
        && apt-get clean \
        && rm -rf /var/lib/apt/lists/*; \
    fi
COPY krun-kernel.config krun-kernel-poweroff.patch /src/
RUN set -eux; \
    mkdir -p /out; \
    [ "$TARGETARCH" = amd64 ] || exit 0; \
    cd /src; \
    curl -fsSL -o libkrunfw.tar.gz "https://github.com/containers/libkrunfw/archive/refs/tags/v${LIBKRUNFW_VERSION}.tar.gz"; \
    echo "$LIBKRUNFW_SHA256  libkrunfw.tar.gz" | sha256sum -c -; \
    tar xzf libkrunfw.tar.gz; \
    fw="/src/libkrunfw-${LIBKRUNFW_VERSION}"; \
    kernel="linux-${KERNEL_VERSION}"; \
    [ "$(sed -n 's/^KERNEL_VERSION = //p' "$fw/Makefile")" = "$kernel" ] || { echo "krun kernel: libkrunfw ${LIBKRUNFW_VERSION} names another kernel than ${kernel}" >&2; exit 1; }; \
    curl -fsSL -o kernel.tar.xz "https://cdn.kernel.org/pub/linux/kernel/v6.x/${kernel}.tar.xz"; \
    echo "$KERNEL_SHA256  kernel.tar.xz" | sha256sum -c -; \
    tar xJf kernel.tar.xz; \
    cd "$kernel"; \
    for patch in $(find "$fw/patches" -name '0*.patch' | sort) /src/krun-kernel-poweroff.patch; do patch -s -p1 <"$patch"; done; \
    cross=; [ "$BUILDARCH" = amd64 ] || cross=x86_64-linux-gnu-; \
    cp "$fw/config-libkrunfw_x86_64" .config; \
    ARCH=x86_64 scripts/kconfig/merge_config.sh -m .config /src/krun-kernel.config; \
    make ARCH=x86_64 CROSS_COMPILE="$cross" olddefconfig; \
    grep -E '^(CONFIG_|# CONFIG_.* is not set$)' /src/krun-kernel.config | while read -r want; do \
        grep -qx "$want" .config || { echo "krun kernel: olddefconfig changed $want" >&2; exit 1; }; \
    done; \
    make ARCH=x86_64 CROSS_COMPILE="$cross" KBUILD_BUILD_TIMESTAMP="libkrunfw ${LIBKRUNFW_VERSION}" \
        KBUILD_BUILD_USER=disco-vm KBUILD_BUILD_HOST=disco-vm -j"$(nproc)" vmlinux; \
    mkdir -p /out/krun; cp vmlinux /out/krun/vmlinux; \
    "${cross}strip" --strip-debug /out/krun/vmlinux; \
    echo "${kernel#linux-} libkrunfw ${LIBKRUNFW_VERSION}" >/out/krun/version

FROM scratch
COPY --from=build /out/ /
