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
#   e2e           internal/e2e with DISCO_VM_DRIVER=NAME, in a pool of this
#                 run's own, e2e-<8 hex digits>, which it prints: the suite
#                 removes every VM of its pool, and the provider's account
#                 is shared with other runs, hosts and pools
#
# With LIVE=1, TEST_DRIVER_ENV names a file of the driver's variables (its
# key), which this reads itself, so whoever runs it needn't open the file.
#
# Each stage's full output is in TEST_DRIVER_LOGS (a temporary directory by
# default). It exits non-zero if any stage failed; every stage runs anyway.
# It also fails, interrupted or not, if a log holds a secret of the
# environment: the value of a variable the driver's definition reads its
# secret from, or of one named for a secret (see secrets, below). It names
# each test that took over five minutes, which may have waited out a call
# that was never answered.
#
# Not under sh -x or -v: either would print the key as the file is read.
set +xv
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
case ${TEST_DRIVER_ENV:-} in
'' | /*) ;;
*) TEST_DRIVER_ENV=${TEST_DRIVER_DIR:-$PWD}/$TEST_DRIVER_ENV ;;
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
if [ "${LIVE:-}" = 1 ] && [ -n "${TEST_DRIVER_ENV:-}" ]; then
	if [ ! -r "$TEST_DRIVER_ENV" ]; then
		echo "$0: can't read TEST_DRIVER_ENV: $TEST_DRIVER_ENV" >&2
		exit 2
	fi
	# It is read once apart first, its errors kept: "NAME= value" runs the
	# value as a command, and the shell's message would print the key.
	# shellcheck disable=SC1090 # the caller's file
	if [ -n "$( (. "$TEST_DRIVER_ENV") 2>&1 >/dev/null)" ]; then
		echo "$0: TEST_DRIVER_ENV isn't a list of NAME=value lines, with no space after the =: $TEST_DRIVER_ENV" >&2
		exit 2
	fi
	set -a
	# shellcheck disable=SC1090 # the caller's file
	. "$TEST_DRIVER_ENV" >/dev/null 2>&1
	set +a
fi
# A stage this run doesn't reach must not leave an earlier run's log.
rm -f "$logs"/registration.log "$logs"/refusals.log "$logs"/definition.log "$logs"/fake-api.log "$logs"/conformance.log "$logs"/e2e.log
failed=0

# DECLARED_ENV is the variables the driver's definition reads its secret
# from, which the registration stage logs, set as soon as it has run.
DECLARED_ENV=
export DECLARED_ENV

# secrets is awk for the environment's secrets: secret[i] is a value no line
# printed here holds, and no log should, longest first as one may hold
# another, and from[i] its variable. Those are the declared ones, and any
# named for a secret but not for where one is kept or sent (BOXD_TOKEN_URL). A value is looked for as the driver sends
# it, without the space around it, and one of several lines (a PEM key) by
# line, as a log has it. One too short would be found in lines that hold no
# secret: under 6 characters, or under 12 where only its variable's name, or
# one line of it, says it is one. find[i] is what matches it, with each
# character but a letter or digit as it is or percent-encoded: a URL in an
# error holds some encoded and some not, by the part of it they are in. That
# is slow, so only a line with a % or a + is held to it.
secrets='
function pattern(v,   i, c, hex, out) {
	for (i = 1; i <= length(v); i++) {
		c = substr(v, i, 1)
		if (!(c in code)) { out = out c; continue }
		hex = sprintf("%02X", code[c])
		if (hex ~ /[A-F]$/) hex = substr(hex, 1, 1) "[" substr(hex, 2) tolower(substr(hex, 2)) "]"
		out = out "(" (c ~ /[\\^]/ ? "\\" c : "[" c "]") (c == " " ? "|[+]" : "") "|%" hex ")"
	}
	return out
}
function keep(v, k,   i) {
	for (i = ++secrets; i > 1 && length(secret[i - 1]) < length(v); i--) {
		secret[i] = secret[i - 1]
		find[i] = find[i - 1]
		from[i] = from[i - 1]
	}
	secret[i] = v
	find[i] = pattern(v)
	from[i] = k
}
BEGIN {
	for (i = 32; i < 127; i++) if (sprintf("%c", i) !~ /[A-Za-z0-9]/) code[sprintf("%c", i)] = i
	split(ENVIRON["DECLARED_ENV"], vars, " ")
	for (i in vars) declared[vars[i]] = 1
	for (k in ENVIRON) {
		if (k in declared) least = 6
		else if (k ~ /(KEY|TOKEN|SECRET|PASSWORD)$|(^|_)(KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PAT|CREDENTIALS?)(_|$)/ &&
		    k !~ /_(URL|FILE|PATH|DIR|DIRECTORY|NAME)$/ && k != "GOOGLE_APPLICATION_CREDENTIALS") least = 12
		else continue
		v = ENVIRON[k]
		gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
		lines = split(v, line_of, "\n")
		if (lines > 1) least = 12
		for (i = 1; i <= lines; i++) {
			v = line_of[i]
			gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
			if (length(v) < least) continue
			keep(v, k)
		}
	}
}'

# redact passes lines of a log on, with each secret's variable in its place.
redact() {
	awk "$secrets"'
	{
		for (n = 1; n <= secrets; n++) {
			line = ""
			while (i = index($0, secret[n])) {
				line = line substr($0, 1, i - 1) "[" from[n] "]"
				$0 = substr($0, i + length(secret[n]))
			}
			$0 = line $0
			line = ""
			while (/[%+]/ && match($0, find[n])) {
				line = line substr($0, 1, RSTART - 1) "[" from[n] "]"
				$0 = substr($0, RSTART + RLENGTH)
			}
			$0 = line $0
		}
		print
	}'
}

count() { grep -cE "^ *--- $1:" "$2"; }

# report prints a stage's line, and its failures.
report() {
	printf '%-13s %-12s %3s pass %3s skip %3s fail\n' "$1" "$2" "$3" "$4" "$5"
	if [ "$5" -gt 0 ]; then
		grep -E '^ *--- FAIL:' "$6" | sed 's/^ */              /' | redact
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
		} | sed '/^$/d; s/^[[:space:]]*/              /' | redact
	else
		{
			grep -hE "^ +[A-Za-z0-9_]+\.go:[0-9]+: " "$3" | sort -u
			grep -vE '^(FAIL|ok|PASS|---|===)' "$3" | tail -n 2
		} | sed 's/^ */              /' | awk '!seen[$0]++' | redact
	fi
}

