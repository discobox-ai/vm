package daytona

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A daytona guest runs systemd, as every Linux guest of disco-vm's does (ADR
// 26-11-20-447), the way archil's does. Daytona's agent is the VM's PID 1
// (init=/init on the kernel's command line, on Daytona's own boot disk) and
// runs nothing of the image's, so the driver starts systemd itself as PID 1
// of a PID and mount namespace of its own, as the toolbox process named
// systemdProcess, at Create and after every start: Daytona has no
// supervisor to start it at boot, as archil's does. Every guest operation
// enters its namespaces. archil's scripts ran unchanged on Daytona with
// discobox's base, and systemd read running, with no unit failed (Dec 5,
// 2026); they are copied here rather than shared, since each driver's notes
// on its provider are its own.

// systemdProcess is the name of the toolbox process that runs systemd:
// Daytona refuses a second live process of the name (409 NAME_CONFLICT,
// Dec 5, 2026), so a start never runs two.
const systemdProcess = "disco-vm-systemd"

const (
	// systemdScript runs systemd as PID 1 of new PID and mount namespaces.
	// The guest's root is made shared first and systemd's mounts its slaves,
	// so a mount made outside after systemd starts reaches its units.
	// --kill-child ends systemd with unshare. A stop of the sandbox ends
	// them all, as a power-off does; a stop the driver asks for has run
	// haltScript first, which flushes.
	systemdScript = `trap 'exit 143' TERM INT HUP
mount --make-rshared / || exit
unshare --pid --fork --mount-proc --propagation slave --kill-child /lib/systemd/systemd --system --unit=multi-user.target </dev/null &
u=$!
trap 'kill -KILL "$u"; exit 143' TERM INT HUP
wait "$u"`

	// haltScript readies a running guest for Daytona's stop, in the
	// toolbox's own namespaces: it kills systemd, the PID 1 of its
	// namespace, so every process under it ends at once, with no shutdown,
	// and nothing in the guest writes after the flush that follows.
	haltScript = `for d in /proc/[0-9]*; do
	[ "$(cat "$d/comm" 2>/dev/null)" = systemd ] || continue
	grep -Eq '^NSpid:[[:space:]]+[0-9]+[[:space:]]+1$' "$d/status" 2>/dev/null || continue
	kill -KILL "${d#/proc/}" 2>/dev/null
done
sync
exit 0`

	// ensureScript makes sure the guest can run systemd, at Create, and
	// fails naming what the base lacks. $1 is "fenced" for a VM whose
	// egress is fenced.
	//
	// systemd is installed where the base has none, with apt, under the
	// VM's fence: a VM that can't reach its base's mirror needs a base with
	// systemd. A fenced VM's install fails at the first fetch that fails
	// rather than retrying it; an open one keeps apt's retries.
	ensureScript = `need() {
	[ -x /lib/systemd/systemd ] || return 1
	for c in nsenter unshare setpriv runuser mount; do command -v "$c" >/dev/null 2>&1 || return 1; done
}
need && exit 0
if ! command -v apt-get >/dev/null 2>&1; then
	echo "the base has no /lib/systemd/systemd, and no apt-get to install it: a daytona VM's base needs systemd and util-linux" >&2
	exit 3
fi
log=$(mktemp -p /var/tmp disco-vm-systemd.XXXXXX) || exit 1
apt=-q update=
if [ "$1" = fenced ]; then
	apt="$apt -o Acquire::Retries=0 -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15"
	update="-o APT::Update::Error-Mode=any"
fi
if ! { DEBIAN_FRONTEND=noninteractive apt-get $apt $update update && DEBIAN_FRONTEND=noninteractive apt-get $apt install -y --no-install-recommends systemd systemd-sysv dbus util-linux; } >"$log" 2>&1 || ! need; then
	echo "the base has no /lib/systemd/systemd, and installing it failed (a VM fenced from its base's package mirror, as --egress none is, needs a base with systemd):" >&2
	tail -n 5 "$log" >&2
	rm -f "$log"
	exit 3
fi
rm -f "$log"`

	// enterScript runs a command in systemd's namespaces: $1 is its
	// directory, $2 the account it runs as ("" is root), and the rest its
	// argv. systemd is the process whose PID in its own namespace is 1.
	// Should nsenter die, the command is sent SIGTERM (setpriv's
	// parent-death signal), so it ends with nsenter. Another account's
	// command, which runuser forks and a change of account clears it for,
	// is given its own, tied to runuser's.
	//
	// Once in systemd's namespaces, before anything of the request's, it
	// writes enteredMarker to stdout, which the driver strips (toolbox.go).
	// A process that ends without it never ran a shell in systemd's
	// namespaces: none runs (it says so, and exits 125), nsenter lost one
	// that exited between being found and entered, or nsenter, setpriv or
	// sh could not run there. Its exit status could be a command's own, so
	// the marker, not the status, is what tells them apart.
	enterScript = `p=
for d in /proc/[0-9]*; do
	[ "$(cat "$d/comm" 2>/dev/null)" = systemd ] || continue
	grep -Eq '^NSpid:[[:space:]]+[0-9]+[[:space:]]+1$' "$d/status" 2>/dev/null || continue
	p=${d#/proc/}
	break
done
if [ -z "$p" ]; then echo "systemd is not running in the guest" >&2; exit 125; fi
exec nsenter --target "$p" --all -- setpriv --pdeathsig TERM -- sh -c 'printf "\000disco-vm-entered\000"; cd -- "$1" || exit; u=$2; shift 2
if [ -z "$u" ]; then exec "$@"; fi
exec runuser -u "$u" -- setpriv --pdeathsig TERM -- env HOME="$(getent passwd "$u" | cut -d: -f6)" "$@"' sh "$@"`
	// enteredMarker is what enterScript writes once in systemd's
	// namespaces.
	enteredMarker = "\x00disco-vm-entered\x00"
)

