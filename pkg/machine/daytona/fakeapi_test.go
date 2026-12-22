package daytona

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/copyin"
)

// fakeAPI is Daytona's v2 API and toolbox with no cloud behind them, as the
// driver calls them, and as they answered on Dec 5, 2026. A sandbox is a
// directory standing in for its disk, and a fork a copy of it. Memory is not
// modeled: a pause is a status. The toolbox runs the argv the driver sends
// on this host, in the sandbox's directory, and plays the driver's own
// scripts (systemd, copies, info) instead.
//
// Its listing pages pageSize at a time, and lags as Daytona's did: a
// sandbox made is listed lag after, and one deleted is listed, as it was,
// for lag more.
type fakeAPI struct {
	dir string
	srv *httptest.Server

	mu        sync.Mutex
	sandboxes []*fakeSandbox
	procs     map[string]*fakeProc
	images    []*fakeImage
	tokens    []*fakeToken
	seq       int
	pageSize  int
	lag       time.Duration
	// stdinCalls counts the calls that carried stdin.
	stdinCalls int
	// pendingFence answers a fence pending once before it is applied, as
	// Daytona did for a couple of seconds after a change.
	pendingFence bool
	// bootingFence is how many reads of a new sandbox's fence answer it
	// pending, "waiting for running state (current status booting)", while
	// the sandbox reads running, as Daytona did on Dec 8, 2026.
	bootingFence int
	// breakStreams cuts each process's first output stream after its first
	// frame, with no eof, as a connection that breaks does.
	breakStreams bool
	// deafStarts makes the toolbox of each of that many sandbox starts
	// (a create's run included) hang every call until the sandbox is
	// restarted, as one started fork in eight was seen to.
	deafStarts int
	// deafResumes does the same for that many resumes. A resume after them
	// answers again, which Daytona was not seen to do (DESIGN.md), so a test
	// can tell what follows it.
	// Where deafStatus is set, a deaf toolbox's calls get that status, as
	// from a gateway, and do not hang.
	deafResumes int
	deafStatus  int
	// deafAtExec makes a toolbox deaf at that start of a process, counted
	// from 1 across the fake's sandboxes.
	deafAtExec int
	// failPower fails that many stops, starts, pauses, and resumes with a
	// 502, every other one after it was carried out.
	failPower int
	// hangPower holds the answer to each start and resume, carried out, until
	// its client gives it up.
	hangPower bool
	// onRequest is told of each request before it is served.
	onRequest func(*http.Request)
	// restarts counts the sandbox restarts asked for.
	restarts int
	// refuseRenew answers every lifecycle change 503.
	refuseRenew bool
	// refuseStop answers every stop 503.
	refuseStop bool
	// failRead answers every read of the sandbox of this ID 500.
	failRead string
	// toolboxURL, when set, is the toolbox URL a read of a sandbox reports.
	toolboxURL string
	// relist lists a deleted sandbox again, as it was, for good, as
	// Daytona's search was seen to after once leaving it out.
	relist bool
	// closing is closed when the fake closes, ending the calls a deaf
	// toolbox holds.
	closing chan struct{}
	// gateway serves every signed preview URL, over TLS: the token in a
	// request's hostname says whose it is.
	gateway *httptest.Server
	// requests are every request's host, path, and Authorization, for the
	// test of where the key goes.
	requests []fakeRequest
	// holdLabels, if set, is called with a sandbox's ID before its labels
	// are set, f.mu not held: a test holds a label write there.
	holdLabels func(id string)
	// evictedHead has every output stream skip its first frame, and
	// evictedMiddle skip nothing but say it did after the first: each
	// announced by a warning event, as Daytona's retention is.
	evictedHead, evictedMiddle atomic.Bool
	// refuseSignal answers every process signal 500, the process running
	// on.
	refuseSignal atomic.Bool
	// dropCreate makes the next create's sandbox and answers it 503, and
	// failStdin refuses every write of stdin data after the first.
	dropCreate, failStdin atomic.Bool
	// failStdinAt answers the n'th write of stdin data (counting from 1,
	// as stdinCalls does) 502, as Daytona's gateway once did, and no other.
	failStdinAt atomic.Int64
	// dropFork makes the next fork and answers it 503.
	dropFork atomic.Bool
	// emptyFirstPage answers a search's first page empty, with a cursor.
	emptyFirstPage atomic.Bool
	// lastCreated is the newest sandbox's creation time (createdAt).
	lastCreated time.Time
	// hideFromSearch, if set, leaves each sandbox it reports out of the
	// listing, as a label write the listing lags; f.mu is held.
	hideFromSearch func(id string) bool
	// staleStarts is how many reads by ID answer a sandbox assigned after
	// the first that answers it running, each time it is created, started
	// or resumed, as Daytona's did on Dec 8, 2026.
	staleStarts int
	// renewStep, if set, is called with a sandbox's ID before its
	// lifecycle is set, f.mu not held, and refuses it if it reports so.
	renewStep func(id string) (fail bool)
	// refuseNetwork refuses every policy write. staleNetwork takes one but
	// goes on reporting the previous revision applied, as Daytona does until
	// it applies the new one (applyNetwork catches up). wrongNetwork takes
	// one and reports its revision applied with the rules held before.
	refuseNetwork, staleNetwork, wrongNetwork bool
	// networkPut, if set, is sent to, without blocking, once a policy
	// write is taken.
	networkPut chan struct{}
	// failLabels, if set, refuses each label write it reports.
	failLabels func(id string, labels map[string]string) bool
	// failDelete, if set, refuses the delete of each sandbox it reports.
	failDelete func(id string) bool
}

type fakeRequest struct{ host, path, auth string }

type fakeSandbox struct {
	// idempotency is the key it was created with.
	idempotency string
	id, name    string
	status      string
	labels      map[string]string
	root        string
	cores       float64
	memoryMiB   uint64
	created     time.Time
	// started is when it last started, zero if it never has.
	started    time.Time
	deleted    time.Time
	listedFrom time.Time
	// lastListed is the sandbox as the listing shows it while it lags a
	// delete.
	lastListed string
	forkedFrom string
	// desired and applied are the policy's rules, rev its revision. lag,
	// if set, is the revision reported applied while a newer one waits.
	desired, applied *networkRules
	rev, lag         int64
	// failed, if set, is the error Daytona reports applying the policy.
	failed  string
	pending bool
	// waiting is a policy set while the sandbox was stopped, not applied
	// until it starts.
	waiting bool
	// booting is how many more reads answer the policy pending while the
	// sandbox boots (bootingFence).
	booting int
	// stale is how many more reads by ID answer a running sandbox
	// assigned, as Daytona's did right after a start.
	stale int
	// staleNext is stale once a read answers the sandbox running
	// (staleStarts).
	staleNext int
	// systemd is the sandbox's systemdProcess while it runs.
	systemd *fakeProc
	// deaf is set while the sandbox's toolbox hangs every call.
	deaf bool
	// deafResumed is set where a resume made it deaf (deafResumes).
	deafResumed bool
	lifecycle   lifecycle
}

