package daytona

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// TestToolboxProbe measures whether a sandbox's toolbox answers after a boot
// and after a resume, whether one that is silent ever answers a later try,
// and how far each try gets (vm#336). It calls Daytona's REST API and the
// toolbox with net/http alone, and none of the driver's calls. It measures,
// so a silent toolbox does not fail it.
//
// It needs DAYTONA_API_KEY and DAYTONA_REGION, as TestConformance does, and
// DAYTONA_PROBE_OUT, the absolute path of a file that every event is appended to
// as a line of JSON. The file has the sandbox IDs, which a report to Daytona
// needs, and the test's log leaves them out. The probe removes the sandboxes it
// makes, after an interrupt too. These are optional:
//
//   - DISCO_VM_BASE is the image, which must have systemd. The probe then
//     runs systemd in each sandbox, as the driver does.
//   - DAYTONA_PROBE_SANDBOXES (2) sandboxes run at once.
//   - DAYTONA_PROBE_CYCLES (1) is how many times each is stopped and started
//     once, then paused and resumed three times.
//   - DAYTONA_PROBE_LONG_PAUSE (none), such as 1h, pauses a sandbox whose
//     toolbox gave no good answer after a resume for that long, and resumes it
//     again.
//
// Where HTTPS_PROXY is set, as in a discobox, the proxy makes the connection to
// Daytona. Every step up to the request sent is then the proxy's, and says
// nothing of Daytona's. Only the answers to the control calls do (observe).
func TestToolboxProbe(t *testing.T) {
	key, region := os.Getenv(APIKeyEnv), os.Getenv(RegionEnv)
	if key == "" || region == "" {
		t.Skipf("set %s and %s to probe toolboxes on Daytona", APIKeyEnv, RegionEnv)
	}
	p := &toolboxProbe{
		base: defaultBaseURL, key: key, region: region, image: os.Getenv(machine.BaseEnv),
		// Tries at each of these after Daytona reads the sandbox running.
		schedule: []time.Duration{0, time.Second, 5 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute},
		control:  30 * time.Second, tail: time.Minute, poll: 250 * time.Millisecond,
	}
	var err error
	if p.longPause, err = time.ParseDuration(probeEnv("DAYTONA_PROBE_LONG_PAUSE", "0s")); err != nil {
		t.Fatal(err)
	}
	// go test runs in the package's directory, where a relative path would put
	// sandbox IDs in the repository.
	name := os.Getenv("DAYTONA_PROBE_OUT")
	if name == "" {
		t.Skip("set DAYTONA_PROBE_OUT to the absolute path of a file for the measurements to probe toolboxes on Daytona")
	}
	if !filepath.IsAbs(name) {
		t.Fatalf("set DAYTONA_PROBE_OUT to the absolute path of a file for the measurements, not %q", name)
	}
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the file the developer named for this run
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	p.out = f
	sandboxes, err := strconv.Atoi(probeEnv("DAYTONA_PROBE_SANDBOXES", "2"))
	if err != nil {
		t.Fatal(err)
	}
	cycles, err := strconv.Atoi(probeEnv("DAYTONA_PROBE_CYCLES", "1"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p.run(ctx, t, sandboxes, cycles)
}

// TestToolboxProbeOnTheFake checks what the probe reports of a toolbox that
// answers and of one that hangs every call.
func TestToolboxProbeOnTheFake(t *testing.T) {
	for _, tc := range []struct {
		name string
		deaf int
		// tail is long where every call ends by itself, so a loaded host
		// has time, and cuts the silent calls off.
		tail time.Duration
		// control is past the schedule where no control call is expected.
		control time.Duration
		want    string
	}{
		{name: "answers", tail: time.Minute, control: time.Minute, want: verdictFirst},
		{name: "silent", deaf: 1, tail: 2 * time.Second, control: 20 * time.Millisecond, want: verdictNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			f.deafStarts = tc.deaf
			var out bytes.Buffer
			p := &toolboxProbe{
				base: f.srv.URL, key: fakeKey, region: "us-east", out: &out,
				schedule: []time.Duration{0, time.Second, time.Second + 50*time.Millisecond},
				control:  tc.control, tail: tc.tail, poll: 5 * time.Millisecond,
			}
			p.run(t.Context(), t, 1, 0)
			if got := p.counts["boot"][tc.want]; got != 1 {
				t.Fatalf("counts %v, want one boot counted %q", p.counts, tc.want)
			}
			var lists, controls int
			for line := range strings.Lines(out.String()) {
				var e probeEvent
				if err := json.Unmarshal([]byte(line), &e); err != nil {
					t.Fatal(err)
				}
				if e.Try == nil {
					continue
				}
				switch e.Try.Call {
				case "list":
					lists++
					if silent := e.Try.Status == 0; silent != (tc.deaf > 0) {
						t.Errorf("list: %+v", *e.Try)
					}
					if tc.deaf > 0 && e.Try.Layer != "request sent, no answer" {
						t.Errorf("a silent call reached %q", e.Try.Layer)
					}
				case "wrong-token":
					controls++
					if e.Try.Status != http.StatusUnauthorized {
						t.Errorf("wrong token: %+v", *e.Try)
					}
				}
			}
			if lists != 3 || (controls > 0) != (tc.deaf > 0) {
				t.Errorf("%d list calls and %d controls", lists, controls)
			}
		})
	}
}

// TestToolboxProbeVerdict checks that a slow answer, a lost first call, an error
// status, and silence are told apart.
func TestToolboxProbeVerdict(t *testing.T) {
	ok := func(call string, n int, end time.Duration) probeTry {
		return probeTry{Call: call, N: n, EndMS: end.Milliseconds(), Status: http.StatusOK}
	}
	silent := func(call string, n int) probeTry { return probeTry{Call: call, N: n, Error: "canceled"} }
	refused := func(call string, n int) probeTry {
		return probeTry{Call: call, N: n, Status: http.StatusUnauthorized, Error: "unauthorized"}
	}
	late := func(y probeTry) probeTry { y.AfterMS = 1000; return y }
	for _, tc := range []struct {
		name  string
		tries []probeTry
		want  string
	}{
		{"slow, but the first try", []probeTry{ok("list", 0, 5*time.Second), ok("exec", 0, 2*time.Second), ok("list", 1, time.Second)}, verdictFirst},
		{"the first try, past the driver's limit", []probeTry{ok("list", 0, 2*time.Minute), ok("exec", 0, time.Second)}, verdictLate},
		{"one call of the first try lost", []probeTry{silent("list", 0), ok("exec", 0, time.Second), ok("list", 1, time.Second)}, verdictLater},
		{"the first try lost", []probeTry{silent("list", 0), silent("exec", 0), ok("list", 1, time.Second), ok("exec", 2, time.Second)}, verdictLater},
		{"the first try refused", []probeTry{refused("list", 0), refused("exec", 0), ok("list", 1, time.Second), ok("exec", 1, time.Second)}, verdictErrors},
		{"one call refused and one lost", []probeTry{refused("list", 0), silent("exec", 0), ok("list", 1, time.Second), ok("exec", 1, time.Second)}, verdictLater},
		{"no exec answered after the first try's was lost", []probeTry{ok("list", 0, time.Second), silent("exec", 0)}, verdictHalf},
		{"every list answered and no exec", []probeTry{ok("list", 0, time.Second), silent("exec", 0), ok("list", 1, time.Second), silent("exec", 1)}, verdictHalf},
		{"error statuses", []probeTry{refused("list", 0), refused("exec", 0)}, verdictRefused},
		{"a new token alone answered", []probeTry{silent("list", 0), silent("exec", 0), ok("new-token", 3, time.Second)}, verdictToken},
		{"a body cut short", []probeTry{{Call: "list", Status: http.StatusOK, Error: "unexpected EOF"}}, verdictRefused},
		{"a first try after the second's time", []probeTry{late(ok("list", 0, time.Second)), late(ok("exec", 0, time.Second))}, verdictDelayed},
		{"a late first try lost", []probeTry{late(silent("list", 0)), late(silent("exec", 0)), ok("list", 1, time.Second), ok("exec", 1, time.Second)}, verdictLater},
		{"controls alone answered", []probeTry{silent("list", 0), silent("exec", 0), refused("wrong-token", 3)}, verdictNever},
	} {
		if got := verdict(tc.tries, time.Second); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// probeFake is a probe of the fake Daytona with short waits.
func probeFake(f *fakeAPI) *toolboxProbe {
	return &toolboxProbe{
		base: f.srv.URL, key: fakeKey, region: "us-east", out: io.Discard,
		schedule: []time.Duration{0}, control: time.Minute, tail: 2 * time.Second, poll: 5 * time.Millisecond,
	}
}

// noneLeft fails the test for a sandbox the fake still has.
func noneLeft(t *testing.T, f *fakeAPI) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sandboxes) == 0 {
		t.Error("no sandbox was made")
	}
	for _, s := range f.sandboxes {
		if s.status != statusDeleted {
			t.Errorf("sandbox %s (%s) was left behind", s.name, s.status)
		}
	}
}

// TestToolboxProbeCyclesOnTheFake checks the stops, starts, pauses, and resumes,
// and what follows a toolbox that is silent or refuses after a resume, or goes
// silent once its tries are done.
func TestToolboxProbeCyclesOnTheFake(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	boots := map[string]int{verdictFirst: 2}
	for _, tc := range []struct {
		name string
		set  func(*fakeAPI)
		want map[string]map[string]int
	}{
		{"answers", func(*fakeAPI) {}, map[string]map[string]int{"boot": boots, "resume": {verdictFirst: 3}}},
		{"silent after a resume", func(f *fakeAPI) { f.deafResumes = 1 }, map[string]map[string]int{
			"boot": boots, "resume": {verdictNever: 1}, "long-pause resume": {verdictFirst: 1},
		}},
		{"a gateway's error after a resume", func(f *fakeAPI) { f.deafResumes, f.deafStatus = 1, http.StatusGatewayTimeout }, map[string]map[string]int{
			"boot": boots, "resume": {verdictRefused: 1}, "long-pause resume": {verdictFirst: 1},
		}},
		// The third exec starts the process for the resumes to keep, after one
		// for each boot.
		{"silent once the tries are done", func(f *fakeAPI) { f.deafAtExec = 3 }, map[string]map[string]int{
			"boot": boots, "unanswered at prepare": {verdictNever: 1},
		}},
		{"a gateway's error once the tries are done", func(f *fakeAPI) { f.deafAtExec, f.deafStatus = 3, http.StatusGatewayTimeout }, map[string]map[string]int{
			"boot": boots, "unanswered at prepare": {verdictRefused: 1},
		}},
		{"a power call that fails", func(f *fakeAPI) { f.failPower = 3 }, map[string]map[string]int{"boot": boots, "resume": {verdictFirst: 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			tc.set(f)
			p := probeFake(f)
			p.longPause, p.callLimit = 10*time.Millisecond, 2*time.Second
			p.run(t.Context(), t, 1, 1)
			if !maps.EqualFunc(p.counts, tc.want, maps.Equal) {
				t.Errorf("counts %v, want %v", p.counts, tc.want)
			}
			noneLeft(t, f)
		})
	}
}

// TestToolboxProbeSeesAHungResume checks that a start or a resume Daytona
// carried out, and never answered, does not hold back the first try.
func TestToolboxProbeSeesAHungResume(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	f.hangPower = true
	p := probeFake(f)
	p.run(t.Context(), t, 1, 1)
	if got := p.counts["resume"][verdictFirst]; got != 3 {
		t.Errorf("counts %v, want three resumes counted %q", p.counts, verdictFirst)
	}
	if gap := p.delays["resume"][1]; gap >= readyAttempt.Milliseconds()/2 {
		t.Errorf("the clock started up to %d ms after a resume", gap)
	}
	noneLeft(t, f)
}

// TestToolboxProbeInterrupted checks that an interrupt leaves no sandbox: one
// being watched, and one whose create was under way.
func TestToolboxProbeInterrupted(t *testing.T) {
	for _, at := range []string{"/processes", "/sandboxes"} {
		t.Run(at, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			f.deafStarts = 1
			p := probeFake(f)
			p.tail = time.Minute
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.mu.Lock()
			f.onRequest = func(r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, at) {
					cancel()
				}
			}
			f.mu.Unlock()
			p.run(ctx, t, 1, 0)
			noneLeft(t, f)
		})
	}
}

