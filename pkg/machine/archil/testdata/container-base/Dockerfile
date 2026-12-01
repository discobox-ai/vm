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
    && echo "apt reads $first, then $second, then $third"