type fakeImage struct{ id, name, ref string }

// fakeToken is a toolbox token (toolbox), or a signed preview URL's (port).
type fakeToken struct {
	sandbox string
	secret  string
	toolbox bool
	port    uint32
	expires time.Time
}

// fakeProc is a process the fake runs: its output's frames, its stdin, and
// its end.
type fakeProc struct {
	id, sandbox string
	// seq orders the records as made; name, tag and keep are as started
	// (startRequest).
	seq             int
	name, tag, keep string
	mu              sync.Mutex
	// evicted is how many of its first frames retention evicted, and
	// evictNext how many more a read of a page evicts once it is served,
	// as a process writing fast while its output is read.
	evicted, evictNext int
	// refused counts the reads of its output refused as evicted.
	refused int
	cond    *sync.Cond
	frames  []fakeFrame
	done    bool
	code    int
	reason  string
	stdin   *io.PipeWriter
	cancel  context.CancelFunc
	// broken is set once breakStreams has cut a stream of it.
	broken bool
}

// end ends a process the fake plays rather than runs (systemd's), with
// said as its last output.
func (p *fakeProc) end(reason string, code int, said string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	// Frames of at most 64 KiB, as Daytona's, cut after a line, so a
	// page of text keeps every character whole, as Daytona's does.
	for b := []byte(said); len(b) > 0; {
		n := len(b)
		if n > 64<<10 {
			n = bytes.LastIndexByte(b[:64<<10], '\n') + 1
		}
		if n == 0 {
			n = 64 << 10
		}
		p.frames = append(p.frames, fakeFrame{"stderr", b[:n]})
		b = b[n:]
	}
	p.reason, p.code, p.done = reason, code, true
	p.cond.Broadcast()
}

// kill ends the process: its command's context, and its stdin pipe, which
// frees the goroutine of runWithStdin that drains it. The cancel ends the
// command; its stdin copy is not waited for.
func (p *fakeProc) kill() {
	p.cancel()
	_ = p.stdin.CloseWithError(errors.New("killed"))
}

type fakeFrame struct {
	channel string
	data    []byte
}

// fakeDefaultImage is what Daytona runs when a create names no image.
const fakeDefaultImage = "daytona-base"

// imageMarker is a file in a fresh sandbox's root naming the image it was
// made from, which a fork carries.
const imageMarker = ".daytona-image"

// fakeNoSystemd are the images the fake has no systemd in and no apt-get
// to install it with.
var fakeNoSystemd = []string{"alpine"}