// TestToolboxProbeFollowsNoRedirect checks that the client records a redirect
// and sends its token nowhere else.
func TestToolboxProbeFollowsNoRedirect(t *testing.T) {
	var followed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	y := (&toolboxProbe{}).do(t.Context(), "exec", http.MethodPost, srv.URL, "token", struct{}{})
	if followed.Load() || y.Status != http.StatusFound || y.answered() {
		t.Errorf("followed %v: %+v", followed.Load(), y)
	}
}

func probeEnv(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// toolboxProbe is one run of the probe.
type toolboxProbe struct {
	base, key, region, image string
	// schedule is when tries start, after Daytona first reads the sandbox
	// running. control is how old a silence is when its control calls start.
	// tail is how long after the last try every call still open may answer.
	schedule                 []time.Duration
	control, tail, longPause time.Duration
	poll                     time.Duration
	// callLimit bounds the calls to a toolbox that are not on the schedule.
	// Zero is callTimeout.
	callLimit time.Duration

	// refused counts the calls to Daytona's own API answered 401.
	refused atomic.Int64

	mu  sync.Mutex
	out io.Writer
	// counts are the transitions, by what they were (boot, resume,
	// long-pause resume) and by their verdict. A call off the schedule with no
	// good answer, and the watch after it, count as "unanswered at" its name.
	counts map[string]map[string]int
	// delays are, by transition, the longest a first try started after the
	// sandbox was seen running, and the longest gap_ms. An "unanswered at"
	// has the time its call was open for the gap_ms (probeRunning).
	delays map[string][2]int64
}

// The verdicts on a toolbox after a boot or a resume. A call is answered by a
// 2xx whose body came whole.
const (
	// verdictFirst: both calls of the first try were answered, each within the
	// driver's limit of one (readyAttempt).
	verdictFirst = "answered the first try"
	// verdictLate: both were answered, at least one after that limit.
	verdictLate = "answered the first try late"
	// verdictLater: nothing came back to a call of the first try, and each kind
	// of call that was not answered then was answered at a later try.
	verdictLater = "answered a later try only"
	// verdictErrors: the same, but every call of the first try that was not
	// answered got an error status. A gateway or a proxy can send one for a
	// silent toolbox (verdictRefused), so a 502 or a 504 there may be a silence
	// that ended.
	verdictErrors = "answered after errors"
	// verdictDelayed: both were answered, but one started no sooner than the
	// second try was due, so a silence before it would not show.
	verdictDelayed = "answered a first try that started late"
	// verdictHalf: the process list was answered and no exec was, or the other
	// way round.
	verdictHalf = "answered one kind of call only"
	// verdictToken: no call was answered but one with a new token.
	verdictToken = "answered a new token only"
	// verdictRefused: no call was answered, one with a new token neither, and
	// an error status or a cut body came back. A gateway or a
	// proxy can send an error status (a 502 or a 504) for a silent toolbox, so
	// read the error's text in the output before calling it answered.
	verdictRefused = "answered with errors only"
	// verdictNever: nothing came back to any call.
	verdictNever = "never answered"
	// verdictUnseen: Daytona was not seen to run the sandbox, or the probe
	// could not ask.
	verdictUnseen = "not measured"
)

// verdict judges the calls to one toolbox by their place in the schedule, the
// process list and the exec each by itself. second is when the second try was
// due, and zero where there is none.
func verdict(tries []probeTry, second time.Duration) string {
	var late, delayed, silent, refused, back, token bool
	answered := map[string]bool{}
	for _, y := range tries {
		if !y.main() {
			token = token || y.Call == "new-token" && y.answered()
			continue
		}
		back = back || y.Status != 0
		answered[y.Call] = answered[y.Call] || y.answered()
		if y.N > 0 {
			continue
		}
		delayed = delayed || second > 0 && y.AfterMS >= second.Milliseconds()
		switch {
		case y.answered():
			late = late || y.EndMS >= readyAttempt.Milliseconds()
		case y.Status != 0:
			refused = true
		default:
			silent = true
		}
	}
	switch list, exec := answered["list"], answered["exec"]; {
	case !list && !exec && token:
		return verdictToken
	case !list && !exec && back:
		return verdictRefused
	case !list && !exec:
		return verdictNever
	case !list || !exec:
		return verdictHalf
	case silent:
		return verdictLater
	case refused:
		return verdictErrors
	case delayed:
		return verdictDelayed
	case late:
		return verdictLate
	}
	return verdictFirst
}

// usable reports a verdict on a toolbox that lists processes and runs them.
func usable(v string) bool {
	return v == verdictFirst || v == verdictLate || v == verdictDelayed || v == verdictLater || v == verdictErrors
}

// maybeDeaf reports a verdict on a toolbox that gave no good answer to any
// call, so it may be deaf: an error status may be a gateway's.
func maybeDeaf(v string) bool { return v == verdictNever || v == verdictRefused }

// probeRunning is how the probe learned that a sandbox runs. The clock that
// tries are timed by starts when the read that said so returned.
type probeRunning struct {
	// ReadMS is how long that read took, and GapMS how long before the clock
	// started the last read that said otherwise had returned. SawOther is
	// false where no read said otherwise, and GapMS is then from the request
	// that had the sandbox run. For an "unanswered at", which nothing
	// started, it is from the start of the call that got no good answer.
	ReadMS   int64 `json:"read_ms"`
	GapMS    int64 `json:"gap_ms"`
	SawOther bool  `json:"saw_other"`
	// Started is Daytona's own time of the start, absent where the read had
	// none yet.
	Started time.Time `json:"started_at,omitzero"`
}

// probeEvent is one line of the probe's output.
type probeEvent struct {
	At         time.Time `json:"at"`
	Sandbox    string    `json:"sandbox"`
	Worker     int       `json:"worker"`
	Transition string    `json:"transition"`
	N          int       `json:"n"`
	Note       string    `json:"note,omitempty"`
	// Running is of the event that a sandbox was seen to run.
	Running *probeRunning `json:"running,omitempty"`
	Try     *probeTry     `json:"try,omitempty"`
}

// probeTry is one call on a TCP connection of its own. Every time is in
// milliseconds from the call's start, and absent for a step not reached. With
// a proxy, every step up to SentMS is the proxy's own, its TLS too where it
// ends TLS itself. TunnelMS is when it answered CONNECT, which does not show
// that it had connected on.
type probeTry struct {
	Call string `json:"call"`
	// N is the try's place in the schedule, from 0.
	N           int    `json:"try"`
	AfterMS     int64  `json:"after_running_ms"`
	Remote      string `json:"remote,omitempty"`
	Proxy       bool   `json:"proxy"`
	Proto       string `json:"proto,omitempty"`
	DNSMS       *int64 `json:"dns_ms,omitempty"`
	ConnectMS   *int64 `json:"connect_ms,omitempty"`
	TunnelMS    *int64 `json:"tunnel_ms,omitempty"`
	TLSMS       *int64 `json:"tls_ms,omitempty"`
	SentMS      *int64 `json:"sent_ms,omitempty"`
	FirstByteMS *int64 `json:"first_byte_ms,omitempty"`
	EndMS       int64  `json:"end_ms"`
	Layer       string `json:"layer"`
	Status      int    `json:"status,omitempty"`
	Error       string `json:"error,omitempty"`
	body        []byte
	failure     error
}

// answered is a 2xx whose body came whole.
func (y probeTry) answered() bool { return y.Status >= 200 && y.Status < 300 && y.Error == "" }

// main reports one of the calls the verdict is on. The rest are controls.
func (y probeTry) main() bool { return y.Call == "list" || y.Call == "exec" }

// probeSandbox is a sandbox the probe made.
type probeSandbox struct {
	id, name, toolbox, token string
	worker                   int
	// sleeper is a process started before the pauses, which a resume keeps.
	sleeper string
	n       int
}

// hide takes the sandbox's ID out of what is logged. Its name stays, which
// finds it in Daytona's dashboard.
func (sb *probeSandbox) hide(s string) string {
	if sb.id == "" {
		return s
	}
	return strings.ReplaceAll(s, sb.id, "<"+sb.name+">")
}

func (p *toolboxProbe) event(t *testing.T, sb *probeSandbox, transition, note string, try *probeTry) {
	t.Helper()
	p.write(t, sb, probeEvent{Transition: transition, Note: note, Try: try})
}

// write appends an event to the output, and logs its note.
func (p *toolboxProbe) write(t *testing.T, sb *probeSandbox, e probeEvent) {
	t.Helper()
	e.At, e.Sandbox, e.Worker, e.N = time.Now().UTC(), sb.id, sb.worker, sb.n
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.out != nil {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := p.out.Write(append(raw, '\n')); err != nil {
			t.Error(err)
		}
	}
	if e.Note != "" {
		t.Logf("sandbox %d, %s %d: %s", sb.worker, e.Transition, sb.n, sb.hide(e.Note))
	}
}

// do makes one call on a new connection, and records each step it reaches.
func (p *toolboxProbe) do(ctx context.Context, name, method, u, bearer string, in any) probeTry {
	y := probeTry{Call: name}
	var raw []byte
	if in != nil {
		var err error
		if raw, err = json.Marshal(in); err != nil {
			y.Error = err.Error()
			return y
		}
	}
	start := time.Now()
	// The transport may still report a step after a call is given up.
	var mu sync.Mutex
	step := func(at **int64) {
		ms := time.Since(start).Milliseconds()
		mu.Lock()
		defer mu.Unlock()
		if *at == nil {
			*at = &ms
		}
	}
	var lookup bool
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			lookup = true
		},
		DNSDone: func(i httptrace.DNSDoneInfo) {
			if i.Err == nil {
				step(&y.DNSMS)
			}
		},
		ConnectDone: func(_, addr string, err error) {
			if err == nil {
				step(&y.ConnectMS)
				mu.Lock()
				y.Remote = addr
				mu.Unlock()
			}
		},
		TLSHandshakeStart: func() {
			if y.Proxy {
				step(&y.TunnelMS)
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				step(&y.TLSMS)
			}
		},
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				step(&y.SentMS)
			}
		},
		GotFirstResponseByte: func() { step(&y.FirstByteMS) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, u, bytes.NewReader(raw))
	if err != nil {
		y.Error = err.Error()
		return y
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if via, err := http.ProxyFromEnvironment(req); err == nil && via != nil {
		y.Proxy = true
	}
	// HTTP/1.1 alone, as the driver has it (newAPI).
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true,
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}, CheckRedirect: func(*http.Request, []*http.Request) error {
		// A redirect is recorded as the status it is. The driver follows none
		// either (refuseRedirect), so its credentials go nowhere else.
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	var status int
	var proto string
	var body []byte
	if err == nil {
		status, proto = resp.StatusCode, resp.Proto
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
		_ = resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	done := y
	done.Status, done.Proto, done.body, done.EndMS = status, proto, body, time.Since(start).Milliseconds()
	secure := strings.HasPrefix(u, "https:")
	switch {
	case status != 0 && err == nil:
		done.Layer = "answered"
	case done.FirstByteMS != nil:
		done.Layer = "answer begun, not finished"
	case done.SentMS != nil:
		done.Layer = "request sent, no answer"
	case done.ConnectMS == nil && lookup && done.DNSMS == nil:
		done.Layer = "no DNS answer"
	case done.ConnectMS == nil:
		done.Layer = "no TCP connection"
	case secure && done.Proxy && done.TunnelMS == nil:
		done.Layer = "no tunnel from the proxy"
	case secure && done.TLSMS == nil:
		done.Layer = "no TLS handshake"
	default:
		done.Layer = "request not sent"
	}
	if err == nil && status >= 300 {
		err = errorOf(status, body, resp.Status)
	}
	if err != nil {
		done.Error, done.failure = err.Error(), err
	}
	return done
}

// api is a call to Daytona's own API, whose answer is decoded into out.
func (p *toolboxProbe) api(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	y := p.do(ctx, "api", method, p.base+path, p.key, in)
	// Daytona was seen to refuse a good key for some seconds (Dec 22, 2026).
	// A call refused so did nothing, so it is made again, and counted.
	for y.Status == http.StatusUnauthorized && ctx.Err() == nil {
		p.refused.Add(1)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			y = p.do(ctx, "api", method, p.base+path, p.key, in)
		}
	}
	if !y.answered() {
		if y.failure == nil {
			return fmt.Errorf("%s %s: %s", method, path, y.Error)
		}
		return fmt.Errorf("%s %s: %w", method, path, y.failure)
	}
	if out == nil || len(bytes.TrimSpace(y.body)) == 0 {
		return nil
	}
	return json.Unmarshal(y.body, out)
}

