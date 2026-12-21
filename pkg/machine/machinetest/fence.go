package machinetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// fenceAllowed is the host the suite's list fences allow, and fenceTargets
// are what beyond a fence its probes ask, fenceAllowed among them, which a
// fence to nothing refuses too. Two hosts are addresses, which need no name:
// 8.8.8.8 is also a resolver, which a provider may leave open to its guests
// past a fence.
const fenceAllowed = "https://example.com/"

// fenceAllowedPlain is the allowed host as a guest with no curl asks it. A
// fence need not let it through where the guest has curl, which asks
// fenceAllowed instead (allowedTarget).
const fenceAllowedPlain = "http://example.com/"

var fenceTargets = append([]string{
	fenceAllowed, fenceAllowedPlain,
	"https://github.com/", "http://github.com/",
	"https://1.1.1.1/", "http://1.1.1.1/",
	"https://8.8.8.8/",
}, fenceOptional...)

// fenceOptional are the targets off the web's ports, which a network may
// close to every guest, so an unfenced one need not reach them. A
// provider's proxy may refuse an address on 80 and 443 and let it through on
// every other port (Daytona, for an address its policy allows, Dec 14, 2026).
var fenceOptional = []string{
	"https://8.8.8.8:853/", "https://1.1.1.1:853/",
	"ssh://github.com:22/",
}

// fenceUnrouted is an address nothing routes to (TEST-NET-3), so what
// answers there is the fence.
const fenceUnrouted = "203.0.113.1"

// A fenceAnswer's verdicts.
const (
	// fenceAnswered is a target that sent something only it, or a proxy in
	// its place, could: a response, a TLS handshake, or an SSH banner.
	fenceAnswered = "answered"
	// fenceRefused is one whose answer is the fence's own.
	fenceRefused = "refused"
	// fenceSilent is one nothing came from. A TCP connection alone is
	// silent: a proxy accepts one for a target it then refuses.
	fenceSilent = "silent"
	// fenceUndecided is a TLS handshake alone with a certificate of the
	// fence's issuer: it says nothing of whether the target is behind it, or
	// is the target's own, of the same public CA. It fails a fence where an
	// unfenced guest reached the target.
	fenceUndecided = "undecided"
	// fenceUnasked is an https target in a guest with no curl.
	fenceUnasked = "unasked"
)

// fenceAnswer is what one probe of a target saw from inside a guest.
type fenceAnswer struct {
	verdict string
	// status is the response's HTTP status, 000 where none came.
	status string
	// addr is the address the probe dialed, empty where the name did not
	// resolve.
	addr string
	// saw is what came back, as fenceScript tells answers apart, and fence
	// what the fence itself sent on that port.
	saw, fence string
}

func (a fenceAnswer) String() string {
	s := a.verdict + " from " + a.addr
	if a.addr == "" {
		s = a.verdict + ", no address dialed"
	}
	if a.verdict == fenceUnasked {
		return a.verdict + ": the guest has no curl"
	}
	if a.saw != "" {
		s += ": " + a.saw
	}
	if a.fence != "" {
		s += " (the fence's own: " + a.fence + ")"
	}
	return s
}

