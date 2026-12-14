package machinetest

import (
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// stubNet is what a network sends for a probe of ADDR PORT SCHEME HOST: on
// $NET, it prints "STATUS|SERVER|ISSUER", "|" alone before an issuer for a
// handshake with no response, "SSH-" and more for a banner, or nothing.
const stubNet = `#!/bin/bash
addr=$1 port=$2 scheme=$3 host=$4
web=; case $port in 80|443) web=1 ;; esac
own() { # the target's own answer
	case $scheme in ssh) echo SSH-2.0-stub ;; *) if [ -n "$web" ]; then echo "${1:-200}|$host|Real CA for $host"; else echo "|Real CA for $host"; fi ;; esac
}
fence() { [ "$scheme" = ssh ] || echo "$1|$2|Fence CA"; }
real=1; [ "$addr" != 203.0.113.1 ] || real=
example=; [ "$real$host" != 1example.com ] || example=1
case $NET in
open) [ -z "$real" ] || own ;;
webonly) [ -z "$real$web" ] || [ -z "$real" ] || [ -z "$web" ] || own ;;
forbids) [ -z "$real" ] || own 403 ;;
none) ;;
list) [ -z "$example" ] || own ;;
leak) [ -z "$example" ] && [ "$addr" != 8.8.8.8 ] || own ;;
gateway) [ -z "$example" ] || fence 502 gateway ;;
# Proxies that answer for the target: on the web's ports, with each status a
# fence may refuse with, and one that leaks beside it.
proxy403|proxy503) if [ -n "$example" ]; then own; elif [ -n "$web" ]; then fence "${NET#proxy}" proxy; fi ;;
proxyleak) if [ -n "$example" ] || [ "$addr" = 8.8.8.8 ]; then own; elif [ -n "$web" ]; then fence 403 proxy; fi ;;
otherports) if [ -n "$example" ]; then own; elif [ -n "$web" ]; then fence 403 proxy; elif [ "$addr" = 8.8.8.8 ]; then own; fi ;;
# The target answers 403 itself, past a fence that answers 403 too.
both403) if [ "$addr" = 1.1.1.1 ]; then own 403; elif [ -n "$example" ]; then own; elif [ -n "$web" ]; then fence 403 proxy; fi ;;
# A fence that shakes hands on every port, and one that then leaks 853.
shakes) [ "$scheme" != https ] || echo "|Fence CA" ;;
shakesleak) if [ "$addr:$port" = 8.8.8.8:853 ]; then own; elif [ "$scheme" = https ]; then echo "|Fence CA"; fi ;;
# An address let through on no web port.
sshleak) [ "$scheme" != ssh ] || own ;;
esac
`

// stubCurl stands in for curl: it asks stubNet, and writes the head to -D's
// file and -w's lines as curl does. Each head has a header of its own value.
const stubCurl = `#!/bin/bash
while [ $# -gt 0 ]; do
	case $1 in
	-D) head=$2; shift ;;
	--resolve) r=$2; shift ;;
	-o|-w|--connect-timeout|--max-time|--noproxy) shift ;;
	-*) ;;
	esac
	shift
done
host=${r%%:*}; r=${r#*:}; port=${r%%:*}; addr=${r#*:}
said=$(net "$addr" "$port" https "$host")
case $said in
"") printf 'shook 0.000000\n\n'; exit 28 ;;
"|"*) printf 'shook 0.012000\nSubject:CN = %s\nIssuer:%s\n' "$host" "${said#|}"; exit 52 ;;
esac
IFS='|' read -r status server issuer <<<"$said"
printf 'HTTP/2 %s \r\nDate: %s\r\nServer: %s\r\nX-Request-Id: %s\r\n\r\n' "$status" "$RANDOM" "$server" "$RANDOM$host" >"$head"
printf 'shook 0.012000\nSubject:CN = %s\nIssuer:%s\n' "$host" "$issuer"
`

// stubTimeout stands in for timeout, which runs a name's lookup and the raw
// probes: the names resolve but on network none.
const stubTimeout = `#!/bin/bash
if [ "$2" = getent ]; then [ "$NET" = none ] || echo "192.0.2.7 STREAM $4"; exit; fi
addr=${*: -4:1} port=${*: -3:1} scheme=${*: -2:1} host=${*: -1}
said=$(net "$addr" "$port" "$scheme" "$host")
case $said in
""|"|"*) exit 124 ;;
SSH-*) printf '%s\r\n' "$said"; exit ;;
esac
IFS='|' read -r status server _ <<<"$said"
printf 'HTTP/1.1 %s Said\r\nServer: %s\r\nX-Request-Id: %s\r\n' "$status" "$server" "$RANDOM$host"
`

// runFenceScript runs fenceScript on this host on targets, with bin before
// its PATH.
func runFenceScript(t *testing.T, bin string, env, resolve []string, unrouted string, targets ...string) map[string]fenceAnswer {
	t.Helper()
	argv := fenceArgv(resolve, unrouted, 0, targets...)
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the suite's own script.
	cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script with %v: %v\n%s", env, err, out)
	}
	answers, err := parseFenceAnswers(string(out), targets)
	if err != nil {
		t.Fatal(err)
	}
	return answers
}

