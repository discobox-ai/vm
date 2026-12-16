#!/usr/bin/env bash
# The repository's one Ubuntu pin: every Linux stage it builds is Ubuntu 26.04
# LTS (resolute), from one image digest, with apt reading the release's live
# pockets from an ordered mirror list per architecture (see "Ubuntu" in the
# root DESIGN.md). The image is named once, as UBUNTU_IMAGE in Taskfile.yml,
# which passes it to every build; the mirror list is written into each stage
# that starts from it, because a Dockerfile cannot import another, so this
# script is what keeps the copies one. Taken from discobox's
# scripts/ubuntu-pin.sh, which holds discobox's stages to the same list.
#
#   ubuntu-pin.sh check        fail unless UBUNTU_IMAGE is one dated resolute
#                              image by digest, every Dockerfile builds on it
#                              alone, every copy of the mirror list setup is
#                              the same text, and every apt step runs
#                              apt-get-retry, never a bare apt-get
#   ubuntu-pin.sh bump [TAG]   move UBUNTU_IMAGE to ubuntu:TAG
#                              (resolute-YYYYMMDD[.N]), by default the newest
#                              dated resolute image
#
# Called by `go tool task check:ubuntu` and `go tool task ubuntu:bump`.

set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

release=resolute
image_repo=public.ecr.aws/docker/library/ubuntu
image_re="$image_repo:$release-[0-9]{8}(\\.[0-9]+)?@sha256:[0-9a-f]{64}"
pin_re="^  UBUNTU_IMAGE: "

dockerfiles() {
  git ls-files '*Dockerfile' '*.Dockerfile'
}