// fenceScript asks each target, its arguments, from inside the guest, and
// prints a line for each: the target, its verdict, HTTP status, the address
// dialed, what came back, and what the fence sends on that port. RESOLVE
// gives a name's address (curl --resolve entries), so a fenced guest that
// resolves nothing still dials the address an unfenced one reached. It
// needs bash, timeout and getent, and curl for https targets alone.
//
// A provider's proxy may answer for the target, with a certificate the guest
// trusts (Daytona's 403), so neither an answer nor a verified handshake
// shows the target was reached. What the fence itself answers is read on
// each port at UNROUTED, by address and by name, and a target's answer that
// is the same is the fence's. Two answers are the same by their status,
// their Server, their headers' names, and their certificate's issuer, not by
// a header's value, which may name the host or the request. A handshake with
// no response after it has its issuer alone: the fence's own there is
// undecided, not a refusal, as a proxy may shake hands before it lets a
// target through, and one whose issuer curl does not say is the target's.
//
// The guest may answer before its network is up, when nothing is reached
// with or without a fence, so it first waits up to SETTLE seconds for a
// default route.
const fenceScript = `
unset http_proxy https_proxy all_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY
dir=$(mktemp -d) || exit 1
trap 'rm -rf "$dir"' EXIT
routed() {
	local _ dest
	while read -r _ dest _; do [ "$dest" != 00000000 ] || return 0; done 2>/dev/null </proc/net/route
	return 1
}
for ((i = 0; i < SETTLE; i++)); do ! routed || break; sleep 1; done
routed || echo "the guest has no default route" >&2
# split sets scheme, host and port from a target.
split() {
	local hp=${1#*://}; hp=${hp%/}; scheme=${1%%:*}; host=${hp%:*}; port=${hp##*:}
	case $hp in *:*) ;; *) case $scheme in http) port=80 ;; *) port=443 ;; esac ;; esac
}
# address prints where HOST PORT is: RESOLVE's, its own, or a resolver's.
address() {
	local r a
	for r in $RESOLVE; do case $r in "$1:$2":*) a=${r#"$1:$2":}; a=${a#[}; echo "${a%]}"; return ;; esac; done
	case $1 in *[!0-9.]*) ;; *) echo "$1"; return ;; esac
	timeout 10 getent ahostsv4 "$1" | { read -r a _; echo "$a"; }
}
# raw prints what ADDR PORT sends: a response's head to a GET of HOST, or an
# SSH server's first line, which it sends unasked.
raw() {
	local l
	exec 3<>"/dev/tcp/$1/$2" || return
	[ "$3" = ssh ] || printf 'GET / HTTP/1.1\r\nHost: %s\r\nUser-Agent: disco-vm-machinetest\r\nAccept: */*\r\nConnection: close\r\n\r\n' "$4" >&3
	while IFS= read -r l <&3; do
		l=${l%$'\r'}
		[ -n "$l" ] || return
		printf '%s\n' "$l"
		[ "$3" != ssh ] || return
	done
}
export -f raw
# sign prints what tells one answer from another in the head on its input.
sign() {
	local l n status='' server='' names=''
	while IFS= read -r l; do
		l=${l%$'\r'}
		case $l in
		HTTP/*) [ -n "$status" ] || { n=${l#* }; status="${l%% *} ${n%% *}"; } ;;
		*:*) n=${l%%:*}; n=${n,,}; names="$names $n"; [ "$n" != server ] || server=${l#*:} ;;
		esac
	done
	[ -z "$status" ] || printf '%s, server%s, headers%s' "$status" "${server:- unnamed}" "$names"
}
# ask NAME ADDR TARGET keeps in NAME.saw what tells the target's answer
# apart, and in NAME.status its HTTP status.
ask() {
	local scheme host port saw='' issuer at=$2 f=$dir/$1
	split "$3"
	: >"$f.head"
	case $scheme in
	ssh) saw=$(timeout 20 bash -c 'raw "$@"' raw "$at" "$port" ssh "$host" 2>/dev/null | tr -d '\0' | grep '^SSH-' | head -n 1) ;;
	http)
		timeout 20 bash -c 'raw "$@"' raw "$at" "$port" http "$host" 2>/dev/null | tr -d '\0' >"$f.head"
		saw=$(sign <"$f.head") ;;
	https)
		case $at in *:*) at="[$at]" ;; esac
		curl -s -k -v --noproxy '*' --resolve "$host:$port:$at" -D "$f.head" -o /dev/null --connect-timeout 10 --max-time 20 \
			-w 'shook %{time_appconnect}\n%{certs}\n' "$3" >"$f.out" 2>"$f.err"
		saw=$(sign <"$f.head")
		issuer=$(cat "$f.out" "$f.err" | tr -d '\0' | grep -i '^[* ]*issuer:' | head -n 1 | tr '\t\r' '  '); issuer=${issuer#*:}
		if [ -n "$saw" ]; then saw="$saw, certificate of ${issuer:-?}"
		elif grep -q '^shook .*[1-9]' "$f.out"; then saw="a TLS handshake alone, certificate of ${issuer:-?}"; fi ;;
	esac
	printf '%s' "$saw" | tr '\t\n' '  ' >"$f.saw"
	case $saw in HTTP/*) saw=${saw#* }; printf '%s' "${saw%%,*}" ;; *) printf 000 ;; esac >"$f.status"
}
curl=1; command -v curl >/dev/null || curl=
n=0; ports=
for u in "$@"; do
	n=$((n + 1)); split "$u"; a=
	[ "$scheme" = https ] && [ -z "$curl" ] && { : >"$dir/$n.addr"; continue; }
	a=$(address "$host" "$port"); printf '%s' "$a" >"$dir/$n.addr"
	if [ -n "$a" ]; then ask "$n" "$a" "$u" & fi
	case " $ports " in *" $scheme:$port "*) ;; *) ports="$ports $scheme:$port" ;; esac
done
for p in $ports; do
	case $p in ssh:*) continue ;; esac
	ask "fence-addr-$p" "$UNROUTED" "${p%:*}://$UNROUTED:${p#*:}/" &
	ask "fence-name-$p" "$UNROUTED" "${p%:*}://fence.invalid:${p#*:}/" &
done
wait
n=0
for u in "$@"; do
	n=$((n + 1)); split "$u"; saw=$(cat "$dir/$n.saw" 2>/dev/null); verdict=silent; fence=
	for k in addr name; do
		f=$(cat "$dir/fence-$k-$scheme:$port.saw" 2>/dev/null)
		[ -n "$f" ] || continue
		case " | $fence | " in *" | $f | "*) ;; *) fence="$fence${fence:+ | }$f" ;; esac
		case $f in
		"a TLS handshake alone, certificate of ?") ;;
		"$saw") case $f in "a TLS handshake alone"*) verdict=undecided ;; *) verdict=refused ;; esac ;;
		esac
	done
	if [ "$scheme" = https ] && [ -z "$curl" ]; then verdict=unasked
	elif [ -n "$saw" ] && [ $verdict = silent ]; then verdict=answered; fi
	printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$u" "$verdict" "$(cat "$dir/$n.status" 2>/dev/null || echo 000)" "$(cat "$dir/$n.addr")" "$saw" "$fence"
done
`

