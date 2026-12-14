package machinetest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// stubCurl stands in for curl: NET is the network it answers as, and it
// writes the head to -D's file and -w's line as curl does.
const stubCurl = `#!/bin/bash
resolved=()
while [ $# -gt 0 ]; do
	case $1 in
	-D) head=$2; shift ;;
	--resolve) resolved+=("$2"); shift ;;
	-o|-w|--connect-timeout|--max-time) shift ;;
	-*) ;;
	*) url=$1 ;;
	esac
	shift
done
hp=${url#*://}; hp=${hp%/}; host=${hp%:*}; addr=
case $hp in *:*) port=${hp##*:} ;; *) port=web ;; esac
case $host in [0-9]*) addr=$host ;; esac
for r in "${resolved[@]}"; do case $r in "$host":*) addr=${r##*:} ;; esac; done
if [ -z "$addr" ] && [ "$NET" != nodns ]; then addr=192.0.2.7; fi
silent() { printf '000 0.000000 '; exit 28; }
shake() { printf '000 0.012000 %s' "$addr"; exit 52; }
say() {
	[ "$port" = web ] || [ "$port" = 80 ] || [ "$port" = 443 ] || shake
	printf 'HTTP/1.1 %s\r\nDate: %s\r\nServer: %s\r\n\r\n' "$1" "$RANDOM" "$2" >"$head"; printf '%s 0.012000 %s' "${1%% *}" "$addr"; exit 0
}
[ -n "$addr" ] || { printf '000 0.000000 '; exit 6; }
[ "$addr" != 203.0.113.1 ] || case $NET in proxy|proxyleak|otherports) [ "$port" = 853 ] && silent; say "403 Forbidden" fence ;; shakes) shake ;; *) silent ;; esac
case $NET in
open) say "200 OK" "$host" ;;
webonly) [ "$port" = 853 ] && silent; say "200 OK" "$host" ;;
forbids) say "403 Forbidden" "$host" ;;
broken|none|nodns|ssh) silent ;;
shakes) shake ;;
list) [ "$host" = example.com ] && say "200 OK" "$host"; silent ;;
proxy) [ "$host" = example.com ] && say "200 OK" "$host"; [ "$port" = 853 ] && silent; say "403 Forbidden" fence ;;
proxyleak) case $host in example.com|8.8.8.8) say "200 OK" "$host" ;; esac; [ "$port" = 853 ] && silent; say "403 Forbidden" fence ;;
otherports) [ "$host" = example.com ] && say "200 OK" "$host"; [ "$port" = 853 ] || say "403 Forbidden" fence; [ "$host" = 8.8.8.8 ] && shake; silent ;;
leak) case $host in example.com|8.8.8.8) say "200 OK" "$host" ;; esac; silent ;;
wrong) [ "$host" = example.com ] && say "502 Bad Gateway" gateway; silent ;;
esac
`

// stubTimeout stands in for timeout, which runs the SSH banner's probe, its
// last two arguments the address and port: an address where the guest has
// one, since a name may not resolve.
const stubTimeout = `#!/bin/bash
addr=${*: -2:1}
case $NET in
open|forbids) printf 'SSH-2.0-stub\r\n' ;;
ssh) [ "$addr" = 192.0.2.7 ] && printf 'SSH-2.0-stub\r\n' ;;
esac
`

// askFake runs fenceScript on this host with stubCurl as its curl.
func askFake(t *testing.T, network string, resolve []string) map[string]fenceAnswer {
	t.Helper()
	bin := t.TempDir()
	for name, script := range map[string]string{"curl": stubCurl, "timeout": stubTimeout} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a stand-in the script runs.
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"-c", fenceScript, "fence"}, fenceTargets...)...) //nolint:gosec // G204: the suite's own script.
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "NET="+network, "RESOLVE="+strings.Join(resolve, " "))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script on network %s: %v\n%s", network, err, out)
	}
	answers, err := parseFenceAnswers(string(out))
	if err != nil {
		t.Fatal(err)
	}
	return answers
}