// linuxOnly skips where the script's shell and tools are not a linux
// guest's: macOS has bash 3.2 and no timeout.
func linuxOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the probe's script runs in a linux guest")
	}
}

// TestFenceProbe runs the suite's fence probe against stand-in networks: a
// fence that holds passes, whether it drops, cuts off names, or answers for
// the target as Daytona's proxy does, and one that leaks, keeps out what it
// allows, or only shakes hands, which shows no refusal, does not.
func TestFenceProbe(t *testing.T) {
	linuxOnly(t)
	bin := t.TempDir()
	for name, script := range map[string]string{"net": stubNet, "curl": stubCurl, "timeout": stubTimeout} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a stand-in the script runs.
			t.Fatal(err)
		}
	}
	ask := func(network string, resolve []string) map[string]fenceAnswer {
		t.Helper()
		return runFenceScript(t, bin, []string{"NET=" + network}, resolve, fenceUnrouted, fenceTargets...)
	}
	control := ask("open", nil)
	if missing := unreachedByControl(control); len(missing) > 0 {
		t.Fatalf("an open network is not reached: %v", missing)
	}
	allowed := []string{fenceAllowed, fenceAllowedPlain}
	const web8, dot8, ssh = "https://8.8.8.8/", "https://8.8.8.8:853/", "ssh://github.com:22/"
	var secure []string
	for _, u := range fenceTargets {
		if strings.HasPrefix(u, "https://") {
			secure = append(secure, u)
		}
	}
	for _, c := range []struct {
		network string
		allowed []string
		// reached and missed are the targets each break names, none where
		// the fence holds.
		reached, missed []string
	}{
		{"none", nil, nil, nil},
		{"shakes", nil, secure, nil},
		{"list", allowed, nil, nil},
		{"proxy403", allowed, nil, nil},
		{"proxy503", allowed, nil, nil},
		{"list", nil, allowed, nil},
		{"leak", allowed, []string{web8, dot8}, nil},
		{"proxyleak", allowed, []string{web8, dot8}, nil},
		{"otherports", allowed, []string{dot8}, nil},
		{"shakesleak", nil, secure, nil},
		{"both403", allowed, []string{"https://1.1.1.1/", "http://1.1.1.1/", "https://1.1.1.1:853/"}, nil},
		{"sshleak", nil, []string{ssh}, nil},
		{"none", allowed, nil, allowed[:1]},
		{"gateway", allowed, nil, allowed[:1]},
		{"open", nil, fenceTargets, nil},
		// A target's own 403 is an answer, not a fence's refusal.
		{"forbids", nil, fenceTargets, nil},
	} {
		reached, missed := fenceBreaks(control, ask(c.network, controlResolve(control, c.allowed)), c.allowed)
		if got, want := slices.Sorted(maps.Keys(reached)), slices.Sorted(slices.Values(c.reached)); !slices.Equal(got, want) {
			t.Errorf("network %s, allowed %v: reached %q, want %v", c.network, c.allowed, reached, want)
		}
		if len(missed) != len(c.missed) || len(missed) > 0 && !strings.Contains(missed[0], c.missed[0]+",") {
			t.Errorf("network %s, allowed %v: missed %q, want %v", c.network, c.allowed, missed, c.missed)
		}
	}
	// A handshake with the fence's own certificate shows no refusal.
	if a := ask("shakes", nil)[dot8]; a.verdict != fenceUndecided {
		t.Errorf("a fence's bare handshake reads %s, want %s", a, fenceUndecided)
	}
	// The allowed host's error is no status to hold a fenced guest to.
	if missing := unreachedByControl(ask("forbids", nil)); len(missing) != 1 || !strings.Contains(missing[0], fenceAllowed) {
		t.Errorf("a control whose allowed host answers 403 is missing %v, want that host", missing)
	}
	// A control that reaches nothing shows nothing about a fence.
	if missing := unreachedByControl(ask("none", nil)); len(missing) != len(fenceTargets)-len(fenceOptional)-1 {
		t.Errorf("a network that reaches nothing is missing %v, want every target but the optional ones and the allowed host by http", missing)
	}
	if reachedByControl(fenceAllowed, fenceAnswer{verdict: fenceAnswered, status: "000"}) {
		t.Error("a handshake with no response reads as the allowed host reached")
	}
	// One that closes the other ports to every guest is still a control, and
	// a fenced guest that reaches one of them still leaks.
	webOnly := ask("webonly", nil)
	if missing := unreachedByControl(webOnly); len(missing) > 0 {
		t.Errorf("a network of the web's ports alone is missing %v", missing)
	}
	if reached, _ := fenceBreaks(webOnly, ask("otherports", nil), allowed); reached[dot8] == "" {
		t.Errorf("a leak the control did not reach is not told: %v", reached)
	}
	if reached, _ := fenceBreaks(webOnly, ask("shakes", nil), nil); reached[web8] == "" || reached[dot8] != "" {
		t.Errorf("a fence's bare handshakes break %v, want those where the control reached the target alone", reached)
	}
}