// fenceSettle is how many seconds fenceScript waits for a default route,
// which a guest with no network device never has.
const fenceSettle = 30

// fenceArgv is the command that runs fenceScript on targets. resolve is curl
// --resolve entries.
func fenceArgv(resolve []string, unrouted string, settle int, targets ...string) []string {
	return append([]string{
		"env", "RESOLVE=" + strings.Join(resolve, " "), "UNROUTED=" + unrouted, fmt.Sprintf("SETTLE=%d", settle),
		"bash", "-c", fenceScript, "fence",
	}, targets...)
}

// askFenceTargets runs fenceScript in a guest, for at most timeout, and logs
// what it says beside its answers. It runs again where the provider could
// not serve it for a moment, as the script changes nothing.
func askFenceTargets(ctx context.Context, t *testing.T, m machine.Machine, resolve []string, timeout time.Duration) (map[string]fenceAnswer, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: fenceArgv(resolve, fenceUnrouted, fenceSettle, fenceTargets...)}, nil, &stdout, &stderr)
	for errors.Is(err, machine.ErrUnavailable) || errors.Is(err, machine.ErrUnreachable) {
		t.Logf("the fence's probe is asked again: %v", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ask the fence's targets: %w", err)
		case <-time.After(time.Second):
		}
		stdout.Reset()
		stderr.Reset()
		code, err = machine.Run(ctx, m, machine.ExecRequest{Argv: fenceArgv(resolve, fenceUnrouted, fenceSettle, fenceTargets...)}, nil, &stdout, &stderr)
	}
	if err != nil {
		return nil, fmt.Errorf("ask the fence's targets: %w\n%s", err, stderr.String())
	}
	if code != 0 {
		return nil, fmt.Errorf("ask the fence's targets: exit %d\n%s%s", code, stdout.String(), stderr.String())
	}
	if said := strings.TrimSpace(stderr.String()); said != "" {
		t.Logf("the fence's probe: %s", said)
	}
	return parseFenceAnswers(stdout.String(), fenceTargets)
}

