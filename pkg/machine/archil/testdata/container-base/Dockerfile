# check=skip=InvalidDefaultArgInFrom
# The base TestSystemdInAContainer runs the fake's sandboxes from: the
# Taskfile's Ubuntu, with no systemd, whose apt reads the mirror list every
# stage on the pin writes alike (the root DESIGN.md, Ubuntu), as the guest
# image's does. go tool task test:archil:container builds it.
# UBUNTU_IMAGE has no default, so the Taskfile names it alone (the check
# directive above skips the warning that gives).
ARG UBUNTU_IMAGE
FROM ${UBUNTU_IMAGE}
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