// until reads the sandbox until Daytona reports it status, and says how it
// learned. A read that fails is made again: one lost read must not take the
// transition out of the counts. since is when the change was asked for.
func (p *toolboxProbe) until(ctx context.Context, sb *probeSandbox, status string, since time.Time) (probeRunning, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	var last string
	prior, sawOther := since, false
	for {
		var got sandbox
		asked := time.Now()
		read, cancelRead := context.WithTimeout(ctx, readyAttempt)
		err := p.api(read, http.MethodGet, "/sandboxes/"+sb.id, nil, &got)
		cancelRead()
		switch {
		case err != nil:
			last = err.Error()
		case got.Status == status:
			sb.toolbox = strings.TrimRight(got.ToolboxURL, "/")
			return probeRunning{ReadMS: time.Since(asked).Milliseconds(), GapMS: time.Since(prior).Milliseconds(), SawOther: sawOther, Started: got.Started}, nil
		case got.Status == statusFailed || got.Status == statusLost || !live(got):
			return probeRunning{}, fmt.Errorf("the sandbox is %s: %s", got.Status, got.Error)
		default:
			last, prior, sawOther = got.Status, time.Now(), true
		}
		select {
		case <-ctx.Done():
			return probeRunning{}, fmt.Errorf("the sandbox did not become %s (last: %s): %w", status, last, ctx.Err())
		case <-time.After(p.poll):
		}
	}
}

