package archil

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	leaseInterval = 15 * time.Second
	leaseMisses   = "6"
	leaseMarker   = "\x00disco-vm-lease:"
)

// The lease inode lives only as long as the wrapper and its watchdog. The
// watchdog stays in Archil's process group and never holds any stream open.
// Close fd 9 in a subshell, so shells that apply a foreground command's
// redirects in the parent keep the original descriptor visible to renewal.
const leaseScript = `lease=$(mktemp /tmp/disco-vm-lease.XXXXXX) || exit 125
exec 9<> "$lease"
rm -- "$lease" || exit 125
printf '%s\n' "$1" >&9 || exit 125
interval=$2 misses=$3
shift 3
stamp=$(stat -Lc %y /proc/self/fd/9) || exit 125
(
	stale=0
	trap 'kill "$sleeper" 2>/dev/null || :; exit' TERM
	while :; do
		sleep "$interval" 9>&- &
		sleeper=$!
		wait "$sleeper" || break
		next=$(stat -Lc %y /proc/self/fd/9) || break
		if [ "$next" = "$stamp" ]; then
			stale=$((stale + 1))
			[ "$stale" -lt "$misses" ] || break
		else
			stamp=$next
			stale=0
		fi
	done
	kill -KILL 0
) </dev/null >/dev/null 2>&1 &
watchdog=$!
trap 'kill "$watchdog" 2>/dev/null || :; wait "$watchdog" 2>/dev/null || :' EXIT
printf '\000disco-vm-lease:%s\000' "$$"
(
	exec 9>&-
	exec "$@"
)`

// Open the descriptor before checking the token so PID reuse cannot redirect
// the touch to another file after validation.
const renewLeaseScript = `path="/proc/$1/fd/9"
case "$(readlink "$path")" in
	/tmp/disco-vm-lease.*' (deleted)') ;;
	*) exit 1 ;;
esac
exec 9< "$path"
IFS= read -r token <&9 && [ "$token" = "$2" ] || exit 1
touch -c /proc/self/fd/9`

func processLeasePID(out []byte, enteredAt int) (string, bool) {
	if enteredAt <= len(leaseMarker) || !bytes.HasPrefix(out, []byte(leaseMarker)) || out[enteredAt-1] != 0 {
		return "", false
	}
	pid := string(out[len(leaseMarker) : enteredAt-1])
	n, err := strconv.Atoi(pid)
	return pid, err == nil && n > 0
}

// leaseMarkerEnd is the length of the lease wrapper's marker at the start of
// out, or 0 when out does not start with a whole one.
func leaseMarkerEnd(out []byte) int {
	rest, ok := bytes.CutPrefix(out, []byte(leaseMarker))
	if end := bytes.IndexByte(rest, 0); ok && end >= 0 {
		return len(leaseMarker) + end + 1
	}
	return 0
}

func (p *process) renewLease(ctx context.Context, pid, token string) {
	ticker := time.NewTicker(leaseInterval)
	defer ticker.Stop()
	command := "exec " + quoteAll([]string{"sh", "-c", renewLeaseScript, "sh", pid, token})
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			started := time.Now()
			probe, cancel := context.WithTimeout(ctx, leaseInterval/2)
			pingErr := p.conn.Ping(probe)
			cancel()
			// The WebSocket reader cannot consume a pong while waiting
			// on the caller to drain output. Keep that backpressure from
			// expiring a live caller's lease.
			backpressured := p.stdout.backpressured.Load() || p.stderr.backpressured.Load()
			if pingErr == nil || backpressured && errors.Is(pingErr, context.DeadlineExceeded) {
				renew, cancel := context.WithTimeout(ctx, leaseInterval/2)
				code, _, _, err := p.api.run(renew, p.sandbox, command, "/", nil)
				if code != 0 || err != nil {
					machine.DebugCall(started, err, "archil process %s lease renewal exit %d", p.id, code)
				}
				cancel()
			}
		}
	}
}

func leaseCommand(command, token string) string {
	return "exec " + quoteAll([]string{"sh", "-c", leaseScript, "sh", token,
		strconv.FormatInt(int64(leaseInterval/time.Second), 10), leaseMisses, "sh", "-c", command})
}