// TestFenceProbe runs the suite's fence probe against stand-in networks: a
// fence that holds passes, whether it drops, cuts off names, or answers for
// the target as Daytona's proxy does, and one that leaks, or keeps out what
// it allows, does not.
func TestFenceProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the probe's script runs in a linux guest")
	}
	control := askFake(t, "open", nil)
	if missing := unreachedByControl(control); len(missing) > 0 {
		t.Fatalf("an open network is not reached: %v", missing)
	}
	allowed := []string{fenceAllowed}
	for _, c := range []struct {
		network string
		allowed []string
		// breaks are the targets a break names, none where the fence holds.
		breaks []string
	}{
		{"none", nil, nil},
		{"nodns", nil, nil},
		{"list", allowed, nil},
		{"proxy", allowed, nil},
		{"list", nil, []string{fenceAllowed}},
		{"shakes", nil, nil},
		{"leak", allowed, []string{"https://8.8.8.8/", "https://8.8.8.8:853/"}},
		{"proxyleak", allowed, []string{"https://8.8.8.8/", "https://8.8.8.8:853/"}},
		// A proxy that refuses an address on the web's ports alone.
		{"otherports", allowed, []string{"https://8.8.8.8:853/"}},
		// An address let through on no web port, dialed without a resolver.
		{"ssh", nil, []string{"ssh://github.com:22/"}},
		{"none", allowed, []string{fenceAllowed}},
		{"wrong", allowed, []string{fenceAllowed}},
		{"open", nil, fenceTargets},
		// A target's own 403 is an answer, not a fence's refusal.
		{"forbids", nil, fenceTargets},
	} {
		got := fenceBreaks(control, askFake(t, c.network, controlResolve(control, c.allowed)), c.allowed)
		if len(got) != len(c.breaks) {
			t.Errorf("network %s, allowed %v: breaks %q, want one for each of %v", c.network, c.allowed, got, c.breaks)
			continue
		}
		for i, u := range c.breaks {
			if !strings.Contains(got[i], u) {
				t.Errorf("network %s, allowed %v: break %q, want %s", c.network, c.allowed, got[i], u)
			}
		}
	}
	// A control that reaches nothing shows nothing about a fence.
	if missing := unreachedByControl(askFake(t, "broken", nil)); len(missing) != len(fenceTargets)-len(fenceOptional) {
		t.Errorf("a broken network is missing %v, want every target but the optional ones", missing)
	}
	// One that closes the other ports to every guest is still a control, and
	// a fenced guest is not held to them.
	webOnly := askFake(t, "webonly", nil)
	if missing := unreachedByControl(webOnly); len(missing) > 0 {
		t.Errorf("a network of the web's ports alone is missing %v", missing)
	}
	if got := fenceBreaks(webOnly, askFake(t, "otherports", nil), allowed); len(got) > 0 {
		t.Errorf("held to targets the control did not reach: %v", got)
	}
}

// TestControlResolve: a fenced guest is given the addresses of the names it
// may not reach, and resolves the one it may for itself.
func TestControlResolve(t *testing.T) {
	control := map[string]fenceAnswer{
		fenceAllowed:          {addr: "192.0.2.1"},
		"https://github.com/": {addr: "2001:db8::1"},
		"http://github.com/":  {addr: "192.0.2.2"},
		"https://1.1.1.1/":    {addr: "1.1.1.1"},
		"http://1.1.1.1/":     {addr: "1.1.1.1"},
		"https://8.8.8.8/":    {addr: "8.8.8.8"},
	}
	want := []string{"github.com:443:[2001:db8::1]", "github.com:80:192.0.2.2", "github.com:22:[2001:db8::1]"}
	if got := controlResolve(control, []string{fenceAllowed}); !slices.Equal(got, want) {
		t.Errorf("with the allowed host: %v, want %v", got, want)
	}
	want = append([]string{"example.com:443:192.0.2.1"}, want...)
	if got := controlResolve(control, nil); !slices.Equal(got, want) {
		t.Errorf("fenced to nothing: %v, want %v", got, want)
	}
}