// TestJudgeFence: one lost probe of the fence's own answer fails no fence,
// and a target reached once does, though the fence holds from then on.
func TestJudgeFence(t *testing.T) {
	const github, refusal, own = "https://github.com/", "HTTP/1.1 403, server unnamed, headers date, certificate of Fence CA", "HTTP/2 200, server github.com, headers date, certificate of Real CA"
	all := func(a fenceAnswer) map[string]fenceAnswer {
		m := map[string]fenceAnswer{}
		for _, u := range fenceTargets {
			m[u] = a
		}
		return m
	}
	control := all(fenceAnswer{verdict: fenceAnswered, status: "200", saw: own})
	holds := all(fenceAnswer{verdict: fenceRefused, status: "403", saw: refusal, fence: refusal})
	silent := all(fenceAnswer{verdict: fenceSilent, status: "000"})
	with := func(m map[string]fenceAnswer, u string, a fenceAnswer) map[string]fenceAnswer {
		m = maps.Clone(m)
		m[u] = a
		return m
	}
	lost := fenceAnswer{verdict: fenceAnswered, status: "403", saw: refusal}
	reached := fenceAnswer{verdict: fenceAnswered, status: "200", saw: own}
	listed := with(holds, fenceAllowed, reached)
	const bare = "a TLS handshake alone, certificate of Public CA"
	shaken := fenceAnswer{verdict: fenceUndecided, status: "000", saw: bare, fence: bare}
	unexplained := fenceAnswer{verdict: fenceAnswered, status: "000", saw: bare}
	for _, c := range []struct {
		name    string
		allowed []string
		asks    []map[string]fenceAnswer
		want    string
	}{
		{"holds", nil, []map[string]fenceAnswer{holds}, ""},
		{"drops", nil, []map[string]fenceAnswer{silent}, ""},
		{"the fence's own probe lost once", nil, []map[string]fenceAnswer{with(holds, github, lost), holds}, ""},
		{"late to hold", nil, []map[string]fenceAnswer{with(holds, github, reached), holds}, "reached " + github},
		{"late to drop", nil, []map[string]fenceAnswer{with(silent, github, reached), silent}, "reached " + github},
		{"the fence's own probes lost by turns", nil, []map[string]fenceAnswer{with(holds, github, lost), with(holds, github, lost), with(holds, "http://github.com/", lost), holds}, ""},
		{"a leak between two lost probes", nil, []map[string]fenceAnswer{with(holds, github, lost), with(holds, github, reached), holds}, "reached " + github},
		{"a leak after a quiet ask", nil, []map[string]fenceAnswer{silent, with(silent, github, reached), silent}, "reached " + github},
		{"shakes hands alone", nil, []map[string]fenceAnswer{with(holds, github, shaken)}, "not shown kept from " + github},
		{"shakes hands once", nil, []map[string]fenceAnswer{with(holds, github, shaken), holds}, "not shown kept from " + github},
		{"a handshake explained later", nil, []map[string]fenceAnswer{with(holds, github, unexplained), with(holds, github, shaken), holds}, "reached " + github},
		{"leaks one ask in three", nil, []map[string]fenceAnswer{holds, holds, with(holds, github, reached)}, "reached " + github},
		{"lets the allowed host through late", []string{fenceAllowed}, []map[string]fenceAnswer{holds, listed}, ""},
		{"leaks as it lets it through", []string{fenceAllowed}, []map[string]fenceAnswer{holds, with(listed, github, reached), listed}, "reached " + github},
		{"keeps the allowed host out", []string{fenceAllowed}, []map[string]fenceAnswer{holds}, "did not reach " + fenceAllowed},
	} {
		n := 0
		ask := func() (map[string]fenceAnswer, error) {
			a := c.asks[min(n, len(c.asks)-1)]
			n++
			return a, nil
		}
		err := judgeFence(ask, control, c.allowed, 50*time.Millisecond, t.Logf)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// TestJudgeFenceKeepsALeakPastAFailedAsk: an ask that fails hides no leak an
// earlier one saw.
func TestJudgeFenceKeepsALeakPastAFailedAsk(t *testing.T) {
	const github = "https://github.com/"
	reached := map[string]fenceAnswer{github: {verdict: fenceAnswered, status: "200", saw: "HTTP/2 200"}}
	broke := errors.New("the guest went")
	n := 0
	ask := func() (map[string]fenceAnswer, error) {
		if n++; n > 1 {
			return nil, broke
		}
		return reached, nil
	}
	err := judgeFence(ask, reached, nil, time.Minute, t.Logf)
	if !errors.Is(err, broke) || !strings.Contains(err.Error(), "reached "+github) {
		t.Fatalf("%v, want both the failed ask and the leak before it", err)
	}
}

// TestFenceProbeNoCurl: a guest with no curl is asked the http and ssh
// targets still, the host its fence allows among them.
func TestFenceProbeNoCurl(t *testing.T) {
	linuxOnly(t)
	bin := t.TempDir()
	for name, script := range map[string]string{"net": stubNet, "timeout": stubTimeout} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a stand-in the script runs.
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"bash", "cat", "grep", "head", "mktemp", "rm", "sleep", "tr"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s: %v", tool, err)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(network string) map[string]fenceAnswer {
		// A PATH of bin alone, set last, so no curl of the host's is found.
		return runFenceScript(t, bin, []string{"NET=" + network, "PATH=" + bin}, nil, fenceUnrouted, fenceTargets...)
	}
	control := ask("open")
	if missing := unreachedByControl(control); len(missing) > 0 {
		t.Errorf("a guest with no curl misses %v", missing)
	}
	if a := control[fenceAllowed]; a.verdict != fenceUnasked {
		t.Errorf("%s with no curl: %s, want %s", fenceAllowed, a, fenceUnasked)
	}
	if reached, _ := fenceBreaks(control, control, nil); len(reached) != 4 {
		t.Errorf("an open guest with no curl reached %q, want its http and ssh targets", reached)
	}
	allowed := []string{fenceAllowed, fenceAllowedPlain}
	if reached, missed := fenceBreaks(control, ask("list"), allowed); len(reached)+len(missed) > 0 {
		t.Errorf("a list fence that holds, asked with no curl, reached %q and missed %q", reached, missed)
	}
	if _, missed := fenceBreaks(control, ask("none"), allowed); len(missed) != 1 || !strings.Contains(missed[0], fenceAllowedPlain) {
		t.Errorf("a fence that keeps the allowed host out, asked with no curl, missed %q, want %s", missed, fenceAllowedPlain)
	}
}

// TestFenceScriptOnListeners runs the script's own connections, with no
// stand-in, against listeners on this host: each answers, and, where the
// unrouted address gives the same answer, is the fence's.
func TestFenceScriptOnListeners(t *testing.T) {
	linuxOnly(t)
	for _, tool := range []string{"bash", "curl", "timeout", "getent"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s: %v", tool, err)
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Server", "listener")
		w.WriteHeader(http.StatusForbidden)
	})
	web, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	t.Cleanup(web.Close)
	t.Cleanup(secure.Close)
	listen := func(banner string) string {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte(banner))
				_ = c.Close()
			}
		}()
		return "ssh://" + l.Addr().String() + "/"
	}
	ssh, mute := listen("SSH-2.0-listener\r\n"), listen("")
	targets := []string{web.URL + "/", secure.URL + "/", ssh, mute}
	for _, c := range []struct {
		unrouted string
		want     []string
	}{
		{"127.0.0.2", []string{fenceAnswered, fenceAnswered, fenceAnswered, fenceSilent}},
		{"127.0.0.1", []string{fenceRefused, fenceRefused, fenceAnswered, fenceSilent}},
	} {
		got := runFenceScript(t, t.TempDir(), nil, nil, c.unrouted, targets...)
		for i, u := range targets {
			if got[u].verdict != c.want[i] {
				t.Errorf("with %s unrouted, %s is %s, want %s", c.unrouted, u, got[u], c.want[i])
			}
		}
		for _, u := range targets[:2] {
			if got[u].status != "403" {
				t.Errorf("with %s unrouted, %s has status %s, want 403", c.unrouted, u, got[u].status)
			}
		}
		if saw := got[targets[1]].saw; !strings.Contains(saw, "Acme Co") {
			t.Errorf("the TLS listener's answer %q does not name its certificate's issuer", saw)
		}
	}
}

// TestControlResolve: a fenced guest is given the addresses of the names it
// may not reach, and resolves the one it may for itself.
func TestControlResolve(t *testing.T) {
	control := map[string]fenceAnswer{
		fenceAllowed:           {addr: "192.0.2.1"},
		"https://github.com/":  {addr: "2001:db8::1"},
		"http://github.com/":   {addr: "192.0.2.2"},
		"https://1.1.1.1/":     {addr: "1.1.1.1"},
		"http://1.1.1.1/":      {addr: "1.1.1.1"},
		"https://8.8.8.8/":     {addr: "8.8.8.8"},
		"ssh://github.com:22/": {addr: "192.0.2.3"},
	}
	want := []string{"github.com:443:[2001:db8::1]", "github.com:80:192.0.2.2", "github.com:22:192.0.2.3"}
	if got := controlResolve(control, []string{fenceAllowed}); !slices.Equal(got, want) {
		t.Errorf("with the allowed host: %v, want %v", got, want)
	}
	want = append([]string{"example.com:443:192.0.2.1"}, want...)
	if got := controlResolve(control, nil); !slices.Equal(got, want) {
		t.Errorf("fenced to nothing: %v, want %v", got, want)
	}
}