# slow names the tests that took over five minutes, passed or not.
slow() {
	awk '/^ *--- (PASS|FAIL): / && $3 != "TestConformance" && $3 != "TestConformanceFakeAPI" {
		t = $4
		gsub(/[()s]/, "", t)
		if (t + 0 > 300) printf "              slow: %s took %ds: look in the log for a call that was never answered\n", $3, t
	}' "$1" | redact
}

# leaks fails the run if a log holds a secret of the environment, and names
# the variable and the log, never the value.
# shellcheck disable=SC2317,SC2329 # run by finish
leaks() {
	found=
	for log in registration refusals definition fake-api conformance e2e; do
		log=$logs/$log.log
		[ -e "$log" ] || continue
		if ! hits=$(awk "$secrets"'
		{ for (n = 1; n <= secrets; n++) if (index($0, secret[n]) || /[%+]/ && $0 ~ find[n]) hit[from[n]] = 1 }
		END { for (k in hit) print "              " k " is in " FILENAME }' "$log"); then
			echo "secrets       FAILED       can't read $log to look for a key"
			failed=1
		fi
		[ -z "$hits" ] || found="$found$hits
"
	done
	if [ -n "$found" ]; then
		echo "secrets       FAILED       a log holds a key: delete the log, replace the key, and fix what printed it"
		printf '%s' "$found" | sort
		failed=1
	fi
}

# finish looks for leaks however the run ends, interrupted too.
# shellcheck disable=SC2317,SC2329 # run by the EXIT trap
finish() {
	code=$?
	trap - EXIT
	leaks
	[ "$code" -ne 0 ] || code=$failed
	exit "$code"
}
trap finish EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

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
	slow "$log"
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
	[ "$label" != registration ] || DECLARED_ENV=$(sed -n 's/^.*: its secret is read from: //p' "$log" | tr -cd 'A-Za-z0-9_ \n' | tr '\n' ' ')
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
	skipped) grep -hE "^ +[A-Za-z0-9_]+\.go:[0-9]+: " "$log" | sort -u | sed 's/^ */              /' | redact ;;
	FAILED) why "$verdict" "$fail" "$log" ;;
	esac
}

echo "driver $name, logs in $logs"
substage registration 1 go test -count=1 -v -run "^TestEveryRemoteDriverIsRegisteredEverywhere\$/^$name\$" ./pkg/machine/drivers
substage refusals 1 go test -count=1 -v -run "^TestEveryDriverRefusesWhatItDoesNotDeclare\$/^$name\$" ./pkg/machine/drivers
substage definition 5 go test -count=1 -v -run "^(TestSecrets|TestSizes|TestPrivileged|TestBaseFormat|TestEveryDriverDecodesItsDefinition)\$/^$name\$" ./pkg/machine
stage fake-api go test -count=1 -v -run '^TestConformanceFakeAPI$' "./pkg/machine/$name"

if [ "${LIVE:-}" = 1 ] && [ "$failed" -ne 0 ]; then
	# A driver already shown wrong must not reach a live account: the e2e
	# stage removes what the driver lists.
	echo "live stages not run: an earlier stage failed, so the driver is not taken to a live account"
elif [ "${LIVE:-}" = 1 ]; then
	if [ -n "$DECLARED_ENV" ] && [ -z "$(awk "$secrets"'BEGIN { for (n in from) if (from[n] in declared) { print "y"; exit } }')" ]; then
		echo "secrets       not checked  no key to look for in the logs: none is set in ${DECLARED_ENV% }"
	fi
	stage conformance go test -count=1 -timeout 90m -v -run '^TestConformance$' "./pkg/machine/$name"
	if [ "$failed" -ne 0 ]; then
		echo "e2e           not run      conformance failed: the e2e stage removes the VMs the driver lists"
		exit 1
	fi
	# Never pool e2e, nor one from the environment: another run or host
	# may be using it, and internal/e2e removes all of its pool's VMs.
	e2e_pool=e2e-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
	echo "e2e pool      $e2e_pool"
	stage e2e env DISCO_VM_DRIVER="$name" DISCO_VM_E2E_REMOTE=1 DISCO_VM_E2E_POOL="$e2e_pool" go test -count=1 -timeout 90m -v ./internal/e2e
else
	echo "live stages not run: set LIVE=1 and the driver's key to run them"
fi
exit $failed