func newFakeAPI(t *testing.T, dir string) *fakeAPI {
	t.Helper()
	f := &fakeAPI{dir: dir, procs: map[string]*fakeProc{}, pageSize: 200, closing: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandboxes", f.createSandbox)
	mux.HandleFunc("GET /sandboxes/search", f.searchSandboxes)
	mux.HandleFunc("GET /sandboxes", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusGone, "GONE", "GET /sandboxes is not served on this deployment; use GET /sandboxes/search")
	})
	mux.HandleFunc("GET /sandboxes/{id}", f.getSandbox)
	mux.HandleFunc("DELETE /sandboxes/{id}", f.deleteSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/start", f.startSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/stop", f.stopSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/pause", f.pauseSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/resume", f.resumeSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/restart", f.restartSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/fork", f.forkSandbox)
	mux.HandleFunc("PUT /sandboxes/{id}/labels", f.setLabels)
	mux.HandleFunc("PATCH /sandboxes/{id}/lifecycle-policy", f.setLifecycle)
	mux.HandleFunc("GET /sandboxes/{id}/network-policy", f.getNetwork)
	mux.HandleFunc("PUT /sandboxes/{id}/network-policy", f.putNetwork)
	mux.HandleFunc("POST /sandboxes/{id}/access-token", f.mintToken)
	mux.HandleFunc("POST /sandboxes/{id}/ports/{port}/signed-preview-urls", f.signedPreviewURL)
	mux.HandleFunc("POST /images", f.createImage)
	mux.HandleFunc("GET /images/{id}", f.getImage)
	mux.HandleFunc("POST /toolbox/{id}/processes", f.startProcess)
	mux.HandleFunc("GET /toolbox/{id}/processes", f.listProcesses)
	mux.HandleFunc("GET /toolbox/{id}/processes/{pid}", f.getProcess)
	mux.HandleFunc("DELETE /toolbox/{id}/processes/{pid}", f.deleteProcess)
	mux.HandleFunc("GET /toolbox/{id}/processes/{pid}/logs", f.processLogs)
	mux.HandleFunc("POST /toolbox/{id}/processes/{pid}/stdin", f.processStdin)
	mux.HandleFunc("POST /toolbox/{id}/processes/{pid}/signals", f.processSignal)
	mux.HandleFunc("GET /toolbox/{id}/processes/{pid}/wait", f.processWait)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{host: r.Host, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		onRequest, deafStatus := f.onRequest, f.deafStatus
		f.mu.Unlock()
		if onRequest != nil {
			onRequest(r)
		}
		if !f.authorized(r) {
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid authentication")
			return
		}
		if f.deafToolbox(r) {
			if deafStatus != 0 {
				fail(w, deafStatus, "", "the gateway got no answer")
				return
			}
			// The call hangs until its client gives it up, or the fake
			// closes.
			select {
			case <-r.Context().Done():
			case <-f.closing:
			}
			return
		}
		if action := path.Base(r.URL.Path); f.hangPower && (action == "start" || action == "resume") {
			mux.ServeHTTP(httptest.NewRecorder(), r)
			select {
			case <-r.Context().Done():
			case <-f.closing:
			}
			return
		}
		if failed, done := f.powerFails(r); failed {
			if done {
				mux.ServeHTTP(httptest.NewRecorder(), r)
			}
			fail(w, http.StatusBadGateway, "", "the gateway failed")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	f.gateway = httptest.NewTLSServer(http.HandlerFunc(f.serveGateway))
	t.Cleanup(func() {
		close(f.closing)
		f.mu.Lock()
		for _, p := range f.procs {
			p.kill()
		}
		f.mu.Unlock()
		f.gateway.Close()
		f.srv.Close()
	})
	return f
}

// fakeKey is the key the fake's control plane takes.
const fakeKey = "dtn_fake"

// authorized checks a request's bearer: the key on the control plane, and
// a toolbox token of the sandbox on its toolbox, never the key.
func (f *fakeAPI) authorized(r *http.Request) bool {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	rest, isToolbox := strings.CutPrefix(r.URL.Path, "/toolbox/")
	if !isToolbox {
		return bearer == fakeKey
	}
	id, _, _ := strings.Cut(rest, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.tokens, func(t *fakeToken) bool {
		return t.toolbox && t.sandbox == id && t.secret == bearer && time.Now().Before(t.expires)
	})
}

// powerFails reports whether r is one of the power calls failPower fails, and
// whether it is carried out all the same.
func (f *fakeAPI) powerFails(r *http.Request) (failed, done bool) {
	action := path.Base(r.URL.Path)
	if r.Method != http.MethodPost || !slices.Contains([]string{"stop", "start", "pause", "resume"}, action) {
		return false, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPower <= 0 {
		return false, false
	}
	f.failPower--
	return true, f.failPower%2 == 1
}

// deafToolbox reports whether r is a call to a deaf sandbox's toolbox.
func (f *fakeAPI) deafToolbox(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/toolbox/")
	if !ok {
		return false
	}
	id, _, _ := strings.Cut(rest, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id {
			if f.deafAtExec > 0 && r.Method == http.MethodPost && strings.HasSuffix(rest, "/processes") {
				f.deafAtExec--
				s.deaf = s.deaf || f.deafAtExec == 0
			}
			return s.deaf
		}
	}
	return false
}

// driver is a daytona driver of pool whose fresh VMs run base, calling the
// fake.
func (f *fakeAPI) driver(t *testing.T, pool, base string) *Driver {
	t.Helper()
	config := json.RawMessage(`{"region":"us-east","baseUrl":"` + f.srv.URL + `"}`)
	d, err := New(machine.Config{Pool: pool, Base: base, DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 10 * time.Millisecond
	return d
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // the fake's own answers, which encode
	}
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]string{"code": code, "message": msg, "source": "FAKE"})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *fakeSandbox) view() map[string]any {
	v := map[string]any{
		"id": s.id, "name": s.name, "status": s.status, "class": "linux", "labels": s.labels,
		"persistent": true, "cores_max": s.cores, "cpu": s.cores, "memory_mib": s.memoryMiB,
		"memory_max_mib": s.memoryMiB, "created_at": s.created, "toolbox_proxy_url": "",
		"lifecycle_policy": map[string]any{"timeout_seconds": s.lifecycle.TimeoutSeconds, "on_timeout": s.lifecycle.OnTimeout},
	}
	if s.forkedFrom != "" {
		v["forked_from"] = s.forkedFrom
	}
	if !s.started.IsZero() {
		v["started_at"] = s.started
	}
	return v
}

// withToolbox is a sandbox's view with its toolbox URL, the fake's own.
func (f *fakeAPI) withToolbox(s *fakeSandbox) map[string]any {
	v := s.view()
	v["toolbox_proxy_url"] = f.srv.URL + "/toolbox"
	if f.toolboxURL != "" {
		v["toolbox_proxy_url"] = f.toolboxURL
	}
	return v
}

// sandbox is the sandbox of r's id, or nil after answering 404. A deleted
// one stays readable, as Daytona's did. The caller holds mu.
func (f *fakeAPI) sandbox(w http.ResponseWriter, r *http.Request) *fakeSandbox {
	for _, s := range f.sandboxes {
		if s.id == r.PathValue("id") {
			return s
		}
	}
	fail(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
	return nil
}

// newRoot makes a sandbox's directory.
func (f *fakeAPI) newRoot() (string, error) {
	f.seq++
	root := filepath.Join(f.dir, fmt.Sprintf("sb%d", f.seq))
	return root, os.MkdirAll(root, 0o755)
}

func (f *fakeAPI) createSandbox(w http.ResponseWriter, r *http.Request) {
	var req createSandbox
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	switch {
	case !req.Persistent:
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake makes persistent sandboxes alone")
		return
	case req.Lifecycle.TimeoutSeconds > runLimit:
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "timeout_seconds exceeds the organization's plan maximum (86400)")
		return
	case req.IdempotencyKey == "":
		fail(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", "creates in this region require an idempotency key")
		return
	case req.Region == "":
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake wants a region")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// A create replayed by its key answers the sandbox it made.
	for _, s := range f.sandboxes {
		if s.idempotency == req.IdempotencyKey {
			reply(w, http.StatusAccepted, map[string]any{"id": s.id, "status": s.status, "toolbox_proxy_url": f.srv.URL + "/toolbox", "access_token": nil})
			return
		}
	}
	image := fakeDefaultImage
	if req.Image != "" {
		i := slices.IndexFunc(f.images, func(img *fakeImage) bool { return img.id == req.Image || img.name == req.Image })
		if i < 0 {
			fail(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "image not found")
			return
		}
		image = f.images[i].ref
	}
	root, err := f.newRoot()
	if err == nil {
		err = os.WriteFile(filepath.Join(root, imageMarker), []byte(image), 0o644) //nolint:gosec // G306: the fake's own marker
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", err.Error())
		return
	}
	now := f.createdAt()
	s := &fakeSandbox{
		id: "sbx_" + randomHex(8), name: req.Name, status: statusRunning, labels: req.Labels, root: root,
		cores: req.CoresMax, memoryMiB: req.MemoryMaxMiB, created: now, listedFrom: now.Add(f.lag),
		lifecycle: req.Lifecycle, deaf: f.takeDeaf(),
		staleNext: f.staleStarts, idempotency: req.IdempotencyKey,
	}
	if s.cores == 0 {
		s.cores = 1
	}
	if s.memoryMiB == 0 {
		s.memoryMiB = 1024
	}
	if req.Network != nil {
		rules := *req.Network
		s.desired, s.applied, s.rev, s.pending = &rules, &rules, 1, f.pendingFence
		s.booting = f.bootingFence
	}
	if s.labels == nil {
		s.labels = map[string]string{}
	}
	f.sandboxes = append(f.sandboxes, s)
	if f.dropCreate.CompareAndSwap(true, false) {
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	t := &fakeToken{sandbox: s.id, secret: "tbx_" + randomHex(16), toolbox: true, expires: now.Add(time.Hour)}
	f.tokens = append(f.tokens, t)
	reply(w, http.StatusAccepted, map[string]any{
		"id": s.id, "name": s.name, "status": "pending", "toolbox_proxy_url": f.srv.URL + "/toolbox",
		"access_token": t.secret, "access_token_expires_at": t.expires, "wait_cap_seconds": 0,
	})
}

func (f *fakeAPI) getSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRead != "" && r.PathValue("id") == f.failRead {
		fail(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", "the read failed")
		return
	}
	if s := f.sandbox(w, r); s != nil {
		v := f.withToolbox(s)
		switch {
		case s.status != statusRunning:
		case s.stale > 0:
			s.stale--
			v["status"] = "assigned"
		case s.staleNext > 0:
			s.stale, s.staleNext = s.staleNext, 0
		}
		reply(w, http.StatusOK, v)
	}
}

// searchSandboxes lists by labels, oldest first, as the listing lags.
func (f *fakeAPI) searchSandboxes(w http.ResponseWriter, r *http.Request) {
	var want map[string]string
	if q := r.URL.Query().Get("labels"); q != "" {
		if err := json.Unmarshal([]byte(q), &want); err != nil {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "labels is not an object")
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	var match []map[string]any
	for _, s := range f.sandboxes {
		if f.hideFromSearch != nil && f.hideFromSearch(s.id) {
			continue
		}
		if now.Before(s.listedFrom) {
			continue
		}
		v := f.withToolbox(s)
		if !s.deleted.IsZero() {
			if now.After(s.deleted.Add(f.lag)) && !f.relist {
				continue
			}
			v["status"] = s.lastListed
		}
		ok := strings.HasPrefix(s.name, r.URL.Query().Get("name_prefix"))
		for k, val := range want {
			ok = ok && s.labels[k] == val
		}
		if ok {
			match = append(match, v)
		}
	}
	if f.emptyFirstPage.Load() && r.URL.Query().Get("cursor") == "" {
		reply(w, http.StatusOK, map[string]any{"sandboxes": []any{}, "next_cursor": "0"})
		return
	}
	// A page is the smaller of the request's limit and the fake's page
	// size. The cursor counts the sandboxes before it, the cautious model of
	// Daytona's opaque one: a sandbox that leaves the listing between pages
	// moves the next page past one still listed.
	size := f.pageSize
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 {
		size = min(size, l)
	}
	from := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "bad cursor")
			return
		}
		// A sandbox may leave the listing between pages: a cursor past
		// its end is an empty last page, as Daytona's opaque one would be.
		from = min(n, len(match))
	}
	to := min(from+size, len(match))
	page := map[string]any{"sandboxes": match[from:to], "total": len(match), "total_relation": "eq", "next_cursor": nil}
	if to < len(match) {
		page["next_cursor"] = strconv.Itoa(to)
	}
	if page["sandboxes"] == nil {
		page["sandboxes"] = []any{}
	}
	reply(w, http.StatusOK, page)
}

// halt ends a sandbox's processes, and with them its systemd. The caller
// holds mu.
func (f *fakeAPI) halt(s *fakeSandbox) {
	for _, p := range f.procs {
		if p.sandbox == s.id {
			p.kill()
		}
	}
	s.systemd = nil
}

func (f *fakeAPI) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	if f.failDelete != nil && f.failDelete(r.PathValue("id")) {
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if s.status != statusDeleted {
		f.halt(s)
		s.lastListed, s.status, s.deleted = s.status, statusDeleted, time.Now()
		_ = os.RemoveAll(s.root)
	}
	reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": statusDeleting})
}

func (f *fakeAPI) startSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
	case s.status == statusRunning:
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": s.status})
	case s.status != statusStopped:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is "+s.status)
	default:
		s.status, s.started = statusRunning, time.Now()
		s.applied, s.waiting = s.desired, false
		s.deaf = f.takeDeaf()
		s.staleNext = f.staleStarts
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": "assigned"})
	}
}

