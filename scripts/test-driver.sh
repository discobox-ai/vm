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
#   definition    its entries in pkg/machine's tables: its secret
#                 (TestSecrets), sizes, privileged fields, base format, and
#                 that its definition decodes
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
# Spelled out, not a-z0-9: a range follows the locale in some shells.
case $name in
'' | *[!abcdefghijklmnopqrstuvwxyz0123456789]*) echo "$0: a driver name is lowercase letters and digits: $name" >&2; exit 2 ;;
esac
# A relative TEST_DRIVER_LOGS is the caller's, so it is made absolute first.
# Task runs this from the Taskfile's directory, and passes the caller's as
# TEST_DRIVER_DIR.
case ${TEST_DRIVER_LOGS:-} in
'' | /*) ;;
*) TEST_DRIVER_LOGS=${TEST_DRIVER_DIR:-$PWD}/$TEST_DRIVER_LOGS ;;
esac
# Every path below is the repository's, wherever this is run from. CDPATH
# would send a relative cd elsewhere, and print where.
if ! CDPATH='' cd -- "$(dirname -- "$0")/.." >/dev/null || [ ! -f go.mod ]; then
	echo "$0: not in the repository's scripts directory: run it as scripts/test-driver.sh" >&2
	exit 2
fi
logs=${TEST_DRIVER_LOGS:-$(mktemp -d "${TMPDIR:-/tmp}/test-driver-$name.XXXXXX")}
if [ -z "$logs" ] || ! mkdir -p "$logs"; then
	echo "$0: no directory for the logs: ${logs:-mktemp failed}" >&2
	exit 2
fi
# A stage this run doesn't reach must not leave an earlier run's log.
rm -f "$logs"/registration.log "$logs"/refusals.log "$logs"/definition.log "$logs"/fake-api.log "$logs"/conformance.log "$logs"/e2e.log
failed=0

count() { grep -cE "^ *--- $1:" "$2"; }

# report prints a stage's line, and its failures.
report() {
	printf '%-13s %-12s %3s pass %3s skip %3s fail\n' "$1" "$2" "$3" "$4" "$5"
	if [ "$5" -gt 0 ]; then
		grep -E '^ *--- FAIL:' "$6" | sed 's/^ */              /'
	fi
	case $2 in ok) ;; *) failed=1 ;; esac
}

# why prints, for a stage that failed with no failing test, the reason in
# its log: a panic, such as -timeout's, with the tests still running; else
# a skip's reason (no key), or the package's own error (a build failure).
why() {
	if [ "$1" = ok ] || [ "$2" -ne 0 ]; then
		return
	fi
	if grep -q '^panic: ' "$3"; then
		{
			grep -m1 '^panic: ' "$3"
			sed -n '/^[[:space:]]*running tests:$/,/^$/p' "$3"
		} | sed '/^$/d; s/^[[:space:]]*/              /'
	else
		{
			grep -hE "^ +[A-Za-z0-9_]+\.go:[0-9]+: " "$3" | sort -u
			grep -vE '^(FAIL|ok|PASS|---|===)' "$3" | tail -n 2
		} | sed 's/^ */              /' | awk '!seen[$0]++'
	fi
}

# stage runs a whole test package or test, and counts every test in it.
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
	elif [ "$pass" -eq 0 ]; then
		verdict="ran nothing"
	fi
	report "$label" "$verdict" "$pass" "$skip" "$fail" "$log"
	why "$verdict" "$fail" "$log"
}

# substage runs tests that each have a subtest per registered driver, and
# counts only the named driver's: want of them must pass. go test passes a
# parent whose -run matched no subtest, so a parent's own line counts for
# nothing. A missing subtest is a driver not registered; a skipped one says
# why in the log.
substage() {
	label=$1
	want=$2
	shift 2
	log=$logs/$label.log
	"$@" >"$log" 2>&1
	code=$?
	pass=$(grep -cE "^ *--- PASS: Test[A-Za-z0-9]*/$name " "$log")
	skip=$(grep -cE "^ *--- SKIP: Test[A-Za-z0-9]*/$name " "$log")
	fail=$(count FAIL "$log")
	verdict=ok
	if [ "$code" -ne 0 ]; then
		verdict=FAILED
	elif [ "$skip" -gt 0 ]; then
		verdict=skipped
	elif [ "$pass" -eq 0 ]; then
		verdict="not found"
	elif [ "$pass" -ne "$want" ]; then
		verdict="ran $pass/$want"
	fi
	report "$label" "$verdict" "$pass" "$skip" "$fail" "$log"
	case $verdict in
	"not found") echo "              $name is not a registered driver: add its blank import to pkg/machine/drivers/drivers.go" ;;
	skipped) grep -hE "^ +[A-Za-z0-9_]+\.go:[0-9]+: " "$log" | sort -u | sed 's/^ */              /' ;;
	FAILED) why "$verdict" "$fail" "$log" ;;
	esac
}

echo "driver $name, logs in $logs"
substage registration 1 go test -count=1 -v -run "^TestEveryRemoteDriverIsRegisteredEverywhere\$/^$name\$" ./pkg/machine/drivers
substage refusals 1 go test -count=1 -v -run "^TestEveryDriverRefusesWhatItDoesNotDeclare\$/^$name\$" ./pkg/machine/drivers
substage definition 5 go test -count=1 -v -run "^(TestSecrets|TestSizes|TestPrivileged|TestBaseFormat|TestEveryDriverDecodesItsDefinition)\$/^$name\$" ./pkg/machine
stage fake-api go test -count=1 -v -run '^TestConformanceFakeAPI$' "./pkg/machine/$name"

if [ "${LIVE:-}" = 1 ]; then
	stage conformance go test -count=1 -timeout 90m -v -run '^TestConformance$' "./pkg/machine/$name"
	stage e2e env DISCO_VM_DRIVER="$name" DISCO_VM_E2E_REMOTE=1 go test -count=1 -timeout 90m -v ./internal/e2e
else
	echo "live stages not run: set LIVE=1 and the driver's key to run them"
fi
exit $failed