func (p *toolboxProbe) mint(ctx context.Context, sb *probeSandbox) (string, error) {
	var token accessToken
	if err := p.api(ctx, http.MethodPost, "/sandboxes/"+sb.id+"/access-token", map[string]any{"operations": []string{"toolbox"}}, &token); err != nil {
		return "", err
	}
	if token.Token == "" {
		return "", errors.New("the toolbox token came empty")
	}
	return token.Token, nil
}

// mintUntil mints a token, asking again until Daytona gives one or ctx ends:
// it may give none before the sandbox runs.
func (p *toolboxProbe) mintUntil(ctx context.Context, sb *probeSandbox) (string, error) {
	for {
		try, cancel := context.WithTimeout(ctx, readyAttempt)
		token, err := p.mint(try, sb)
		cancel()
		if err == nil {
			return token, nil
		}
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(p.poll):
		}
	}
}

// observe tries the toolbox on the schedule once the sandbox runs, and says
// whether it was ever answered. Tries overlap: one that hangs stays open to
// the end, so a late answer to it shows, and holds back none after it.
//
// The token is minted beside the reads that wait for the sandbox to run, so the
// first try goes out as soon as Daytona reads it running, where Daytona mints
// one before that. since is when the sandbox was asked to run, or when the call
// that got no good answer began (ask).
func (p *toolboxProbe) observe(ctx context.Context, t *testing.T, sb *probeSandbox, transition string, since time.Time) (v string, err error) {
	t.Helper()
	sb.n++
	var tries []probeTry
	var how probeRunning
	v = verdictUnseen
	defer func() {
		layers := map[string]int{}
		for _, y := range tries {
			if y.main() && !y.answered() {
				layers[fmt.Sprintf("%s (status %d)", y.Layer, y.Status)]++
			}
		}
		p.mu.Lock()
		if p.counts == nil {
			p.counts = map[string]map[string]int{}
		}
		if p.counts[transition] == nil {
			p.counts[transition] = map[string]int{}
		}
		p.counts[transition][v]++
		if p.delays == nil {
			p.delays = map[string][2]int64{}
		}
		worst := p.delays[transition]
		for _, y := range tries {
			if y.main() && y.N == 0 {
				worst[0] = max(worst[0], y.AfterMS)
			}
		}
		worst[1] = max(worst[1], how.GapMS)
		p.delays[transition] = worst
		p.mu.Unlock()
		p.event(t, sb, transition, fmt.Sprintf("%s; calls not answered: %v", v, layers), nil)
	}()

	minting, cancelMint := context.WithCancel(ctx)
	defer cancelMint()
	minted := make(chan struct{})
	var token string
	var mintErr error
	go func() {
		defer close(minted)
		token, mintErr = p.mintUntil(minting, sb)
	}()
	if how, err = p.until(ctx, sb, statusRunning, since); err != nil {
		cancelMint()
		<-minted
		return v, err
	}
	running := time.Now()
	p.write(t, sb, probeEvent{Transition: transition, Running: &how})
	stop := time.AfterFunc(callTimeout, cancelMint)
	<-minted
	stop.Stop()
	if mintErr != nil {
		return v, fmt.Errorf("mint a toolbox token: %w", mintErr)
	}
	if waited := time.Since(running); waited > time.Second {
		p.event(t, sb, transition, fmt.Sprintf("the token came %s after it ran, so the first try is late", waited.Round(time.Millisecond)), nil)
	}
	sb.token = token

	parent := ctx
	ctx, cancel := context.WithDeadline(ctx, running.Add(p.schedule[len(p.schedule)-1]+p.tail))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		open int
	)
	// No return leaves a call running, which would write to tries.
	defer func() { cancel(); wg.Wait() }()
	call := func(n int, name, method, u, bearer string, in any) {
		after := time.Since(running)
		main := probeTry{Call: name}.main()
		if main {
			mu.Lock()
			open++
			mu.Unlock()
		}
		wg.Go(func() {
			y := p.do(ctx, name, method, u, bearer, in)
			y.N, y.AfterMS = n, after.Milliseconds()
			p.event(t, sb, transition, "", &y)
			mu.Lock()
			defer mu.Unlock()
			tries = append(tries, y)
			if main {
				open--
			}
		})
	}
	processes := func(id string) string { return sb.toolbox + "/" + id + "/processes" }
	// state says whether both kinds of call were answered, and whether one is
	// still open.
	state := func() (answered, pending bool) {
		mu.Lock()
		defer mu.Unlock()
		by := func(call string) bool {
			return slices.ContainsFunc(tries, func(y probeTry) bool { return y.Call == call && y.answered() })
		}
		return by("list") && by("exec"), open > 0
	}
	for i, at := range p.schedule {
		// One that answered, with no call still open, is not watched past its
		// third try.
		if answered, pending := state(); i >= 3 && answered && !pending {
			break
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(time.Until(running.Add(at))):
		}
		answered, pending := state()
		if i >= 3 && answered && !pending {
			break
		}
		call(i, "list", http.MethodGet, processes(sb.id), token, nil)
		call(i, "exec", http.MethodPost, processes(sb.id), token, startRequest{Kind: "exec", Argv: []string{"true"}, Stdin: "closed"})
		if at < p.control || answered {
			continue
		}
		// The same host, asked what it can answer with no sandbox: it
		// answers these where the silence is behind it. None of them, nor
		// the calls to Daytona's API, holds back the next try.
		call(i, "wrong-token", http.MethodGet, processes(sb.id), "wrong", nil)
		call(i, "no-such-sandbox", http.MethodGet, processes("00000000-0000-0000-0000-000000000000"), token, nil)
		wg.Go(func() {
			fresh, err := p.mint(ctx, sb)
			if err != nil {
				p.event(t, sb, transition, fmt.Sprintf("no new token %s after it ran: %v", at, err), nil)
				return
			}
			call(i, "new-token", http.MethodGet, processes(sb.id), fresh, nil)
		})
		wg.Go(func() {
			var got sandbox
			if err := p.api(ctx, http.MethodGet, "/sandboxes/"+sb.id, nil, &got); err != nil {
				p.event(t, sb, transition, "Daytona's API: "+err.Error(), nil)
				return
			}
			p.event(t, sb, transition, fmt.Sprintf("a call unanswered %s after it ran; Daytona reads it %s %s", at, got.Status, got.Error), nil)
		})
	}
	// Calls still open get the tail to answer in.
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(p.tail):
		cancel()
		<-finished
	}
	if err := parent.Err(); err != nil {
		return v, err // cut short, so it says nothing of the toolbox
	}
	var second time.Duration
	if len(p.schedule) > 1 {
		second = p.schedule[1]
	}
	return verdict(tries, second), nil
}