// takeDeaf reports whether a start is one of deafStarts, and counts it.
// The caller holds mu.
func (f *fakeAPI) takeDeaf() bool {
	if f.deafStarts <= 0 {
		return false
	}
	f.deafStarts--
	return true
}

// restartSandbox restarts a running sandbox: its processes end, and its
// toolbox answers.
func (f *fakeAPI) restartSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
	case s.status != statusRunning:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is "+s.status)
	default:
		f.restarts++
		f.halt(s)
		s.deaf = false
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": "assigned"})
	}
}

func (f *fakeAPI) stopSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
	case f.refuseStop:
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
	case s.status != statusRunning && s.status != statusPaused:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is "+s.status)
	default:
		f.halt(s)
		s.status = statusStopped
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": statusStopping})
	}
}

// pauseSandbox pauses a running sandbox. Its guest keeps running: the
// fake's pause is its status alone.
func (f *fakeAPI) pauseSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
	case s.status != statusRunning:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is not running")
	default:
		s.status = statusPaused
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": statusPausing})
	}
}

func (f *fakeAPI) resumeSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
	case s.status != statusPaused:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is not paused")
	default:
		s.status = statusRunning
		if f.deafResumes > 0 {
			f.deafResumes--
			s.deaf, s.deafResumed = true, true
		} else if s.deafResumed {
			s.deaf, s.deafResumed = false, false
		}
		s.staleNext = f.staleStarts
		reply(w, http.StatusAccepted, map[string]string{"id": s.id, "status": "assigned"})
	}
}

