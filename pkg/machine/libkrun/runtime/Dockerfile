# check=skip=InvalidDefaultArgInFrom
# disco-vm's libkrun runtime (ADR 26-11-03-530 §3): the host side of a libkrun
# VM, as one directory that brings its own libc, so a Linux host needs only a
# kernel with KVM.
#
#   bin/krun-launch   the launcher (launch.c), linked against libkrun
#   bin/passt         passt, static
#   lib/              libkrun.so.1, every library it and the launcher need,
#                     glibc, and its loader, ld-linux-x86-64.so.2
#   runtime.json      the runtime's version, libkrun's and passt's, and the
#                     launcher's configuration version
#
# The driver runs the launcher as `lib/ld-linux-x86-64.so.2 --inhibit-cache
# --library-path lib bin/krun-launch`, never through the host's loader. The verify stage runs it
# that way in an otherwise empty filesystem, so a runtime missing a library
# fails here. linux/amd64 only (§10).

# Ubuntu 26.04 LTS (resolute), its apt reading the mirror list every stage on
# the pin writes alike (the root DESIGN.md, Ubuntu), with Ubuntu's own rustc
# and cargo: the owner's choice (2026-12-01), so Rust moves with the LTS and
# carries no pin of its own. Build through go tool task, which passes
# UBUNTU_IMAGE.
# UBUNTU_IMAGE has no default, so the Taskfile names it alone (the check
# directive above skips the warning that gives).
ARG UBUNTU_IMAGE
FROM ${UBUNTU_IMAGE} AS build
# Every source is pinned by its SHA-256: a tag can move, and a tarball can
# change under its name.
ARG LIBKRUN_VERSION=1.19.7
ARG LIBKRUN_SHA256=d4541fcd959ad43fb073bff61bc91b645ea6413a10b8319e9b61664a6102d20c
ARG PASST_VERSION=2026_10_02.cba3570
ARG PASST_SHA256=7b81892b1070521ed217de672cdce43d7a37436e6f850cd04f2b63919ac484b6
ARG RUNTIME_VERSION=dev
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
RUN cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry full-upgrade -y \
    && apt-get-retry install -y --no-install-recommends \
        ca-certificates cargo curl gcc libc6-dev libclang-dev make rustc \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN curl -fsSL -o libkrun.tar.gz "https://github.com/containers/libkrun/archive/refs/tags/v${LIBKRUN_VERSION}.tar.gz" \
    && curl -fsSL -o passt.tar.gz "https://passt.top/passt/snapshot/passt-${PASST_VERSION}.tar.gz" \
    && printf '%s  %s\n' "$LIBKRUN_SHA256" libkrun.tar.gz "$PASST_SHA256" passt.tar.gz | sha256sum -c - \
    && tar xzf libkrun.tar.gz && tar xzf passt.tar.gz && rm libkrun.tar.gz passt.tar.gz
# libkrun with a virtio-blk disk and a virtio-net device, and no init of its
# own (the guest's systemd is init) and no libkrunfw (the kernel is the
# guest image's).
RUN cd "libkrun-${LIBKRUN_VERSION}" \
    && make BLK=1 NET=1 INIT_BLOB=0 \
    && make BLK=1 NET=1 INIT_BLOB=0 PREFIX=/usr/local install
RUN cd "passt-${PASST_VERSION}" && make static && cp passt /usr/local/bin/passt
COPY launch.c /src/launch.c
RUN set -eux; \
    mkdir -p /out/bin /out/lib; \
    gcc -O2 -Wall -Wextra -Werror -o /out/bin/krun-launch /src/launch.c \
        -I/usr/local/include -L/usr/local/lib64 -lkrun; \
    cp /usr/local/bin/passt /out/bin/passt; \
    if ldd /out/bin/passt 2>/dev/null | grep -q '=>'; then echo "passt is not static" >&2; exit 1; fi; \
    cp -L /usr/local/lib64/libkrun.so.1 /out/lib/; \
    for lib in $(LD_LIBRARY_PATH=/usr/local/lib64 ldd /out/bin/krun-launch | awk '/=>/ { print $3 } /^\t\/.*ld-linux/ { print $1 }'); do \
        cp -L "$lib" /out/lib/; \
    done; \
    test -f /out/lib/ld-linux-x86-64.so.2; \
    strip --strip-unneeded /out/bin/krun-launch /out/lib/libkrun.so.1; \
    printf '{\n  "version": "%s",\n  "libkrun": "%s",\n  "passt": "%s",\n  "config": "%s"\n}\n' \
        "$RUNTIME_VERSION" "$LIBKRUN_VERSION" "$PASST_VERSION" \
        "$(sed -n 's/^#define CONFIG_VERSION "\(.*\)"$/\1/p' /src/launch.c)" > /out/runtime.json; \
    ls -la /out/bin /out/lib; cat /out/runtime.json

# Nothing here but the runtime, so a library it lacks is a failure.
FROM scratch AS verify
COPY --from=build /out/ /runtime/
RUN ["/runtime/lib/ld-linux-x86-64.so.2", "--library-path", "/runtime/lib", "/runtime/bin/krun-launch", "--version"]
RUN ["/runtime/bin/passt", "--version"]

FROM scratch
COPY --from=verify /runtime/ /