// ask makes a call to the toolbox that is not on the schedule, and records it.
// One with no good answer is watched on the schedule before anything else
// changes the sandbox, and counted apart, since even an error status may be a
// gateway's for a silent toolbox. v is then its verdict.
func (p *toolboxProbe) ask(ctx context.Context, t *testing.T, sb *probeSandbox, name, method, path string, in any) (y probeTry, v string, err error) {
	t.Helper()
	limit := p.callLimit
	if limit == 0 {
		limit = callTimeout
	}
	call, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	began := time.Now()
	y = p.do(call, name, method, sb.toolbox+"/"+sb.id+"/processes"+path, sb.token, in)
	p.event(t, sb, name, "", &y)
	if ctx.Err() != nil {
		return y, "", ctx.Err()
	}
	if !y.answered() {
		v, err = p.observe(ctx, t, sb, "unanswered at "+name, began)
	}
	return y, v, err
}

// prepare starts systemd, where the probe was given a base, and a process for
// the resumes to keep.
func (p *toolboxProbe) prepare(ctx context.Context, t *testing.T, sb *probeSandbox) error {
	t.Helper()
	start := func(req startRequest) (string, error) {
		y, _, err := p.ask(ctx, t, sb, "prepare", http.MethodPost, "", req)
		if err != nil {
			return "", err
		}
		if !y.answered() {
			return "", fmt.Errorf("%w: %s", errNotAnswered, y.Error)
		}
		var info processInfo
		err = json.Unmarshal(y.body, &info)
		return info.ID, err
	}
	if p.image != "" {
		if _, err := start(startRequest{Kind: "exec", Argv: []string{"sh", "-c", systemdScript}, Cwd: "/", Stdin: "closed", Name: systemdProcess, Tag: systemdTag, KeepLogs: "until_cleanup"}); err != nil {
			return fmt.Errorf("start systemd: %w", err)
		}
	}
	var err error
	sb.sleeper, err = start(startRequest{Kind: "exec", Argv: []string{"sleep", "86400"}, Stdin: "closed"})
	return err
}