// forkSandbox copies a stopped sandbox's disk into one left stopped, with
// its size and policy and none of its labels, as Daytona's fork did.
func (f *fakeAPI) forkSandbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Memory *bool  `json:"memory"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.sandbox(w, r)
	switch {
	case src == nil:
		return
	case src.status != statusStopped && src.status != statusRunning:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is "+src.status)
		return
	}
	root, err := f.newRoot()
	if err == nil {
		err = os.CopyFS(root, os.DirFS(src.root))
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", err.Error())
		return
	}
	now := f.createdAt()
	s := &fakeSandbox{
		id: "sbx_" + randomHex(8), name: req.Name, status: statusStopped, labels: map[string]string{}, root: root,
		cores: src.cores, memoryMiB: src.memoryMiB, created: now, listedFrom: now.Add(f.lag), forkedFrom: src.id,
		desired: src.desired, applied: src.applied, rev: src.rev, lifecycle: src.lifecycle,
	}
	f.sandboxes = append(f.sandboxes, s)
	if f.dropFork.CompareAndSwap(true, false) {
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	reply(w, http.StatusAccepted, map[string]string{"id": s.id, "forked_from": src.id, "status": "pending", "toolbox_proxy_url": f.srv.URL + "/toolbox"})
}

func (f *fakeAPI) setLabels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Labels map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if f.holdLabels != nil {
		f.holdLabels(r.PathValue("id"))
	}
	if f.failLabels != nil && f.failLabels(r.PathValue("id"), req.Labels) {
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sandbox(w, r); s != nil {
		s.labels = req.Labels
		reply(w, http.StatusOK, map[string]any{"id": s.id, "labels": s.labels})
	}
}

func (f *fakeAPI) setLifecycle(w http.ResponseWriter, r *http.Request) {
	var req lifecycle
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if f.renewStep != nil && f.renewStep(r.PathValue("id")) {
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	if req.TimeoutSeconds > runLimit {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "timeout_seconds exceeds the organization's plan maximum (86400)")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuseRenew {
		fail(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "the fake refuses lifecycle changes")
		return
	}
	if s := f.sandbox(w, r); s != nil {
		s.lifecycle = req
		reply(w, http.StatusOK, map[string]any{"id": s.id, "lifecycle_policy": req})
	}
}

func (s *fakeSandbox) policy() map[string]any {
	status := "applied"
	if s.pending {
		status = "pending"
		s.pending = false
	}
	v := map[string]any{"desired": s.desired, "desired_revision": s.rev, "status": nil}
	if s.failed != "" {
		v["status"], v["error"] = "error", s.failed
		return v
	}
	if s.waiting {
		v["status"], v["error"] = "pending", "waiting for running state (current status "+s.status+")"
		return v
	}
	if s.booting > 0 {
		s.booting--
		v["status"], v["error"] = "pending", "waiting for running state (current status booting)"
		return v
	}
	if s.rev > 0 {
		v["status"] = status
		if status == "applied" {
			v["applied"], v["applied_revision"] = s.applied, s.rev
			if s.lag > 0 {
				v["applied_revision"] = s.lag
			}
		}
	}
	return v
}

// applyNetwork applies a sandbox's waiting revision, as Daytona catches up.
func (f *fakeAPI) applyNetwork(s *fakeSandbox) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s.applied, s.lag = s.desired, 0
}

func (f *fakeAPI) getNetwork(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sandbox(w, r); s != nil {
		w.Header().Set("Etag", fmt.Sprintf(`"np-%d"`, s.rev))
		reply(w, http.StatusOK, s.policy())
	}
}

// putNetwork replaces a sandbox's policy, refusing one without the ETag
// of the policy it replaces, as Daytona did.
func (f *fakeAPI) putNetwork(w http.ResponseWriter, r *http.Request) {
	var req networkRules
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		return
	case r.Header.Get("If-Match") == "":
		fail(w, http.StatusPreconditionRequired, "IF_MATCH_REQUIRED", "if_match_required")
		return
	case r.Header.Get("If-Match") != fmt.Sprintf(`"np-%d"`, s.rev):
		fail(w, http.StatusPreconditionFailed, "STALE_NETWORK_POLICY_REVISION", "stale revision")
		return
	case len(req.AllowDomains) > 0 && !req.BlockAll:
		fail(w, http.StatusBadRequest, "NETWORK_POLICY_DOMAINS_REQUIRE_BLOCK_ALL", "domains require block_all")
		return
	case f.refuseNetwork:
		fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
		return
	}
	s.rev++
	s.failed = ""
	if req.BlockAll || len(req.AllowDomains) > 0 || len(req.AllowCIDRs) > 0 {
		rules := req
		s.desired = &rules
	} else {
		s.desired = nil
	}
	// Daytona applies a policy to a running sandbox alone; a stopped one's
	// waits for its start.
	s.waiting = s.status != statusRunning
	switch {
	case s.waiting || f.wrongNetwork:
	case f.staleNetwork:
		if s.lag == 0 {
			s.lag = s.rev - 1
		}
	default:
		s.applied, s.lag = s.desired, 0
	}
	s.pending = f.pendingFence
	if f.networkPut != nil {
		select {
		case f.networkPut <- struct{}{}:
		default:
		}
	}
	w.Header().Set("Etag", fmt.Sprintf(`"np-%d"`, s.rev))
	reply(w, http.StatusOK, s.policy())
}

// mintToken mints a sandbox access token for the toolbox.
func (f *fakeAPI) mintToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Operations []string `json:"operations"`
		TTL        int      `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if req.TTL == 0 {
		req.TTL = 3600
	}
	if req.TTL > 86400 {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "ttl_seconds above the cap")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		return
	case !live(sandbox{Status: s.status}):
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is in a terminal status")
		return
	}
	t := &fakeToken{sandbox: s.id, secret: "tok_" + randomHex(16), toolbox: slices.Contains(req.Operations, "toolbox"), expires: time.Now().Add(time.Duration(req.TTL) * time.Second).Truncate(time.Second)}
	f.tokens = append(f.tokens, t)
	reply(w, http.StatusCreated, map[string]any{"access_token": t.secret, "expires_at": t.expires, "token_type": "Bearer", "operations": req.Operations})
}

// fakeDomain is the preview URLs' domain: httptest's certificate covers
// every name under it, and gatewayClient dials the gateway for each.
const fakeDomain = "example.com"

// signedPreviewURL makes a signed preview URL of a sandbox's port, its
// token in the hostname, lasting what is asked, 60 s by default and 7 days
// at most.
func (f *fakeAPI) signedPreviewURL(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.ParseUint(r.PathValue("port"), 10, 32)
	if err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "bad port")
		return
	}
	req := struct {
		Expires int `json:"expires_in_seconds"`
	}{Expires: 60}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if req.Expires < 1 || req.Expires > 604800 {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "expires_in_seconds out of range")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		return
	case !live(sandbox{Status: s.status}):
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is in a terminal status")
		return
	}
	t := &fakeToken{sandbox: s.id, secret: "sgn" + randomHex(16), port: uint32(port), expires: time.Now().Add(time.Duration(req.Expires) * time.Second).Truncate(time.Second)}
	f.tokens = append(f.tokens, t)
	_, gwPort, _ := net.SplitHostPort(f.gateway.Listener.Addr().String())
	reply(w, http.StatusCreated, map[string]any{
		"url":   fmt.Sprintf("https://%d-%s.%s:%s/", port, t.secret, fakeDomain, gwPort),
		"token": t.secret, "expires_at": t.expires,
	})
}