// ensureSystemd makes sure the sandbox's guest can run systemd
// (ensureScript), and fails naming what the guest lacks. fenced is a VM
// whose egress is fenced, whose install fails fast.
func (m *guestMachine) ensureSystemd(ctx context.Context, fenced bool) error {
	fence := ""
	if fenced {
		fence = "fenced"
	}
	code, _, stderr, err := m.api.run(ctx, m.id, m.base, []string{"sh", "-c", ensureScript, "sh", fence}, nil)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		return fmt.Errorf("daytona: systemd in %s: %w", m.name, err)
	}
	return nil
}

// launchSystemd starts systemdScript as systemdProcess, tagged systemdTag,
// unless it runs already, and waits until systemd's process runs
// (waitLaunched). The records of systemd's processes that have exited go
// first, but the newest (forget): each keeps its output until deleted, and
// the newest says why the last systemd ended, which the report shows
// beside the one that runs. One that can't be deleted costs only the space
// its output takes, and is deleted at a later start.
func (m *guestMachine) launchSystemd(ctx context.Context) error {
	_ = m.api.forget(ctx, m.id, m.base, systemdTag)
	if _, err := m.api.launch(ctx, m.id, m.base, systemdProcess, systemdTag, []string{"sh", "-c", systemdScript}); err != nil {
		return fmt.Errorf("daytona: start systemd in %s: %w", m.name, err)
	}
	return m.waitLaunched(ctx)
}

// halt runs haltScript in the sandbox's guest: systemd killed, then its
// writes flushed, so the stop that follows loses nothing written.
func (m *guestMachine) halt(ctx context.Context) error {
	code, _, stderr, err := m.api.run(ctx, m.id, m.base, []string{"sh", "-c", haltScript}, nil)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		return fmt.Errorf("daytona: flush %s: %w", m.name, err)
	}
	return nil
}

// haltLimit bounds the halt that comes before a stop which goes on whether
// or not it worked.
const haltLimit = 30 * time.Second

// haltQuietly halts a running guest before a stop that goes on regardless:
// a guest that does not answer is stopped as it is.
func (m *guestMachine) haltQuietly(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, haltLimit)
	defer cancel()
	_ = m.halt(ctx)
}

// launchLimit bounds a create's or start's wait for systemd to be
// launched.
var launchLimit = time.Minute

// waitLaunched waits until systemd's process runs in the guest, asking every
// 200 ms, so a guest operation after Create or Start can enter its
// namespaces. It does not wait for systemd's boot to finish: as on any
// machine, systemd may still be booting when the guest is reached, and a
// caller that needs a unit up waits for that unit.
func (m *guestMachine) waitLaunched(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, launchLimit)
	defer cancel()
	last := ""
	for {
		var stderr bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, &stderr)
		switch {
		case err != nil && ctx.Err() == nil:
			last = err.Error()
		case err != nil:
		case code == 0:
			return nil
		default:
			last = strings.TrimSpace(fmt.Sprintf("exit %d: %s", code, stderr.String()))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: systemd was not launched in %s: %w (last: %s)", m.name, ctx.Err(), last)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