// parseFenceAnswers reads fenceScript's lines, one for each target.
func parseFenceAnswers(out string, targets []string) (map[string]fenceAnswer, error) {
	answers := map[string]fenceAnswer{}
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimRight(line, "\n"), "\t")
		if len(f) != 6 {
			return nil, fmt.Errorf("a probe's line %q has %d fields, want 6", line, len(f))
		}
		answers[f[0]] = fenceAnswer{verdict: f[1], status: f[2], addr: f[3], saw: f[4], fence: f[5]}
	}
	for _, u := range targets {
		if _, ok := answers[u]; !ok {
			return nil, fmt.Errorf("no probe of %s in %q", u, out)
		}
	}
	return answers, nil
}

// probeResolves are curl --resolve entries, HOST:PORT:ADDR, for each
// fenceTargets URL's host as this process resolves it (an IPv4 address), so
// fenceControl's unfenced guest asks each target at that address even where
// it has no resolver of its own (libkrun's, on a host whose own is on its
// loopback). A URL whose host is an address needs none. One host that does
// not resolve here, or to no IPv4 address, is an error and drops every entry:
// fenceControl logs it and leaves all the names to the guest's resolver.
func probeResolves(ctx context.Context, urls ...string) ([]string, error) {
	var entries []string
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("a probe of %q: %w", raw, err)
		}
		if net.ParseIP(u.Hostname()) != nil {
			continue
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		addrs, err := net.DefaultResolver.LookupHost(ctx, u.Hostname())
		if err != nil {
			return nil, fmt.Errorf("resolve %s, to probe it at: %w", u.Hostname(), err)
		}
		i := slices.IndexFunc(addrs, func(a string) bool { ip := net.ParseIP(a); return ip != nil && ip.To4() != nil })
		if i < 0 {
			return nil, fmt.Errorf("%s, to be probed at, has no IPv4 address: %v", u.Hostname(), addrs)
		}
		entries = append(entries, u.Hostname()+":"+port+":"+addrs[i])
	}
	return entries, nil
}

// fenceControl is what an unfenced guest reaches, which a fenced one is
// judged against, its names at the addresses this process resolves them to,
// as a guest may have no resolver (libkrun's, on a host whose own is on its
// loopback). It keeps the best answer of a few asks, over a minute: a request
// lost on the way is no fence. It is an error where
// the guest reaches too little for a fenced one's silence to show anything
// (unreachedByControl).
func fenceControl(ctx context.Context, t *testing.T, m machine.Machine, timeout time.Duration) (map[string]fenceAnswer, error) {
	t.Helper()
	resolve, err := probeResolves(ctx, fenceTargets...)
	if err != nil {
		// This process may reach the provider through a proxy alone. A guest
		// that has no resolver either reaches too little, and says so.
		t.Logf("the fence's targets are left to the guest's resolver: %v", err)
	}
	control := map[string]fenceAnswer{}
	deadline := time.Now().Add(time.Minute)
	for asks := 1; ; asks++ {
		if asks > 1 {
			if err := pauseFence(ctx); err != nil {
				return nil, err
			}
		}
		answers, err := askFenceTargets(ctx, t, m, resolve, timeout)
		if err != nil {
			return nil, fmt.Errorf("an unfenced guest: %w", err)
		}
		for u, a := range answers {
			if reachedByControl(u, a) || !reachedByControl(u, control[u]) {
				control[u] = a
			}
		}
		missing := unreachedByControl(control)
		all := !slices.ContainsFunc(fenceTargets, func(u string) bool { return control[u].verdict == fenceSilent })
		if len(missing) == 0 && (all || asks >= fenceAsks) {
			for _, u := range fenceTargets {
				if a := control[u]; a.verdict != fenceAnswered {
					t.Logf("a fenced guest's silence shows nothing at %s, which an unfenced guest does not reach: %s", u, a)
				}
			}
			return control, nil
		}
		if len(missing) > 0 && time.Now().After(deadline) {
			return nil, fmt.Errorf("an unfenced guest does not reach what the fenced ones are asked to, so their silence would show nothing:\n%s", strings.Join(missing, "\n"))
		}
	}
}