// serveGateway is Daytona's preview proxy, as it answered on Dec 10, 2026: a
// request whose hostname holds no honored token for the port is refused
// (404), and one with the token removed fails (502), both before the sandbox
// sees it; one with a token is a 409 for a sandbox stopped, which it does not
// wake, a 404 for one deleted, and for one running a 502, since no guest
// service runs behind the fake.
func (f *fakeAPI) serveGateway(w http.ResponseWriter, r *http.Request) {
	label, _, _ := strings.Cut(r.Host, ".")
	port, secret, _ := strings.Cut(label, "-")
	if secret == "" {
		http.Error(w, "upstream failed: no such host", http.StatusBadGateway)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.IndexFunc(f.tokens, func(t *fakeToken) bool {
		return t.port != 0 && strconv.FormatUint(uint64(t.port), 10) == port && t.secret == secret && time.Now().Before(t.expires)
	})
	if i < 0 {
		http.Error(w, "no such preview", http.StatusNotFound)
		return
	}
	for _, s := range f.sandboxes {
		switch {
		case s.id != f.tokens[i].sandbox:
		case s.status == statusDeleted:
			http.Error(w, "no such sandbox", http.StatusNotFound)
			return
		case s.status != statusRunning:
			http.Error(w, "the sandbox is "+s.status, http.StatusConflict)
			return
		}
	}
	http.Error(w, "nothing serves the port", http.StatusBadGateway)
}

// honoredTokens are the service tokens of a sandbox that still reach it:
// unexpired, of a sandbox live and running, since one stopped serves
// nothing and a request does not wake it.
func (f *fakeAPI) honoredTokens(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.sandboxes {
		if s.id != id || s.status != statusRunning {
			continue
		}
		for _, t := range f.tokens {
			if t.sandbox == id && t.port != 0 && time.Now().Before(t.expires) {
				out = append(out, t.secret)
			}
		}
	}
	return out
}

func (f *fakeAPI) gatewayClient() *http.Client {
	tr := f.gateway.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.gateway.Listener.Addr().String())
	}
	return &http.Client{Transport: tr}
}

