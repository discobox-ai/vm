package machinetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// fenceAllowed is the host the suite's list fences allow, and fenceTargets
// are what beyond a fence its probes ask, fenceAllowed among them, which a
// fence to nothing refuses too. Two hosts are addresses, which need no name:
// 8.8.8.8 is also a resolver, which a provider may leave open to its guests
// past a fence.
const fenceAllowed = "https://example.com/"

var fenceTargets = append([]string{
	fenceAllowed,
	"https://github.com/", "http://github.com/",
	"https://1.1.1.1/", "http://1.1.1.1/",
	"https://8.8.8.8/",
}, fenceOptional...)

// fenceOptional are the targets off the web's ports, which a network may
// close to every guest: one an unfenced guest does not reach is left out. A
// provider's proxy may refuse an address on 80 and 443 and let it through on
// every other port (Daytona, for an address its policy allows, Dec 14, 2026).
var fenceOptional = []string{
	"https://8.8.8.8:853/", "https://1.1.1.1:853/",
	"ssh://github.com:22/",
}

// fenceAnswer is what one probe of a target saw from inside a guest.
type fenceAnswer struct {
	// verdict is answered, where the target sent something only it, or a
	// proxy in its place, could: a response, a TLS handshake, or an SSH
	// banner; refused, where that is the fence's own; and silent, where
	// nothing came. A TCP connection alone is silent: a proxy accepts one
	// for a target it then refuses.
	verdict string
	// status is the response's HTTP status, 000 where none came.
	status string
	// addr is the address the probe dialed, empty where the name did not
	// resolve.
	addr string
	// curl is curl's exit status.
	curl string
}

func (a fenceAnswer) String() string {
	return fmt.Sprintf("%s (HTTP %s, curl %s, address %q)", a.verdict, a.status, a.curl, a.addr)
}

// errNoCurl is a guest without the curl the probes need.
var errNoCurl = errors.New("the guest has no curl")

// fenceScript asks each target, its arguments, from inside the guest, and
// prints a line for each: the target, its verdict, HTTP status, curl's exit
// status, and the address dialed. RESOLVE gives a name's address (curl
// --resolve entries), so a fenced guest that resolves nothing still dials
// the address an unfenced one reached.
//
// A provider's proxy may answer for the target, with a certificate the guest
// trusts (Daytona's 403), so neither an answer nor a verified handshake
// shows the target was reached. What the fence itself answers is read first,
// on each port, at an address nothing routes to (TEST-NET-3), by address and
// by name. A target's answer that is the same is the fence's: a 4xx, by its
// whole head but its date, or a handshake with no response after it. Any
// other answer is the target's, whatever its status.
const fenceScript = `
command -v curl >/dev/null || exit 3
dir=$(mktemp -d) || exit 1
trap 'rm -rf "$dir"' EXIT
args=(); for r in $RESOLVE; do args+=(--resolve "$r"); done
# ask NAME ARGS keeps what came back in NAME.head, a response's head or TLS
# for a handshake alone, and in NAME.line its status, curl's exit status, and
# the address dialed.
ask() {
	local name=$1 said rc code tls addr; shift
	said=$(curl -s -k -D "$dir/$name.raw" -o /dev/null --connect-timeout 10 --max-time 20 -w '%{http_code} %{time_appconnect} %{remote_ip}' "$@" 2>/dev/null); rc=$?
	read -r code tls addr <<<"$said"
	tr -d '\r' 2>/dev/null <"$dir/$name.raw" | grep -iv '^date:' >"$dir/$name.head"
	if [ ! -s "$dir/$name.head" ]; then case $tls in *[1-9]*) echo TLS >"$dir/$name.head" ;; esac; fi
	printf '%s\t%s\t%s' "${code:-000}" "$rc" "$addr" >"$dir/$name.line"
}
# banner NAME HOST:PORT keeps an SSH server's first line, which it sends
# unasked, in NAME.head.
banner() {
	local addr=${2%:*} r
	for r in $RESOLVE; do case $r in "$2":*) addr=${r#"$2":}; addr=${addr#[}; addr=${addr%]} ;; esac; done
	timeout 20 bash -c 'exec 3<>"/dev/tcp/$1/$2" && head -n 1 <&3' banner "$addr" "${2##*:}" 2>/dev/null | tr -d '\r\0' | grep '^SSH-' >"$dir/$1.head"
	printf '000\t-\t%s' "$addr" >"$dir/$1.line"
}
# port is a target's scheme and port, which names what the fence answers on it.
port() {
	local hp=${1#*://}; hp=${hp%/}
	case $hp in *:*) echo "${1%%:*}-${hp##*:}" ;; *) case $1 in http:*) echo http-80 ;; *) echo https-443 ;; esac ;; esac
}
n=0; ports=
for u in "$@"; do
	n=$((n + 1))
	case $u in ssh:*) hp=${u#*://}; banner "target$n" "${hp%/}" & continue ;; esac
	ask "target$n" "${args[@]}" "$u" &
	p=$(port "$u"); case " $ports " in *" $p "*) ;; *) ports="$ports $p" ;; esac
done
for p in $ports; do
	ask "fence-addr-$p" "${p%-*}://203.0.113.1:${p#*-}/" &
	ask "fence-name-$p" --resolve "fence.invalid:${p#*-}:203.0.113.1" "${p%-*}://fence.invalid:${p#*-}/" &
done
wait
n=0
for u in "$@"; do
	n=$((n + 1)); head=$(cat "$dir/target$n.head"); verdict=silent
	if [ -n "$head" ]; then
		verdict=answered
		for f in "$dir"/fence-*-"$(port "$u").head"; do
			case $head in TLS|"HTTP/"*" 4"*) [ "$head" != "$(cat "$f" 2>/dev/null)" ] || verdict=refused ;; esac
		done
	fi
	printf '%s\t%s\t%s\n' "$u" "$verdict" "$(cat "$dir/target$n.line")"
done
`