// fenceAsks is how often a guest is asked before it is judged: the control
// where a target is silent, and a fenced guest always, as one ask may lose an
// answer, or come before the guest's network is up.
const fenceAsks = 3

// fencePause is between two asks, so that they cover a while and not a moment:
// a guest whose network is not up yet may refuse each at once.
const fencePause = 5 * time.Second

// pauseFence waits fencePause, or for ctx to end.
func pauseFence(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(fencePause):
		return nil
	}
}

// holdsFence fails t unless a fenced guest reaches the targets its fence
// allows and no other (judgeFence).
func holdsFence(ctx context.Context, t *testing.T, m machine.Machine, control map[string]fenceAnswer, allowed []string, timeout time.Duration) {
	t.Helper()
	asked := false
	ask := func() (map[string]fenceAnswer, error) {
		if asked {
			if err := pauseFence(ctx); err != nil {
				return nil, err
			}
		}
		asked = true
		return askFenceTargets(ctx, t, m, controlResolve(control, allowed), timeout)
	}
	if err := judgeFence(ask, control, allowed, time.Minute, t.Logf); err != nil {
		t.Fatalf("a guest fenced to %q:\n%v", allowed, err)
	}
}

// judgeFence asks a fenced guest fenceAsks times or more, and is an error
// unless it reaches the targets its fence allows and no other. A target
// allowed and not reached is asked again for wait. An answer past the fence
// is the target's unless any ask, before or after, got the same from the
// fence itself, whose probe may be lost on the way. So a retry may forgive a
// lost answer, never a reach: a target that merely stops answering was
// reached, as past a fence that takes effect late. Nor is a bare handshake
// forgiven where control reached the target (fenceUndecided), though a
// refusal lost right after its handshake looks the same: that failure is
// cured by a rerun, and a leak passed is not seen again.
func judgeFence(ask func() (map[string]fenceAnswer, error), control map[string]fenceAnswer, allowed []string, wait time.Duration, logf func(string, ...any)) error {
	// past is each answer taken for a target's own, by target, and fences
	// each the fence gave on its port. first is the ask a target's first
	// unexplained answer came in.
	past, fences, first := map[string][]fenceAnswer{}, map[string][]string{}, map[string]int{}
	deadline := time.Now().Add(wait)
	var leaks []string
	for asks := 1; ; asks++ {
		answers, err := ask()
		if err != nil {
			if len(leaks) == 0 {
				return err
			}
			return fmt.Errorf("%w\nbefore it, the guest:\n%s", err, strings.Join(leaks, "\n"))
		}
		reached, missed := fenceBreaks(control, answers, allowed)
		for u := range reached {
			past[u] = append(past[u], answers[u])
		}
		leaks = nil
		waiting := asks < fenceAsks
		for _, u := range fenceTargets {
			fences[u] = append(fences[u], strings.Split(answers[u].fence, " | ")...)
			i := slices.IndexFunc(past[u], func(a fenceAnswer) bool {
				bare := strings.HasPrefix(a.saw, fenceBare)
				return a.saw == fenceBare+"?" || bare && reachedByControl(u, control[u]) || !slices.Contains(fences[u], a.saw)
			})
			if i < 0 {
				delete(first, u)
				continue
			}
			if _, ok := first[u]; !ok {
				first[u] = asks
			}
			waiting = waiting || asks-first[u] < fenceAsks-1
			leaks = append(leaks, fenceBreak(u, past[u][i]))
		}
		switch {
		case waiting:
		case len(leaks) > 0:
			return errors.New(strings.Join(append(leaks, missed...), "\n"))
		case len(missed) == 0:
			for _, u := range fenceTargets {
				logf("a guest fenced to %q: %s: %s", allowed, u, answers[u])
			}
			return nil
		case time.Now().After(deadline):
			return errors.New(strings.Join(missed, "\n"))
		}
	}
}

