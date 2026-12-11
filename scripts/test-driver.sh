#!/bin/sh
# Run the shared harness for one driver, in a fixed order, and print what
# passed, skipped and failed at each stage: the harness a new driver is
# held to (.agents/skills/new-driver).
#
#   scripts/test-driver.sh NAME
#
# Offline, always:
#   registration  the driver is registered everywhere a remote driver must be
#                 (pkg/machine/drivers TestEveryRemoteDriverIsRegisteredEverywhere)
#   refusals      what its Capabilities leave out is refused, with no
#                 connection (TestEveryDriverRefusesWhatItDoesNotDeclare)
#   definition    its secret, where the secret is sent, its sizes and
#                 config (pkg/machine)
#   fake-api      machinetest against its fake API (TestConformanceFakeAPI)
# Live, with LIVE=1 and the driver's key in the environment:
#   conformance   machinetest against the provider (TestConformance), in
#                 pool conformance
#   e2e           internal/e2e with DISCO_VM_DRIVER=NAME, in pool e2e
#
# Each stage's full output is in TEST_DRIVER_LOGS (a temporary directory by
# default). It exits non-zero if any stage failed; every stage runs anyway.
set -u
[ $# -eq 1 ] || { echo "usage: $0 NAME" >&2; exit 2; }
name=$1
logs=${TEST_DRIVER_LOGS:-$(mktemp -d "${TMPDIR:-/tmp}/test-driver-$name.XXXXXX")}
mkdir -p "$logs"
failed=0

count() { grep -cE "^ *--- $1:" "$2"; }

stage() {
	label=$1
	shift
	log=$logs/$label.log
	"$@" >"$log" 2>&1
	code=$?
	pass=$(count PASS "$log")
	skip=$(count SKIP "$log")
	fail=$(count FAIL "$log")
	verdict=ok
	if [ "$code" -ne 0 ]; then
		verdict=FAILED
		failed=1
	elif [ "$pass" -eq 0 ]; then
		verdict="ran nothing"
		failed=1
	fi
	printf '%-13s %-12s %3s pass %3s skip %3s fail\n' "$label" "$verdict" "$pass" "$skip" "$fail"
	if [ "$fail" -gt 0 ]; then
		grep -E '^ *--- FAIL:' "$log" | sed 's/^ */              /'
	fi
}

echo "driver $name, logs in $logs"
stage registration go test -count=1 -v -run "^TestEveryRemoteDriverIsRegisteredEverywhere\$/^$name\$" ./pkg/machine/drivers
stage refusals go test -count=1 -v -run "^TestEveryDriverRefusesWhatItDoesNotDeclare\$/^$name\$" ./pkg/machine/drivers
stage definition go test -count=1 -v -run '^(TestSecrets|TestSecretSends|TestSizes|TestPrivileged|TestEveryDriverDecodesItsDefinition)$' ./pkg/machine
stage fake-api go test -count=1 -v -run '^TestConformanceFakeAPI$' "./pkg/machine/$name"

if [ "${LIVE:-}" = 1 ]; then
	stage conformance go test -count=1 -timeout 90m -v -run '^TestConformance$' "./pkg/machine/$name"
	stage e2e env DISCO_VM_DRIVER="$name" go test -count=1 -timeout 90m -v ./internal/e2e
else
	echo "live stages not run: set LIVE=1 and the driver's key to run them"
fi
exit $failed
