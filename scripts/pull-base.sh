#!/bin/sh
# Pull IMAGE, a base pinned by digest, for PLATFORMS (comma-separated) into
# the Docker daemon's store, retrying with a backoff, before a docker buildx
# build for them starts FROM it. Buildx's docker driver then takes a digest it
# holds from the store and never asks the registry, so a registry that fails a
# request now and then (public ECR, vm#203) is retried here instead of failing
# the build. Another builder (docker-container) keeps a store of its own and
# pulls for itself, so the pull does not reach it. PIN says how to move the
# pin, for the message when the pull fails.
#
# Public ECR's data limit outlasts the retries (vm#423), so for one of its
# Docker official images, an attempt it fails also asks mirror.gcr.io,
# Google's cache of Docker Hub, for the same digest. The build still names
# public ECR, so a BuildKit source policy points it at the mirror: the file
# PULL_BASE_POLICY names, which the build reads as
# EXPERIMENTAL_BUILDKIT_SOURCE_POLICY. A docker tag would not do: the classic
# image store gives it no digest, and Docker 28.0.4's build does not find one
# by it on either store. Unless both variables name one file, the build would
# not read the policy, and the mirror is not asked.
#
# The policy holds for every platform of a build, so one run takes all of
# PLATFORMS from one registry and writes the file afresh. Builds that run at
# once need a file each.
#
#   scripts/pull-base.sh IMAGE PLATFORMS PIN
#
# PULL_BASE_ATTEMPTS (5) and PULL_BASE_DELAY (5 seconds, doubled after each
# failure) set the retries.
set -eu
[ $# -eq 3 ] || { echo "usage: $0 IMAGE PLATFORMS PIN" >&2; exit 2; }
image=$1
platforms=$(echo "$2" | tr , '\n' | sort -u | tr '\n' ' ')
platforms=${platforms% }
pin=$3
attempts=${PULL_BASE_ATTEMPTS:-5}
delay=${PULL_BASE_DELAY:-5}

case $image in
*@sha256:*) ;;
*) echo "pull-base: $image is not pinned by digest: $pin" >&2; exit 2 ;;
esac
ref=${image%@*}
digest=${image#*@}

policy=${PULL_BASE_POLICY:-}
[ "$policy" = "${EXPERIMENTAL_BUILDKIT_SOURCE_POLICY:-}" ] || policy=
mirror=
rule=
if [ -n "$policy" ]; then
	mkdir -p "$(dirname "$policy")"
	case $ref in
	public.ecr.aws/docker/library/*)
		name=${ref#public.ecr.aws/docker/library/}
		mirror=mirror.gcr.io/library/${name%:*}@$digest
		rule='{"action":"CONVERT","selector":{"identifier":"docker-image://'$image'"},"updates":{"identifier":"docker-image://'$mirror'"}}'
		;;
	esac
fi

# use writes the policy the build reads: the rule given, or none.
use() {
	[ -z "$policy" ] || printf '{"rules":[%s]}\n' "${1:-}" >"$policy"
}

# held answers whether the store holds $1 for every platform. inspect
# --platform answers 0 for a platform the store does not hold, with no OS
# (Docker 29.9.3), so only an OS counts as held.
held() {
	for p in $platforms; do
		[ -n "$(docker image inspect --platform "$p" --format '{{.Os}}' "$1" 2>/dev/null)" ] || return 1
	done
}

# pull pulls $1 for every platform.
pull() {
	for p in $platforms; do
		docker pull --quiet --platform "$p" "$1" >/dev/null || return 1
	done
}

if ! docker version >/dev/null; then
	echo "pull-base: the Docker daemon did not answer (its error is above), so $image was not pulled" >&2
	exit 1
fi

if held "$image"; then
	use
	exit 0
fi
if [ -n "$mirror" ] && held "$mirror"; then
	use "$rule"
	exit 0
fi

n=1
while :; do
	if pull "$image"; then
		use
		echo "pull-base: pulled $image for $platforms"
		exit 0
	fi
	if [ -n "$mirror" ] && pull "$mirror"; then
		use "$rule"
		echo "pull-base: pulled $mirror for $platforms instead, and the build takes it through $policy. Docker's error from public ECR is above: if it is 401 Unauthorized, public ECR may no longer have the digest: $pin."
		exit 0
	fi
	[ "$n" -lt "$attempts" ] || break
	echo "pull-base: pulling $image for $platforms failed (attempt $n of $attempts; docker's error is above); retrying in ${delay}s" >&2
	sleep "$delay"
	n=$((n + 1))
	delay=$((delay * 2))
done

# Say which it was where the registry can tell: what it gives for the pin's
# tag now. Its error alone does not: public ECR answers a digest it does not
# have with 401 Unauthorized, as it would a bad credential.
now=
case ${ref##*/} in
*:*) now=$(docker buildx imagetools inspect --format '{{json .Manifest.Digest}}' "$ref" 2>/dev/null | tr -d '"') || now= ;;
esac
if [ "$now" = "$digest" ]; then
	verdict="The registry still gives $ref as that digest, so the pin holds: docker's errors above say what failed (a registry or network failing for a while: run the build again)."
elif [ -n "$now" ]; then
	verdict="The registry now gives $ref as $now, not that digest, which was likely removed upstream: $pin."
else
	verdict="If the registry answers but not for that digest (public ECR says 401 Unauthorized for a digest it does not have), it was removed upstream: $pin. Otherwise the registry or the network failed: run the build again."
fi
cat >&2 <<EOF
pull-base: pulling $image for $platforms failed $attempts times, before the
pull-base: build started: the pull failed, not the build. Docker's errors are above.
${mirror:+pull-base: $mirror failed as often.
}pull-base: Digest: $digest
pull-base: $verdict
EOF
exit 1