// errNotAnswered is a call of prepare's that the toolbox gave no 2xx.
var errNotAnswered = errors.New("the toolbox did not answer")

// checkSleeper notes whether the process from before a resume still runs. v is
// the toolbox's verdict where it was silent to that.
func (p *toolboxProbe) checkSleeper(ctx context.Context, t *testing.T, sb *probeSandbox, transition string) (v string, err error) {
	t.Helper()
	y, v, err := p.ask(ctx, t, sb, "sleeper", http.MethodGet, "/"+sb.sleeper, nil)
	var info processInfo
	_ = json.Unmarshal(y.body, &info)
	p.event(t, sb, transition, fmt.Sprintf("the process from before the pause: state %q, HTTP %d", info.State, y.Status), nil)
	return v, err
}

// reached reports whether a sandbox of a status is where a power action takes
// it, or on its way.
func reached(action, status string) bool {
	switch action {
	case "stop":
		return status == statusStopping || status == statusStopped
	case "pause":
		return status == statusPausing || status == statusPaused
	}
	return status == statusRunning || starting[status] // start and resume
}

// move asks Daytona for a change of the sandbox's power, waits for it where
// status names one to wait for, and says when it first asked. A call that
// fails is made again unless the sandbox reads as changed all the same.
func (p *toolboxProbe) move(ctx context.Context, sb *probeSandbox, action, status string) (time.Time, error) {
	asked := time.Now()
	if err := p.again(ctx, func(try context.Context) error { return p.power(ctx, try, sb, action) }); err != nil {
		return asked, err
	}
	if status == "" {
		return asked, nil
	}
	_, err := p.until(ctx, sb, status, asked)
	return asked, err
}