func (f *fakeAPI) createImage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Source struct {
			Type string `json:"type"`
			Ref  string `json:"ref"`
		} `json:"source"`
		Region string `json:"region_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if req.Region != "" {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "region_id '"+req.Region+"' is too broad for an image; name a narrower region")
		return
	}
	if req.Source.Type != "registry" || req.Source.Ref == "" {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake pulls registry images alone")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, img := range f.images {
		if img.name == req.Name {
			if img.ref != req.Source.Ref {
				fail(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "the image name is taken")
				return
			}
			reply(w, http.StatusAccepted, map[string]string{"id": img.id, "status": "ready"})
			return
		}
	}
	img := &fakeImage{id: "img_" + randomHex(8), name: req.Name, ref: req.Source.Ref}
	f.images = append(f.images, img)
	reply(w, http.StatusAccepted, map[string]string{"id": img.id, "status": "pending"})
}

func (f *fakeAPI) getImage(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, img := range f.images {
		if img.id == r.PathValue("id") {
			reply(w, http.StatusOK, map[string]string{"id": img.id, "name": img.name, "status": "ready"})
			return
		}
	}
	fail(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "image not found")
}

// startProcess runs a process in a running sandbox. A named one is the
// sandbox's one live process of the name: the fake knows systemdProcess
// alone, which it plays (startSystemd).
func (f *fakeAPI) startProcess(w http.ResponseWriter, r *http.Request) {
	var req startRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusUnprocessableEntity, "UNPROCESSABLE_ENTITY", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		return
	case s.status != statusRunning:
		fail(w, http.StatusConflict, "CONFLICT", "the sandbox is "+s.status)
		return
	case len(req.Argv) == 0:
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "no argv")
		return
	}
	if req.Name != "" {
		if req.Name != systemdProcess || len(req.Argv) != 3 || req.Argv[2] != systemdScript {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake runs no named process but systemd")
			return
		}
		// The report finds systemd by its tag, and reads its output, once
		// it has exited.
		if req.Tag != systemdTag || req.KeepLogs != "until_cleanup" {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake's systemd is tagged and keeps its logs")
			return
		}
		if s.systemd != nil {
			fail(w, http.StatusConflict, "NAME_CONFLICT", `a live process named "`+req.Name+`" already exists`)
			return
		}
		p := f.startSystemd(s, req)
		reply(w, http.StatusCreated, map[string]any{"id": p.id, "state": "running"})
		return
	}
	f.seq++
	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	p := &fakeProc{id: fmt.Sprintf("p_%d", f.seq), seq: f.seq, sandbox: s.id, stdin: stdinW, cancel: cancel, tag: req.Tag, keep: req.KeepLogs}
	p.cond = sync.NewCond(&p.mu)
	if req.Stdin != "open" {
		_ = stdinW.Close()
	}
	f.procs[p.id] = p
	sb := *s
	go func() {
		defer cancel()
		code, err := f.run(ctx, &sb, req, stdinR, p.writer("stdout"), p.writer("stderr"))
		_ = stdinR.Close()
		p.mu.Lock()
		switch {
		case ctx.Err() != nil:
			p.reason, p.code = "signaled", -1
		case err != nil:
			p.frames = append(p.frames, fakeFrame{"stderr", []byte("fake daytona: " + err.Error())})
			p.reason, p.code = "exited", 127
		default:
			p.reason, p.code = "exited", code
		}
		p.done = true
		p.cond.Broadcast()
		p.mu.Unlock()
	}()
	reply(w, http.StatusCreated, map[string]any{"id": p.id, "state": "running", "stdin": req.Stdin})
}

// fakeSystemdSays is what the fake's systemd writes once it starts.
const fakeSystemdSays = "fake systemd: running in system mode\n"

// startSystemd plays systemdScript's process in s: a record named and
// tagged as asked, which writes fakeSystemdSays and runs until a halt, a
// haltScript, or exitSystemd ends it. The caller holds mu.
func (f *fakeAPI) startSystemd(s *fakeSandbox, req startRequest) *fakeProc {
	f.seq++
	_, stdin := io.Pipe()
	p := &fakeProc{id: fmt.Sprintf("p_%d", f.seq), seq: f.seq, sandbox: s.id, stdin: stdin, name: req.Name, tag: req.Tag, keep: req.KeepLogs}
	p.cond = sync.NewCond(&p.mu)
	p.frames = []fakeFrame{{"stdout", []byte(fakeSystemdSays)}}
	p.cancel = func() { p.end("signaled", -1, "") }
	f.procs[p.id] = p
	s.systemd = p
	return p
}

// exitSystemd ends the systemd of the sandbox of id as one that exited
// with code, having said said, as systemd that dies does.
func (f *fakeAPI) exitSystemd(id string, code int, said string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id && s.systemd != nil {
			s.systemd.end("exited", code, said)
			s.systemd = nil
		}
	}
}

// untagSystemd makes the sandbox of id's systemd a process as an earlier
// driver launched it, named and untagged, keeping no output.
func (f *fakeAPI) untagSystemd(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id && s.systemd != nil {
			s.systemd.mu.Lock()
			s.systemd.tag, s.systemd.keep = "", "none"
			s.systemd.mu.Unlock()
		}
	}
}

// fakeLogPage is how many frames a JSON page of a process's output holds,
// whatever the limit asked: few, so a read pages.
const fakeLogPage = 3

// record is p as the toolbox reports it (ProcessDto), its name kept once
// it exits, as Daytona's is (seen 2026-12-11). The caller holds p.mu.
func (p *fakeProc) record() map[string]any {
	rec := map[string]any{"id": p.id, "state": "running", "keepLogs": cmp.Or(p.keep, "on_exit_ttl"), "truncatedHead": p.evicted > 0}
	if p.evicted > 0 {
		rec["firstAvailableCursor"] = strconv.Itoa(p.evicted)
	}
	if p.done {
		rec["state"], rec["reason"] = "terminal", p.reason
		if p.reason == "exited" {
			rec["exitCode"] = p.code
		} else {
			rec["signal"] = "SIGKILL"
		}
	}
	if p.name != "" {
		rec["name"] = p.name
	}
	if p.tag != "" {
		rec["tag"] = p.tag
	}
	return rec
}

// listProcesses lists a sandbox's process records, of a tag, of a name,
// in a state, in the order made (ProcessListResponse). A name lists every
// record that had it, exited ones too, as Daytona's did (2026-12-11).
func (f *fakeAPI) listProcesses(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	want := q.Get("state")
	if want != "" && want != "all" && want != "running" && want != "terminal" {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "invalid state "+want)
		return
	}
	f.mu.Lock()
	var ps []*fakeProc
	for _, p := range f.procs {
		if p.sandbox == r.PathValue("id") && (q.Get("tag") == "" || p.tag == q.Get("tag")) {
			ps = append(ps, p)
		}
	}
	f.mu.Unlock()
	slices.SortFunc(ps, func(a, b *fakeProc) int { return a.seq - b.seq })
	items := []map[string]any{}
	for _, p := range ps {
		p.mu.Lock()
		rec := p.record()
		p.mu.Unlock()
		if (want == "" || want == "all" || want == rec["state"]) && (q.Get("name") == "" || rec["name"] == q.Get("name")) {
			items = append(items, rec)
		}
	}
	reply(w, http.StatusOK, map[string]any{"items": items})
}

// getProcess answers a process's record.
func (f *fakeAPI) getProcess(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	rec := p.record()
	p.mu.Unlock()
	reply(w, http.StatusOK, rec)
}

// deleteProcess deletes an exited process's record and its output.
func (f *fakeAPI) deleteProcess(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	done := p.done
	p.mu.Unlock()
	if !done {
		fail(w, http.StatusBadRequest, "UNSUPPORTED_OPERATION", "the process is running")
		return
	}
	f.mu.Lock()
	delete(f.procs, p.id)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// processLogPage answers a JSON page of a process's output, as text, from
// after cursor, each frame's cursor its index. The output of a process
// that kept none (keepLogs none) is gone once it exits, and a read from
// before what retention kept is refused, as Daytona's is.
func (f *fakeAPI) processLogPage(w http.ResponseWriter, r *http.Request, p *fakeProc) {
	q := r.URL.Query()
	if q.Get("encoding") != "text" {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake pages text alone")
		return
	}
	if n, err := strconv.Atoi(q.Get("limit")); q.Has("limit") && (err != nil || n < 1 || n > 5000) {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "limit is 1 to 5000")
		return
	}
	next := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil {
			fail(w, http.StatusBadRequest, "INVALID_CURSOR", "bad cursor")
			return
		}
		next = n + 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done && p.keep == "none" && len(p.frames) > 0 || next < p.evicted {
		p.refused++
		fail(w, http.StatusConflict, "CURSOR_EXPIRED", "the requested position was evicted by log retention")
		return
	}
	frames := []map[string]any{}
	cursor := q.Get("cursor")
	for ; next < len(p.frames) && len(frames) < fakeLogPage; next++ {
		cursor = strconv.Itoa(next)
		frames = append(frames, map[string]any{"channel": p.frames[next].channel, "cursor": cursor, "data": string(p.frames[next].data), "timestamp": 0})
	}
	reply(w, http.StatusOK, map[string]any{"eof": p.done && next >= len(p.frames), "frames": frames, "nextCursor": cursor, "truncatedHead": p.evicted > 0})
	p.evicted, p.evictNext = max(p.evicted, p.evictNext), 0
}

type procWriter struct {
	p       *fakeProc
	channel string
}

func (p *fakeProc) writer(channel string) io.Writer { return procWriter{p, channel} }

func (w procWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	w.p.frames = append(w.p.frames, fakeFrame{w.channel, bytes.Clone(b)})
	w.p.cond.Broadcast()
	return len(b), nil
}

// proc is the process of r's pid, or nil after answering 404.
func (f *fakeAPI) proc(w http.ResponseWriter, r *http.Request) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.procs[r.PathValue("pid")]
	if p == nil || p.sandbox != r.PathValue("id") {
		fail(w, http.StatusNotFound, "PROCESS_NOT_FOUND", "no such process")
		return nil
	}
	return p
}

// processLogs follows a process's output as server-sent events, from
// after Last-Event-ID, each frame's id its index.
func (f *fakeAPI) processLogs(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	if r.URL.Query().Get("follow") != "true" {
		f.processLogPage(w, r, p)
		return
	}
	if r.URL.Query().Get("encoding") != "base64" {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake follows base64 alone")
		return
	}
	next := 0
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		n, err := strconv.Atoi(id)
		if err != nil {
			fail(w, http.StatusBadRequest, "INVALID_CURSOR", "bad cursor")
			return
		}
		next = n + 1
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	stop := context.AfterFunc(r.Context(), func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
	defer stop()
	send := func(name string, id int, data any) {
		raw, _ := json.Marshal(data) //nolint:errchkjson // the fake's own events, which encode
		fmt.Fprintf(w, "event: %s\nid: %d\ndata: %s\n\n", name, id, raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	f.mu.Lock()
	cut := f.breakStreams && !p.broken
	p.broken = p.broken || cut
	f.mu.Unlock()
	warn := func(id int) {
		send("warning", id, map[string]any{"message": "position evicted by log retention; resuming from firstAvailableCursor", "firstAvailableCursor": strconv.Itoa(id)})
	}
	if f.evictedHead.Load() && next == 0 {
		next = 1
		warn(0)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for r.Context().Err() == nil {
		for ; next < len(p.frames); next++ {
			fr := p.frames[next]
			p.mu.Unlock()
			send("log", next, map[string]any{"channel": fr.channel, "cursor": strconv.Itoa(next), "data": base64.StdEncoding.EncodeToString(fr.data)})
			if f.evictedMiddle.Load() && next == 0 {
				warn(next)
			}
			p.mu.Lock()
			if cut {
				// The handler returns with no eof: the stream ends early.
				return
			}
		}
		if p.done {
			last := len(p.frames) - 1
			state := map[string]any{"id": p.id, "state": "terminal", "reason": p.reason}
			if p.reason == "exited" {
				state["exitCode"] = p.code
			} else {
				state["signal"] = "SIGKILL"
			}
			p.mu.Unlock()
			send("state", last, state)
			send("eof", last, map[string]any{})
			p.mu.Lock()
			return
		}
		p.cond.Wait()
	}
}

func (f *fakeAPI) processStdin(w http.ResponseWriter, r *http.Request) {
	var req stdinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	done := p.done
	p.mu.Unlock()
	if done {
		fail(w, http.StatusConflict, "PROCESS_TERMINAL", "the process has exited")
		return
	}
	if req.Data != "" {
		f.mu.Lock()
		f.stdinCalls++
		first := f.stdinCalls == 1
		call := int64(f.stdinCalls)
		f.mu.Unlock()
		if f.failStdin.Load() && !first {
			fail(w, http.StatusServiceUnavailable, "UNAVAILABLE", "try again later")
			return
		}
		if call == f.failStdinAt.Load() {
			fail(w, http.StatusBadGateway, "BAD_GATEWAY", "502 Bad Gateway")
			return
		}
		b, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil || req.Encoding != "base64" {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "the fake takes base64 alone")
			return
		}
		if _, err := p.stdin.Write(b); err != nil {
			fail(w, http.StatusConflict, "STDIN_CLOSED", "stdin is closed")
			return
		}
	}
	if req.EOF {
		_ = p.stdin.Close()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeAPI) processSignal(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	done := p.done
	p.mu.Unlock()
	if done {
		fail(w, http.StatusConflict, "PROCESS_TERMINAL", "the process has exited")
		return
	}
	if f.refuseSignal.Load() {
		fail(w, http.StatusInternalServerError, "INTERNAL", "the signal was not delivered")
		return
	}
	p.kill()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeAPI) processWait(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	for !p.done {
		p.cond.Wait()
	}
	out := map[string]any{"reason": p.reason}
	if p.reason == "exited" {
		out["exitCode"] = p.code
	}
	p.mu.Unlock()
	reply(w, http.StatusOK, out)
}

// isScript reports whether argv runs the driver's script text.
func isScript(argv []string, text string) bool {
	return len(argv) >= 3 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == text
}

// fakeStops is the file in a sandbox's root where the fake logs each
// haltScript, a line each.
const fakeStops = ".daytona-stops"

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// run plays a process in a sandbox's root and returns its exit code. An
// entered command fails while the sandbox's systemd does not run, and
// otherwise writes enteredMarker first, as enterScript does. The fake's
// systemd never finishes booting: systemctl is-system-running says
// starting.
func (f *fakeAPI) run(ctx context.Context, s *fakeSandbox, req startRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	argv, root := req.Argv, s.root
	switch {
	case len(argv) == 1 && argv[0] == "true":
		return 0, nil
	case isScript(argv, ensureScript):
		image, _ := os.ReadFile(filepath.Join(root, imageMarker))
		if !fileExists(filepath.Join(root, "lib/systemd/systemd")) {
			for _, no := range fakeNoSystemd {
				if strings.HasPrefix(string(image), no) {
					_, _ = io.WriteString(stderr, "the base has no /lib/systemd/systemd, and no apt-get to install it")
					return 3, nil
				}
			}
		}
		if err := os.MkdirAll(filepath.Join(root, "lib/systemd"), 0o755); err != nil {
			return 1, err
		}
		return 0, os.WriteFile(filepath.Join(root, "lib/systemd/systemd"), nil, 0o755) //nolint:gosec // G306: the fake's systemd, an executable
	case isScript(argv, haltScript):
		f.mu.Lock()
		// systemd is killed, and systemdScript's wait answers its
		// SIGKILL: 128+9.
		for _, o := range f.sandboxes {
			if o.id == s.id && o.systemd != nil {
				o.systemd.end("exited", 137, "")
				o.systemd = nil
			}
		}
		f.mu.Unlock()
		log, err := os.OpenFile(filepath.Join(root, fakeStops), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // G302: the fake's own log
		if err != nil {
			return 1, err
		}
		_, err = fmt.Fprintln(log, "halt")
		return 0, errors.Join(err, log.Close())
	case !isScript(argv, enterScript):
		return 0, fmt.Errorf("an argv that enters no namespace: %q", argv)
	case len(argv) < 7:
		return 0, fmt.Errorf("an entered argv with no command: %q", argv)
	}
	dir, argv := argv[4], argv[6:]
	f.mu.Lock()
	running := false
	for _, o := range f.sandboxes {
		if o.id == s.id {
			running = o.systemd != nil
		}
	}
	f.mu.Unlock()
	if !running || !fileExists(filepath.Join(root, "lib/systemd/systemd")) {
		_, _ = io.WriteString(stderr, "systemd is not running in the guest")
		return 125, nil
	}
	_, _ = io.WriteString(stdout, enteredMarker)
	switch {
	case isScript(argv, infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(stdout, arch+"\n"+s.name+"\n")
		return 0, nil
	case len(argv) == 2 && argv[0] == "systemctl" && argv[1] == "is-system-running":
		_, _ = io.WriteString(stdout, "starting\n")
		return 1, nil
	}
	// The copy scripts, staged copies' included, under the root.
	if code, ok := copyin.Play(root, argv, stdin, stdout, stderr); ok {
		return code, nil
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, dir)
	cmd.Env = append(os.Environ(), guest.RootEnv+"="+root)
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// WaitDelay bounds the stdout and stderr that an orphan of the command
	// holds open.
	cmd.WaitDelay = 5 * time.Second
	err := runWithStdin(cmd, stdin)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 0, err
}

func readFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	return string(b), err
}

// createdAt is a new sandbox's creation time, f.mu held: now, or just past
// the last one's, so sandboxes made in one tick of a coarse clock
// (Windows') are still ordered as made, as Daytona's are.
func (f *fakeAPI) createdAt() time.Time {
	now := time.Now()
	if !now.After(f.lastCreated) {
		now = f.lastCreated.Add(time.Microsecond)
	}
	f.lastCreated = now
	return now
}

// runWithStdin runs cmd with stdin as its input. Run would wait for exec's own
// copy of stdin, which ends only when stdin does, so a command that exits with
// its stdin open would never be reported. Here the copy is the fake's goroutine,
// which Wait does not wait for (os/exec asks that Wait not be called before
// writes to a StdinPipe finish; it is safe here because Wait closes the pipe
// after the process exits and the copy ignores that error). The goroutine keeps
// draining stdin once the command has stopped reading, so a writer never
// blocks, and it ends when stdin is closed: the caller closes stdin when it
// returns.
func runWithStdin(cmd *exec.Cmd, stdin io.Reader) error {
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(in, stdin)
		_ = in.Close()
		_, _ = io.Copy(io.Discard, stdin)
	}()
	return cmd.Wait()
}
