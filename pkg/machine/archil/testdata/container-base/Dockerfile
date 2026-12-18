# check=skip=InvalidDefaultArgInFrom
# The base TestSystemdInAContainer runs the fake's sandboxes from: the
# Taskfile's Ubuntu, with no systemd, whose apt reads the mirror list the
# setup every stage on the pin runs writes (scripts/ubuntu-apt/setup, the
# ubuntu-apt build context), as the guest image's does. go tool task
# test:archil:container builds it.
# UBUNTU_IMAGE has no default, so the Taskfile names it alone (the check
# directive above skips the warning that gives).
ARG UBUNTU_IMAGE
FROM ${UBUNTU_IMAGE}
RUN --mount=type=bind,from=ubuntu-apt,target=/tmp/ubuntu-apt \
    sh /tmp/ubuntu-apt/setup