// power makes one power call, bounded by try. The sandbox is read beside a call
// that takes long, and once more after one that fails: one carried out and not
// answered must not hold back the first try.
func (p *toolboxProbe) power(ctx, try context.Context, sb *probeSandbox, action string) error {
	call, cancel := context.WithCancel(try)
	answer := make(chan error, 1)
	go func() { answer <- p.api(call, http.MethodPost, "/sandboxes/"+sb.id+"/"+action, nil, nil) }()
	done := func() bool {
		// A call that failed may have used up try, so the read has its own time.
		read, cancel := context.WithTimeout(ctx, readyAttempt)
		defer cancel()
		var got sandbox
		return p.api(read, http.MethodGet, "/sandboxes/"+sb.id, nil, &got) == nil && reached(action, got.Status)
	}
	for {
		select {
		case err := <-answer:
			cancel()
			if err == nil || done() {
				return nil
			}
			return err
		case <-time.After(time.Second):
			if done() {
				cancel()
				<-answer
				return nil
			}
		}
	}
}

// pullImage has Daytona pull the base, or replay the driver's pull of it.
func (p *toolboxProbe) pullImage(ctx context.Context) (string, error) {
	if p.image == "" {
		return "", nil
	}
	name := baseImageName(p.image)
	var op, img image
	if err := p.api(ctx, http.MethodPost, "/images", map[string]any{"name": name, "source": map[string]string{"type": "registry", "ref": p.image}}, &op); err != nil {
		return "", err
	}
	for {
		if err := p.api(ctx, http.MethodGet, "/images/"+op.ID, nil, &img); err != nil {
			return "", err
		}
		switch img.Status {
		case "ready":
			return name, nil
		case "failed":
			return "", errors.New(img.Error)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// run probes that many sandboxes at once. An end of ctx, such as an interrupt,
// cuts it short, and is no failure: it still removes the sandboxes.
func (p *toolboxProbe) run(ctx context.Context, t *testing.T, sandboxes, cycles int) {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		// Time is left to remove the sandboxes in.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-2*time.Minute))
		defer cancel()
	}
	imageName, err := p.pullImage(ctx)
	if err != nil {
		// A key may make sandboxes and pull no images. The driver has pulled
		// the base into most projects; a create fails where it has not.
		imageName = baseImageName(p.image)
		t.Logf("pull the base: %v; using the project's image %s", err, imageName)
	}
	var wg sync.WaitGroup
	for i := range sandboxes {
		wg.Go(func() {
			err := p.sandbox(ctx, t, i, imageName, cycles)
			switch {
			case err != nil && ctx.Err() != nil:
				t.Logf("sandbox %d: cut short: %v", i, err)
			case err != nil:
				t.Errorf("sandbox %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := p.refused.Load(); n > 0 {
		t.Logf("Daytona's API answered 401 to %d calls, each made again", n)
	}
	for _, transition := range slices.Sorted(maps.Keys(p.counts)) {
		c := p.counts[transition]
		all := 0
		for _, n := range c {
			all += n
		}
		worst := p.delays[transition]
		gap := "the clock started late by at most"
		if strings.HasPrefix(transition, "unanswered at") {
			gap = "the call before was open for"
		}
		t.Logf("%s: %d in all: %v; the latest first try started %d ms after the clock did, and %s %d ms (gap_ms)", transition, all, c, worst[0], gap, worst[1])
	}
}

// again makes a call up to five times, each bounded.
func (p *toolboxProbe) again(ctx context.Context, call func(context.Context) error) error {
	var err error
	for range 5 {
		try, cancel := context.WithTimeout(ctx, readyAttempt)
		err = call(try)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

// remove deletes the sandbox, asking again until Daytona takes the delete, and
// waits until it reads deleted or not found.
func (p *toolboxProbe) remove(ctx context.Context, sb *probeSandbox) error {
	path, taken := "/sandboxes/"+sb.id, false
	last := errors.New("not deleted")
	for {
		try, cancel := context.WithTimeout(ctx, readyAttempt)
		if !taken {
			err := p.api(try, http.MethodDelete, path, nil, nil)
			if taken = err == nil || isNotFound(err); !taken {
				last = err
			}
		}
		if taken {
			var got sandbox
			err := p.api(try, http.MethodGet, path, nil, &got)
			switch {
			case isNotFound(err) || err == nil && got.Status == statusDeleted:
				cancel()
				return nil
			case err != nil:
				last = err
			default:
				last = fmt.Errorf("the delete was taken, and the sandbox is still %s", got.Status)
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			return last
		case <-time.After(p.poll):
		}
	}
}

// hidden is err with the sandbox's ID taken out (hide).
func (sb *probeSandbox) hidden(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(sb.hide(err.Error()))
}

// sandbox takes one sandbox through its boots and resumes, and removes it.
func (p *toolboxProbe) sandbox(ctx context.Context, t *testing.T, worker int, imageName string, cycles int) (err error) {
	t.Helper()
	sb := &probeSandbox{name: "toolbox-probe-" + fsutil.RandomHex(6), worker: worker}
	defer func() { err = sb.hidden(err) }()
	body := createSandbox{
		Name: sb.name, Image: imageName, Labels: map[string]string{"ai.discobox.vm.probe": "toolbox"},
		Region: p.region, Persistent: true, CPU: 1, CoresMax: 1, MemoryMiB: 2048, MemoryMaxMiB: 2048,
		Lifecycle: vmLifecycle, IdempotencyKey: sb.name,
	}
	// A create whose answer is lost may have made the sandbox. Asked again by
	// its key, Daytona answers the one it made.
	asking := false
	create := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err // never sent, so there is nothing to remove
		}
		asking = true
		var made createAnswer
		err := p.api(ctx, http.MethodPost, "/sandboxes", body, &made)
		sb.id = made.ID
		return err
	}
	asked := time.Now()
	if err := p.again(ctx, create); err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("create %s, which may exist all the same: %w", sb.name, err)
		}
		if !asking {
			return err
		}
		// Cut short, so it is asked once more, only to learn what to remove.
		last, cancel := context.WithTimeout(context.WithoutCancel(ctx), readyAttempt)
		defer cancel()
		if rerr := create(last); rerr != nil {
			t.Errorf("sandbox %s may be left behind, delete it: %v", sb.name, rerr)
			return err
		}
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		if err := p.remove(cctx, sb); err != nil {
			t.Errorf("sandbox %s may be left behind, delete it: %v", sb.name, sb.hidden(err))
		}
	}()
	if _, err := p.observe(ctx, t, sb, "boot", asked); err != nil {
		if ctx.Err() != nil {
			return err
		}
		t.Errorf("sandbox %d: the first boot: %v", worker, sb.hidden(err))
	}
	for n := range cycles {
		// A cycle that fails does not end the ones after it.
		if err := p.cycle(ctx, t, sb); err != nil {
			if ctx.Err() != nil {
				return err
			}
			t.Errorf("sandbox %d: cycle %d was cut short: %v", worker, n+1, sb.hidden(err))
		}
	}
	return nil
}

// cycle stops and starts the sandbox, then pauses and resumes it three times.
func (p *toolboxProbe) cycle(ctx context.Context, t *testing.T, sb *probeSandbox) error {
	t.Helper()
	if _, err := p.move(ctx, sb, "stop", statusStopped); err != nil {
		return err
	}
	asked, err := p.move(ctx, sb, "start", "")
	if err != nil {
		return err
	}
	v, err := p.observe(ctx, t, sb, "boot", asked)
	if err != nil {
		return err
	}
	if !usable(v) {
		return nil // nothing runs in it for a resume to keep
	}
	if err := p.prepare(ctx, t, sb); errors.Is(err, errNotAnswered) {
		p.event(t, sb, "boot", "no process for a resume to keep: "+err.Error(), nil)
		return nil
	} else if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	for range 3 {
		if v, err = p.resume(ctx, t, sb, "resume", 0); err != nil {
			return err
		}
		if usable(v) {
			continue
		}
		if maybeDeaf(v) && p.longPause > 0 {
			_, err = p.resume(ctx, t, sb, "long-pause resume", p.longPause)
		}
		return err
	}
	return nil
}

// resume pauses the sandbox, holds it so, resumes it, and watches it. Its
// verdict is the last one on the toolbox.
func (p *toolboxProbe) resume(ctx context.Context, t *testing.T, sb *probeSandbox, transition string, hold time.Duration) (string, error) {
	t.Helper()
	if _, err := p.move(ctx, sb, "pause", statusPaused); err != nil {
		return verdictUnseen, err
	}
	select {
	case <-ctx.Done():
		return verdictUnseen, ctx.Err()
	case <-time.After(hold):
	}
	asked, err := p.move(ctx, sb, "resume", "")
	if err != nil {
		return verdictUnseen, err
	}
	v, err := p.observe(ctx, t, sb, transition, asked)
	if err != nil || !usable(v) {
		return v, err
	}
	// One that goes silent after its tries has the later verdict.
	if later, err := p.checkSleeper(ctx, t, sb, transition); err != nil || later != "" {
		return later, err
	}
	return v, nil
}