check() {
  local failed=0 pins

  pins=$(grep -E "$pin_re" Taskfile.yml || true)
  if [ "$(printf '%s\n' "$pins" | grep -c .)" -ne 1 ]; then
    echo "ubuntu pin: Taskfile.yml names UBUNTU_IMAGE other than once:" >&2
    printf '%s\n' "$pins" | sed 's/^/  /' >&2
    failed=1
  elif ! printf '%s\n' "$pins" | grep -qE "$pin_re$image_re\$"; then
    echo "ubuntu pin: UBUNTU_IMAGE is not a dated $release image of $image_repo by digest: $pins" >&2
    failed=1
  fi

  # A Dockerfile builds on scratch, on an earlier stage, or on the pin through
  # UBUNTU_IMAGE, which it declares with no default so a build outside the
  # Taskfile fails; every stage on the pin writes the mirror list before its
  # first apt-get (a stage built on an earlier one inherits the list), and
  # every apt step goes through the apt-get-retry the same block writes, since
  # a bare apt-get fails on a mirror that is down or mid-sync. Its apt reads
  # resolute alone: no other release, no snapshot, no apt pin or PPA, no index
  # allowed past its age, and no source but the mirror list.
  local dockerfile bad
  while IFS= read -r dockerfile; do
    bad=$(awk '
      /^[[:space:]]*#/ { next }
      toupper($1) == "ARG" && $2 ~ /^UBUNTU_IMAGE=/ {
        printf "%s:%d: UBUNTU_IMAGE has a default; the Taskfile names it alone\n", FILENAME, FNR
      }
      toupper($1) == "FROM" {
        image = ""
        for (i = 2; i <= NF; i++) {
          if ($i ~ /^--/) continue
          image = $i
          break
        }
        stage = ""
        for (j = i + 1; j < NF; j++) if (toupper($j) == "AS") stage = $(j + 1)
        if (image == "${UBUNTU_IMAGE}") listed = 0
        else if (image in stages) listed = stages[image]
        else if (image == "scratch") listed = 1
        else {
          printf "%s:%d: FROM %s: build on ${UBUNTU_IMAGE}, an earlier stage, or scratch\n", FILENAME, FNR, image
          listed = 1
        }
        if (stage != "") { stages[stage] = listed; current = stage } else current = ""
      }
      # The mirror list, and the Ubuntu sources, are written by the one setup
      # block every copy shares (compared below), and nowhere else; the
      # moving pockets age out through Valid-Until-Max inside it.
      /case "[$][(]dpkg --print-architecture[)]" in/ { block = 1; aged = 0; retry = 0 }
      block && /Valid-Until-Max: [0-9]+/ { aged = 1 }
      block && /> \/usr\/local\/sbin\/apt-get-retry \\$/ { retry = 1 }
      block && /echo "apt reads / {
        block = 0
        if (!aged) printf "%s:%d: the mirror list setup gives the -updates and -security pockets no Valid-Until-Max\n", FILENAME, FNR
        if (!retry) printf "%s:%d: the mirror list setup writes no /usr/local/sbin/apt-get-retry\n", FILENAME, FNR
        listed = 1
        if (current != "") stages[current] = 1
        next
      }
      block { next }
      /^(RUN|[[:space:]]+&&) cat \/etc\/apt\/mirrors\/ubuntu\.list \\$/ { next }
      /\/etc\/apt\/mirrors\/|\/etc\/apt\/sources\.list/ {
        printf "%s:%d: the mirror list or an apt source written outside the mirror list setup: %s\n", FILENAME, FNR, $0
      }
      /[Tt]rusted(: | *=)|allow-insecure|allow-unauthenticated|AllowInsecureRepositories|AllowDowngradeToInsecure|AllowWeakRepositories/ {
        printf "%s:%d: an apt source trusted without its signature: %s\n", FILENAME, FNR, $0
      }
      /apt-get(-retry)? (update|install|upgrade|full-upgrade|dist-upgrade)/ && !listed {
        printf "%s:%d: apt-get before the stage writes the mirror list\n", FILENAME, FNR
        listed = 1
      }
      # apt runs as apt-get-retry update, install or full-upgrade, its
      # command on the same line, or as apt-get clean, and in no other way:
      # whatever else apt-get or apt does (an option before the command, the
      # command on the next line, build-dep, source, download) reads the
      # mirrors with no retry.
      {
        rest = $0
        while (match(rest, /apt-get(-retry)?/)) {
          before = RSTART > 1 ? substr(rest, RSTART - 1, 1) : ""
          word = substr(rest, RSTART, RLENGTH)
          rest = substr(rest, RSTART + RLENGTH)
          if (before ~ /[A-Za-z0-9_.-]/ || rest ~ /^[A-Za-z0-9_-]/) continue
          if (word == "apt-get-retry") {
            if (rest !~ /^ +(update|install|full-upgrade)([ ;]|$)/)
              printf "%s:%d: apt-get-retry runs update, install or full-upgrade, named on its line: %s\n", FILENAME, FNR, $0
          } else if (rest !~ /^ +clean([ ;]|$)/) {
            printf "%s:%d: a bare apt-get; run apt-get-retry update, install or full-upgrade: %s\n", FILENAME, FNR, $0
          }
        }
      }
      /(^|[^A-Za-z0-9_.-])apt +[-a-z]/ {
        printf "%s:%d: apt, which is for people; run apt-get-retry update, install or full-upgrade: %s\n", FILENAME, FNR, $0
      }
      /(^|[^A-Za-z_])(sid|trixie|bookworm|forky|noble|jammy|focal|oracular|plucky|questing)([^A-Za-z_-]|$)/ {
        printf "%s:%d: names a release other than resolute: %s\n", FILENAME, FNR, $0
      }
      /snapshot\.(ubuntu|debian)\.(com|org)|Check-Valid-Until|preferences\.d|Pin-Priority|Pin:|APT::Default-Release|-backports|add-apt-repository|ppa\.launchpad|ppa:/ {
        printf "%s:%d: a snapshot, an index allowed past its age, an apt pin or a PPA: %s\n", FILENAME, FNR, $0
      }
      /(^|[^A-Za-z_])(debian|golang|rust):/ || /DEBIAN_IMAGE|DEBIAN_SNAPSHOT/ {
        printf "%s:%d: another distribution or a language image: %s\n", FILENAME, FNR, $0
      }
      /URIs: / || /(^|[^A-Za-z_])deb (\[|http)/ {
        printf "%s:%d: an apt source that is not the mirror list: %s\n", FILENAME, FNR, $0
      }
      END { if (block) printf "%s: a mirror list setup with no closing echo \"apt reads ...\"\n", FILENAME }
    ' "$dockerfile")
    if [ -n "$bad" ]; then
      printf '%s\n' "$bad" >&2
      failed=1
    fi
  done < <(dockerfiles)

  # Every copy of the setup block is the same text once indentation and the
  # `&&` joining its commands are set aside, so a fix to one reaches them all,
  # and every mirror in it is plain http: the bare image has no CA
  # certificates to check TLS with before apt installs them, and apt verifies
  # what it reads by the archive's signature.
  local copies
  # The awk program is awk's, not the shell's: nothing in it is meant to expand.
  # shellcheck disable=SC2016
  copies=$(dockerfiles | xargs awk '
    /case "[$][(]dpkg --print-architecture[)]" in/ { copy = 1; body = ""; at = FILENAME ":" FNR }
    copy {
      line = $0
      sub(/^[[:space:]]*(&& )?/, "", line)
      sub(/[[:space:]]*\\$/, "", line)
      body = body line "\n"
    }
    copy && /echo "apt reads / { copy = 0; gsub(/\t/, "\\t", body); gsub(/\n/, "\\n", body); print at "\t" body }
  ')
  if [ -z "$copies" ]; then
    echo "ubuntu pin: no Dockerfile writes the mirror list" >&2
    failed=1
  elif [ "$(printf '%s\n' "$copies" | cut -f2- | sort -u | grep -c .)" -ne 1 ]; then
    echo "ubuntu pin: the apt mirror setup differs between its copies:" >&2
    printf '%s\n' "$copies" | while IFS=$'\t' read -r at body; do
      printf '  %s %s\n' "$at" "$(printf '%s' "$body" | cksum | cut -d' ' -f1)"
    done >&2
    failed=1
  fi
  local mirror mirrors
  mirrors=$(printf '%s\n' "$copies" | cut -f2- | sort -u | grep -oE '(first|second|third)=[^ ]+' | cut -d= -f2 | sort -u)
  for mirror in $mirrors; do
    case "$mirror" in
    http://*) ;;
    *)
      echo "ubuntu pin: $mirror is not a plain http mirror; the bare image cannot check TLS" >&2
      failed=1
      ;;
    esac
  done

  if [ "$failed" -ne 0 ]; then
    echo "ubuntu pin: every Linux stage builds on the one pin; see \"Ubuntu\" in DESIGN.md" >&2
    exit 1
  fi
  echo "ubuntu pin: $(grep -E "$pin_re" Taskfile.yml | grep -oE "$release-[0-9.]+@sha256:[0-9a-f]{12}"); mirrors $(printf '%s' "$mirrors" | tr '\n' ' ')"
}

bump() {
  local tag=${1:-}
  if [ -z "$tag" ]; then
    # Docker publishes a dated image of the release every few weeks; the
    # newest is the one apt has the least to upgrade on top of.
    tag=$(curl -fsSL --retry 5 "https://registry.hub.docker.com/v2/repositories/library/ubuntu/tags?page_size=100&name=$release-" |
      jq -r '.results[].name' | grep -E "^$release-[0-9]{8}(\\.[0-9]+)?$" | sort -V | tail -n 1)
  fi
  if ! [[ "$tag" =~ ^$release-[0-9]{8}(\.[0-9]+)?$ ]]; then
    echo "usage: ubuntu-pin.sh bump [$release-YYYYMMDD[.N]] (a dated tag of $image_repo)" >&2
    exit 2
  fi
  local digest
  digest=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$image_repo:$tag" | jq -r .digest)
  if ! [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "ubuntu pin: no $image_repo:$tag" >&2
    exit 1
  fi
  sed -i.bak -E "s#($pin_re)$image_re#\\1$image_repo:$tag@$digest#" Taskfile.yml
  rm -f Taskfile.yml.bak
  check
}

case "${1:-}" in
check) check ;;
bump) bump "${2:-}" ;;
*)
  echo "usage: ubuntu-pin.sh check | bump [TAG]" >&2
  exit 2
  ;;
esac