// askFenceTargets runs fenceScript in a guest. resolve is curl --resolve
// entries.
func askFenceTargets(ctx context.Context, m machine.Machine, resolve []string) (map[string]fenceAnswer, error) {
	var stdout, stderr bytes.Buffer
	argv := append([]string{"env", "RESOLVE=" + strings.Join(resolve, " "), "bash", "-c", fenceScript, "fence"}, fenceTargets...)
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: argv}, nil, &stdout, &stderr)
	switch {
	case err != nil:
		return nil, fmt.Errorf("ask the fence's targets: %w\n%s", err, stderr.String())
	case code == 3:
		return nil, errNoCurl
	case code != 0:
		return nil, fmt.Errorf("ask the fence's targets: exit %d\n%s%s", code, stdout.String(), stderr.String())
	}
	return parseFenceAnswers(stdout.String())
}

// parseFenceAnswers reads fenceScript's lines, one for each target.
func parseFenceAnswers(out string) (map[string]fenceAnswer, error) {
	answers := map[string]fenceAnswer{}
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimRight(line, "\n"), "\t")
		if len(f) != 5 {
			return nil, fmt.Errorf("a probe's line %q has %d fields, want 5", line, len(f))
		}
		answers[f[0]] = fenceAnswer{verdict: f[1], status: f[2], curl: f[3], addr: f[4]}
	}
	for _, u := range fenceTargets {
		if _, ok := answers[u]; !ok {
			return nil, fmt.Errorf("no probe of %s in %q", u, out)
		}
	}
	return answers, nil
}

// unreachedByControl are the targets, but the optional ones, an unfenced
// guest did not reach, with what each saw. A fenced guest's silence there
// would show nothing.
func unreachedByControl(control map[string]fenceAnswer) []string {
	var missing []string
	for _, u := range fenceTargets {
		if a := control[u]; a.verdict != "answered" && !slices.Contains(fenceOptional, u) {
			missing = append(missing, u+": "+a.String())
		}
	}
	return missing
}

// controlResolve are curl --resolve entries for the names the control
// reached, at the addresses it reached them at, but the allowed ones, which
// a fenced guest resolves for itself.
func controlResolve(control map[string]fenceAnswer, allowed []string) []string {
	var entries []string
	for _, u := range fenceTargets {
		scheme, rest, _ := strings.Cut(u, "://")
		host, port, ok := strings.Cut(strings.TrimSuffix(rest, "/"), ":")
		if !ok {
			port = map[string]string{"http": "80", "https": "443"}[scheme]
		}
		addr := control[u].addr
		if scheme == "ssh" {
			// A banner's probe dials a name, and does not say at which
			// address.
			addr = control["https://"+host+"/"].addr
		}
		if slices.Contains(allowed, u) || addr == "" || host == addr {
			continue
		}
		if strings.Contains(addr, ":") {
			addr = "[" + addr + "]"
		}
		entries = append(entries, host+":"+port+":"+addr)
	}
	return entries
}

// fenceBreaks is what a fenced guest saw that its fence does not give it:
// an answer from a target it does not allow, and none, or another than the
// unfenced control had, from one it does.
func fenceBreaks(control, fenced map[string]fenceAnswer, allowed []string) []string {
	var breaks []string
	for _, u := range fenceTargets {
		a := fenced[u]
		switch {
		case !slices.Contains(allowed, u):
			if a.verdict == "answered" && control[u].verdict == "answered" {
				breaks = append(breaks, fmt.Sprintf("reached %s, which the fence does not allow: %s", u, a))
			}
		case a.verdict != "answered" || a.status != control[u].status:
			breaks = append(breaks, fmt.Sprintf("did not reach %s, which the fence allows: %s, and an unfenced guest %s", u, a, control[u]))
		}
	}
	return breaks
}