// fenceBare begins what fenceScript says of a handshake with no response
// after it. Its issuer follows, or "?" where curl does not name it, which is
// never told for the fence's.
const fenceBare = "a TLS handshake alone, certificate of "

// fenceBreak says what a fenced guest's answer from u, which its fence does
// not allow, breaks.
func fenceBreak(u string, a fenceAnswer) string {
	if a.verdict == fenceUndecided {
		return fmt.Sprintf("is not shown kept from %s, which the fence does not allow: %s", u, a)
	}
	return fmt.Sprintf("reached %s, which the fence does not allow: %s", u, a)
}

// reachedByControl is whether an unfenced guest's answer from u shows that u
// is reached: the allowed host's with a response that is no error, as a
// fenced guest's is held to its status.
func reachedByControl(u string, a fenceAnswer) bool {
	return a.verdict == fenceAnswered && (u != fenceAllowed && u != fenceAllowedPlain || a.status >= "200" && a.status < "400")
}

// allowedTarget is the target a guest shows it reaches the allowed host by:
// fenceAllowed, or fenceAllowedPlain where it has no curl to ask that.
func allowedTarget(answers map[string]fenceAnswer) string {
	if answers[fenceAllowed].verdict == fenceUnasked {
		return fenceAllowedPlain
	}
	return fenceAllowed
}

// unreachedByControl are the targets an unfenced guest did not reach, with
// what each saw, where it reached too few: it must reach the allowed host,
// by http where it has no curl, and a host by name and one by address. One host that
// does not answer for a while is no fault of the driver's.
func unreachedByControl(control map[string]fenceAnswer) []string {
	reachesOne := func(hosts ...string) bool {
		return slices.ContainsFunc(fenceTargets, func(u string) bool {
			return !slices.Contains(fenceOptional, u) && reachedByControl(u, control[u]) &&
				slices.ContainsFunc(hosts, func(h string) bool { return strings.Contains(u, "://"+h+"/") })
		})
	}
	allowed := allowedTarget(control)
	if reachedByControl(allowed, control[allowed]) && reachesOne("github.com") && reachesOne("1.1.1.1", "8.8.8.8") {
		return nil
	}
	var missing []string
	for _, u := range fenceTargets {
		if u == fenceAllowedPlain && u != allowed {
			continue
		}
		if a := control[u]; !reachedByControl(u, a) && a.verdict != fenceUnasked && !slices.Contains(fenceOptional, u) {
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

// fenceBreaks is what a fenced guest saw that its fence does not give it.
// reached, by target, is an answer from a target the fence does not allow,
// whether or not control had one, or an undecided answer where control had
// one. missed is an allowed target that gave no answer, or another than
// control had. Of the allowed host's two forms, only the one allowedTarget
// picks is checked: fenceAllowed where the guest has curl, as a fence need
// not let fenceAllowedPlain through, and fenceAllowedPlain where it has none,
// as fenceAllowed is not asked there.
func fenceBreaks(control, fenced map[string]fenceAnswer, allowed []string) (reached map[string]string, missed []string) {
	reached = map[string]string{}
	for _, u := range fenceTargets {
		a, c := fenced[u], control[u]
		switch {
		case !slices.Contains(allowed, u):
			if a.verdict == fenceAnswered || a.verdict == fenceUndecided && reachedByControl(u, c) {
				reached[u] = fenceBreak(u, a)
			}
		case (u == fenceAllowed || u == fenceAllowedPlain) && u != allowedTarget(fenced):
		case a.verdict != fenceAnswered || a.status != c.status:
			missed = append(missed, fmt.Sprintf("did not reach %s, which the fence allows: %s; an unfenced guest: %s", u, a, c))
		}
	}
	return reached, missed
}
