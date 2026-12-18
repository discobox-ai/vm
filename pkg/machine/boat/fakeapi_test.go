package boat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/copyin"
)

// fakeKey is the API key the fake takes.
const fakeKey = "boat_fake" //nolint:gosec // G101: the fake's own stand-in key

// fakeAPI is Boat's v1 API with no cloud behind it, as the driver calls
// it, and as its OpenAPI document describes it (read Dec 8, 2026). A
// sandbox is a directory standing in for its disk. While a sandbox runs it
// has an SSH server of its own on this host, with a host key new at each
// start, that lets in only the keys installed since that start; a session
// runs the driver's command on this host, in the sandbox's directory, and
// plays the driver's own scripts (copies, info) instead.
//
// A sandbox made or resumed reads provisioning once, then ready; one
// stopped reads archiving once, then archived. Its listing pages pageSize
// at a time, and lags: a sandbox made is listed lag after, and one deleted
// is listed for lag more.
type fakeAPI struct {
	t   *testing.T
	dir string
	srv *httptest.Server
	// edge serves hosted ports, at
	// https://<edge>/<id>-<port>?_token=...&_generation=1, as Boat's
	// on.boat.dev does at a host of its own (seen Dec 10, 2026): a request
	// with the port's token is answered 302 to itself without the token,
	// setting the port's _port_auth cookie, which is not the token, even
	// once the sandbox is deleted; a request with the cookie is answered
	// for the guest's service, or 502 where the sandbox is stopped, which
	// stays stopped; any other, a deleted sandbox's after its redirect,
	// and a port never hosted, is answered 404.
	edge *httptest.Server

	mu        sync.Mutex
	sandboxes []*fakeSandbox
	deletions map[string]string
	seq       int
	pageSize  int
	lag       time.Duration
	// staleStarts is how many reads by ID answer a sandbox provisioned
	// after the first that answers it ready, each time it is made or
	// resumed: the Start contract's lagging read.
	staleStarts int
	// maxActive, when set, caps the sandboxes that run at once: a create or
	// a resume past it is refused 429 limit_reached, as Boat's plans do.
	maxActive int
	// limitOnce answers the next call 429 with a Retry-After of a second.
	limitOnce bool
	// noAccountRead refuses the limits as Boat does a key without
	// account.read.
	noAccountRead bool
	// noSSH refuses installing an SSH key as Boat does a key without the
	// ssh action.
	noSSH bool
	// noNetworkPlan refuses every policy as Boat does below its $500 plan.
	noNetworkPlan bool
	// goneOnNetworkRead is a VM whose sandbox is deleted as its policy is
	// read, as one removed between a listing and that read.
	goneOnNetworkRead string
	// netStatus, set, is the status every read of a policy answers, as a
	// Boat that reports one the driver must not take for enforced.
	netStatus string
	// onNetworkRead, set, is called before each read of a policy, and may
	// change the sandbox; a status it returns, other than 0, fails the read.
	onNetworkRead func(s *fakeSandbox) int
	// refusePut is a sandbox, by ID, that takes no policy (409), as does
	// one stopping; the driver doesn't rely on Boat taking either.
	refusePut string
	// failPuts are the statuses the next policies are answered, one each:
	// 409 is a sandbox's that began to stop since it was read.
	failPuts []int
	// ignoreNetwork takes a policy on create, fork and PUT and keeps the
	// sandbox's as it was, as a Boat that dropped the field would.
	ignoreNetwork bool
	// forkDropsPolicy makes a fork sent no policy leave its source's
	// behind, which Boat doesn't do.
	forkDropsPolicy bool
	// noNetworkWrite refuses every policy sent, as Boat does a key without
	// network.write.
	noNetworkWrite bool
	// envPolicy is the account environment's policy, which a sandbox with
	// none of its own follows; nil is Boat's default, open.
	envPolicy *networkPolicy
	// netSends counts creates and forks sent a policy; netGets, reads of
	// one.
	netSends, netGets int
	// netPuts counts policy changes (PUT .../network).
	netPuts int
	// readsFailAfterDelete is how many reads of a sandbox just deleted
	// answer 503 before they answer 404: a delete Boat took whose wait
	// failed.
	readsFailAfterDelete int
	// failReads answers the next reads of a sandbox, by ID, 503.
	failReads map[string]int
	// refuseResume starts a stopped sandbox at the next resume, as another
	// caller's resume would, and answers that one 409 sandbox_not_stopped.
	refuseResume bool
	// loseAnswer takes the next create or fork and answers it 502, as a
	// gateway that lost Boat's answer would.
	loseAnswer bool
	// limitCode, when set, answers the next create 429 with it and no
	// Retry-After wait to speak of.
	limitCode string
	// trial refuses a sandbox that never stops (ttlSeconds null) or one
	// that stops after more than two hours, 400 trial_auto_stop_required,
	// as a free trial does.
	trial bool
	// hosts are the ports asked hosted, in order, and whether each was to
	// be relayed to the guest's loopback.
	hosts []fakeHost
	// stopAtHost stops the sandbox of the next host call before it is
	// answered, as a stop between the driver's read and its host call.
	stopAtHost bool
	// requests are every request's method, path and headers.
	requests []*http.Request
	// lastCreated is the newest sandbox's creation time.
	lastCreated time.Time
}

type fakeSandbox struct {
	id, name string
	state    string
	labels   map[string]string
	root     string
	size     string
	created  time.Time
	deleted  time.Time
	listed   time.Time
	// next is the state the next read moves the sandbox on to, after it
	// answers state.
	next string
	// stale is how many more reads answer a ready sandbox provisioned;
	// staleNext is stale once a read answers it ready.
	stale, staleNext int
	// ssh is the SSH server while the sandbox runs.
	ssh *fakeSSH
	// hosted is each hosted port's token and cookie, made at its first
	// host call.
	hosted map[uint32]fakeHosted
	// net is the sandbox's outbound policy, open by default.
	net fakeNet
}

// fakeNet is a sandbox's policy as the fake keeps it. A change reads
// pending for one read while the sandbox runs, as Boat's host applies it
// after saving it, and until the next start while it is stopped.
type fakeNet struct {
	// own is a policy of the sandbox's own; without one it follows its
	// environment's (fakeAPI.envPolicy), or Boat's default, open.
	own   bool
	mode  string
	allow []string
	// stale is a change the sandbox's host has not applied; pendingReads
	// is how many more reads of a running sandbox answer it pending.
	stale        bool
	pendingReads int
}

func (n *fakeNet) set(p *networkPolicy, running bool) {
	if p.Mode == netEnvironment {
		n.own, n.mode, n.allow = false, "", nil
	} else {
		n.own, n.mode, n.allow = true, p.Mode, slices.Clone(p.Allow)
	}
	n.stale = true
	if running {
		n.pendingReads = 1
	}
}

// effective is the mode and entries the sandbox is held to, and where they
// come from.
func (n *fakeNet) effective(env *networkPolicy) (string, []string, string) {
	switch {
	case n.own:
		return n.mode, n.allow, netSourceSandbox
	case env != nil:
		return env.Mode, env.Allow, "environment"
	}
	return netOpen, nil, "default"
}

func (n *fakeNet) status(mode string, running bool) string {
	switch {
	case mode == netOpen:
		return "none"
	case n.stale && !running:
		return netPending
	case n.stale && n.pendingReads > 0:
		n.pendingReads--
		return netPending
	}
	n.stale = false
	return "enforced"
}

func (n *fakeNet) view(env *networkPolicy, running bool) map[string]any {
	mode, allow, source := n.effective(env)
	if allow == nil {
		allow = []string{}
	}
	return map[string]any{"mode": mode, "allow": allow, "inbound": "open", "status": n.status(mode, running), "source": source,
		"updatedAt": time.Now().UTC().Format(time.RFC3339)}
}

// checkPolicy answers a policy Boat would refuse and is whether it took it.
func (f *fakeAPI) checkPolicy(w http.ResponseWriter, p *networkPolicy) bool {
	if f.noNetworkWrite {
		fail(w, http.StatusForbidden, "api_key_action_forbidden", "This API key cannot perform network.write.")
		return false
	}
	if f.noNetworkPlan {
		fail(w, http.StatusForbidden, "plan_required", "Your plan does not include network controls. It comes with the $500/month plan and higher.")
		return false
	}
	switch p.Mode {
	case netDeny, netOpen, netEnvironment:
		if len(p.Allow) > 0 {
			fail(w, http.StatusBadRequest, "invalid_network_policy", "allow is for mode allow alone")
			return false
		}
	case netAllow:
		if len(p.Allow) < 1 || len(p.Allow) > maxAllow {
			fail(w, http.StatusBadRequest, "invalid_network_policy", "mode allow takes 1 to 100 entries")
			return false
		}
		for _, e := range p.Allow {
			if strings.HasPrefix(e, "10.") || strings.HasPrefix(e, "192.168.") || strings.HasPrefix(e, "127.") {
				fail(w, http.StatusBadRequest, "invalid_network_policy", fmt.Sprintf("%q covers private or reserved addresses. network.allow takes public addresses only.", e))
				return false
			}
		}
	default:
		fail(w, http.StatusBadRequest, "invalid_network_policy", "unknown mode "+p.Mode)
		return false
	}
	return true
}

func (f *fakeAPI) getNetwork(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	f.netGets++
	if f.goneOnNetworkRead != "" && s.labels[labelInstance] == f.goneOnNetworkRead {
		s.deleted = time.Now()
		fail(w, http.StatusNotFound, "not_found", "Sandbox not found.")
		return
	}
	if f.onNetworkRead != nil {
		if status := f.onNetworkRead(s); status != 0 {
			fail(w, status, "refused", "The read is refused.")
			return
		}
	}
	view := s.net.view(f.envPolicy, up(s.state))
	if f.netStatus != "" {
		view["status"] = f.netStatus
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "network.info", "network": view})
}

func (f *fakeAPI) putNetwork(w http.ResponseWriter, r *http.Request) {
	var p networkPolicy
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.checkPolicy(w, &p) {
		return
	}
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if len(f.failPuts) > 0 {
		status := f.failPuts[0]
		f.failPuts = f.failPuts[1:]
		fail(w, status, "refused", "The policy is not taken.")
		return
	}
	if s.id == f.refusePut || s.state == stateArchiving {
		fail(w, http.StatusConflict, "conflict", "The sandbox takes no policy now.")
		return
	}
	f.netPuts++
	if !f.ignoreNetwork {
		s.net.set(&p, up(s.state))
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "network.updated", "network": s.net.view(f.envPolicy, up(s.state))})
}

// fakeHosted is a hosted port's token, in its URL, and the cookie the edge
// sets for it.
type fakeHosted struct{ token, cookie string }

func newFakeAPI(t *testing.T, dir string) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, dir: dir, deletions: map[string]string{}, pageSize: 2, failReads: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sandboxes", f.listSandboxes)
	mux.HandleFunc("POST /api/v1/sandboxes", f.createSandbox)
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", f.getSandbox)
	mux.HandleFunc("DELETE /api/v1/sandboxes/{id}", f.deleteSandbox)
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/stop", f.stopSandbox)
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/resume", f.resumeSandbox)
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/fork", f.forkSandbox)
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/sshkey", f.sshKey)
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/host", f.hostPort)
	mux.HandleFunc("GET /api/v1/sandboxes/{id}/network", f.getNetwork)
	mux.HandleFunc("PUT /api/v1/sandboxes/{id}/network", f.putNetwork)
	mux.HandleFunc("GET /api/v1/deletion-operations/{id}", f.getDeletion)
	mux.HandleFunc("GET /api/v1/limits", f.getLimits)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Clone(context.Background()))
		limited := f.limitOnce
		f.limitOnce = false
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			fail(w, http.StatusUnauthorized, "unauthorized", "Missing or invalid bearer token.")
			return
		}
		if limited {
			w.Header().Set("Retry-After", "1")
			fail(w, http.StatusTooManyRequests, "rate_limited", "Start rate limit reached.")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	f.edge = httptest.NewTLSServer(http.HandlerFunc(f.serveHosted))
	t.Cleanup(func() {
		f.srv.Close()
		f.edge.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.ssh != nil {
				s.ssh.close()
			}
		}
	})
	return f
}

func (f *fakeAPI) driver(t *testing.T, pool string) *Driver {
	t.Helper()
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `"}`)
	d, err := New(machine.Config{Pool: pool, DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 10 * time.Millisecond
	return d
}

func reply(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// fail answers Boat's ErrorEnvelope.
func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{
		"ok": false, "type": "sandbox.error", "status": status, "code": code, "message": msg, "requestId": "req_fake",
		"error": map[string]any{"code": code, "message": msg, "status": status},
	})
}

// idAlphabet is the alphabet of a sandbox ID after bx_.
const idAlphabet = "23456789abcdefghjkmnpqrstuvwxyz"

func randomID(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = idAlphabet[int(b[i])%len(idAlphabet)]
	}
	return prefix + string(b)
}

var fakeSizes = map[string][2]int{"small": {2, 4}, "default": {4, 8}, "large": {8, 16}, "xlarge": {16, 32}}

func (s *fakeSandbox) view() map[string]any {
	size := fakeSizes[s.size]
	v := map[string]any{
		"id": s.id, "name": s.name, "state": s.state, "labels": s.labels, "type": s.size,
		"vcpu": size[0], "memoryGB": size[1], "createdAt": s.created, "error": nil,
		"desktopAvailable": false, "snapshotAvailable": true, "ip": nil, "sshEndpoint": nil,
	}
	if s.ssh != nil {
		v["sshEndpoint"] = s.ssh.addr()
	}
	return v
}

// sandbox is the sandbox the request names, f.mu held, or nil, answered
// 404.
func (f *fakeAPI) sandbox(w http.ResponseWriter, r *http.Request) *fakeSandbox {
	id := r.PathValue("id")
	for _, s := range f.sandboxes {
		if s.id == id && s.deleted.IsZero() {
			return s
		}
	}
	fail(w, http.StatusNotFound, "sandbox_not_found", "Sandbox not found.")
	return nil
}

func (f *fakeAPI) createdAt() time.Time {
	now := time.Now()
	if !now.After(f.lastCreated) {
		now = f.lastCreated.Add(time.Microsecond)
	}
	f.lastCreated = now
	return now
}

// active counts the sandboxes that run or are on their way, f.mu held.
func (f *fakeAPI) active() int {
	n := 0
	for _, s := range f.sandboxes {
		if s.deleted.IsZero() && s.state != stateArchived && s.state != stateError {
			n++
		}
	}
	return n
}

// atCap answers 429 limit_reached where maxActive sandboxes run, f.mu held.
func (f *fakeAPI) atCap(w http.ResponseWriter) bool {
	if f.maxActive == 0 || f.active() < f.maxActive {
		return false
	}
	w.Header().Set("Retry-After", "30")
	fail(w, http.StatusTooManyRequests, "limit_reached", "Concurrent sandbox limit reached.")
	return true
}

func (f *fakeAPI) getLimits(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noAccountRead {
		fail(w, http.StatusForbidden, "api_key_action_forbidden", "This API key cannot perform account.read.")
		return
	}
	l := map[string]any{"ok": true, "type": "limits", "canStart": true, "billingStatus": "trial",
		"activeSandboxes": f.active(), "maxActiveSandboxes": f.maxActive}
	if r.URL.Query().Get("include") == "features" {
		l["features"] = []map[string]any{{"key": featureNetworkControls, "label": "network controls", "minPlanDollars": 500,
			"newAccountMinPlanDollars": 500, "available": !f.noNetworkPlan, "kept": false}}
	}
	reply(w, http.StatusOK, l)
}

func (f *fakeAPI) createSandbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string            `json:"name"`
		Type       string            `json:"type"`
		Labels     map[string]string `json:"labels"`
		NoEnv      bool              `json:"noEnv"`
		TTLSeconds json.RawMessage   `json:"ttlSeconds"`
		Network    *networkPolicy    `json:"network"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.Network != nil {
		f.mu.Lock()
		ok := f.checkPolicy(w, req.Network)
		f.mu.Unlock()
		if !ok {
			return
		}
	}
	f.mu.Lock()
	code := f.limitCode
	f.limitCode = ""
	f.mu.Unlock()
	switch {
	case code != "":
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusTooManyRequests, code, "The fake's injected limit.")
		return
	case !req.NoEnv:
		fail(w, http.StatusBadRequest, "invalid_request", "the fake wants noEnv, as the driver sends: a VM holds none of the account's secrets")
		return
	case !f.ttlTaken(w, req.TTLSeconds):
		return
	case req.Type == "":
		req.Type = "default"
	}
	if _, ok := fakeSizes[req.Type]; !ok {
		fail(w, http.StatusBadRequest, "invalid_request", "unknown type "+req.Type)
		return
	}
	if len(req.Name) > 120 {
		fail(w, http.StatusBadRequest, "invalid_request", "name is longer than 120")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.atCap(w) {
		return
	}
	f.seq++
	root := filepath.Join(f.dir, fmt.Sprintf("sb%d", f.seq))
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	now := f.createdAt()
	s := &fakeSandbox{
		id: randomID("bx_", 8), name: req.Name, state: "provisioning", next: stateReady, labels: req.Labels,
		root: root, size: req.Type, created: now, listed: now.Add(f.lag), staleNext: f.staleStarts,
	}
	if s.labels == nil {
		s.labels = map[string]string{}
	}
	if req.Network != nil {
		f.netSends++
		if !f.ignoreNetwork {
			s.net.set(req.Network, true)
		}
	}
	f.sandboxes = append(f.sandboxes, s)
	if f.loseAnswer {
		f.loseAnswer = false
		fail(w, http.StatusBadGateway, "bad_gateway", "the fake lost the answer")
		return
	}
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.created", "status": "provisioning", "ttlSeconds": nil, "sandbox": s.view()})
}

// step moves a sandbox on after a read, f.mu held: a sandbox coming up
// gets its SSH server.
func (f *fakeAPI) step(s *fakeSandbox) {
	if s.next == "" {
		return
	}
	s.state, s.next = s.next, ""
	if up(s.state) && s.ssh == nil {
		var err error
		if s.ssh, err = newFakeSSH(f, s); err != nil {
			f.t.Errorf("the fake's SSH server for %s: %v", s.id, err)
		}
	}
}

func (f *fakeAPI) getSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id := r.PathValue("id"); f.failReads[id] > 0 {
		f.failReads[id]--
		fail(w, http.StatusServiceUnavailable, "unavailable", "the fake's injected outage")
		return
	}
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	v := s.view()
	switch {
	case !up(s.state):
	case s.stale > 0:
		s.stale--
		v["state"] = "provisioned"
	case s.staleNext > 0:
		s.stale, s.staleNext = s.staleNext, 0
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.info", "sandbox": v})
	f.step(s)
}

// listSandboxes lists by label, oldest first with sort=asc, a page at a
// time, as the listing lags.
func (f *fakeAPI) listSandboxes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("sort") != "asc" {
		fail(w, http.StatusBadRequest, "invalid_request", "the fake lists oldest first alone")
		return
	}
	want := map[string]string{}
	for _, l := range q["label"] {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			fail(w, http.StatusBadRequest, "invalid_request", "label is key=value")
			return
		}
		want[k] = v
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	var match []map[string]any
	for _, s := range f.sandboxes {
		if now.Before(s.listed) || (!s.deleted.IsZero() && now.After(s.deleted.Add(f.lag))) {
			continue
		}
		ok := true
		for k, v := range want {
			if s.labels[k] != v {
				ok = false
			}
		}
		if ok {
			match = append(match, s.view())
		}
	}
	start := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid_cursor", "bad cursor")
			return
		}
		start = n
	}
	end := min(start+f.pageSize, len(match))
	start = min(start, end)
	page := map[string]any{"nextCursor": nil, "hasMore": end < len(match), "limit": f.pageSize}
	if end < len(match) {
		page["nextCursor"] = strconv.Itoa(end)
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.list", "sandboxes": match[start:end], "pageInfo": page})
}

func (f *fakeAPI) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if r.Header.Get("X-Ascii-Confirm-Delete") != s.id {
		fail(w, http.StatusConflict, "delete_confirmation_required", "X-Ascii-Confirm-Delete must equal the sandbox id")
		return
	}
	if s.ssh != nil {
		s.ssh.close()
		s.ssh = nil
	}
	s.deleted = time.Now()
	f.failReads[s.id] = f.readsFailAfterDelete
	op := randomHex32()
	f.deletions[op] = s.id
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.deleting", "operation": map[string]any{
		"id": "bdop_" + op, "kind": "sandbox", "targetId": s.id, "reason": "explicit", "status": "pending",
		"attemptCount": 0, "requestedAt": s.deleted, "completedAt": nil,
	}})
}

func randomHex32() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (f *fakeAPI) getDeletion(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op := strings.TrimPrefix(r.PathValue("id"), "bdop_")
	target, ok := f.deletions[op]
	if !ok {
		fail(w, http.StatusNotFound, "not_found", "Deletion operation not found.")
		return
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "deletion.operation", "operation": map[string]any{
		"id": "bdop_" + op, "kind": "sandbox", "targetId": target, "reason": "explicit", "status": "completed",
	}})
}

func (f *fakeAPI) stopSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	switch {
	case s.state == stateArchived || s.state == stateArchiving:
	case !up(s.state):
		fail(w, http.StatusConflict, "sandbox_not_ready", "The sandbox is "+s.state)
		return
	default:
		if s.ssh != nil {
			s.ssh.close()
			s.ssh = nil
		}
		s.state, s.next, s.stale, s.staleNext = stateArchiving, stateArchived, 0, 0
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.stopping", "id": s.id, "status": s.state, "sandbox": s.view()})
}

func (f *fakeAPI) resumeSandbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TTLSeconds json.RawMessage `json:"ttlSeconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !f.ttlTaken(w, req.TTLSeconds) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if f.refuseResume && s.state == stateArchived {
		// Another caller's resume won: the sandbox starts, and this one
		// is refused.
		f.refuseResume = false
		s.state, s.next, s.staleNext = "provisioning", stateReady, f.staleStarts
	}
	if s.state != stateArchived && s.state != stateError {
		fail(w, http.StatusConflict, "sandbox_not_stopped", "The sandbox is "+s.state)
		return
	}
	if f.atCap(w) {
		return
	}
	s.state, s.next, s.staleNext = "provisioning", stateReady, f.staleStarts
	if s.net.stale {
		s.net.pendingReads = 1
	}
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.resuming", "id": s.id, "status": s.state, "sandbox": s.view()})
}

// ttlTaken answers a ttlSeconds the fake refuses and is whether it took
// it: null alone, or on a trial a number of two hours or less.
func (f *fakeAPI) ttlTaken(w http.ResponseWriter, raw json.RawMessage) bool {
	f.mu.Lock()
	trial := f.trial
	f.mu.Unlock()
	if !trial {
		if string(raw) != "null" {
			fail(w, http.StatusBadRequest, "invalid_request", "the fake wants ttlSeconds null, as the driver sends")
			return false
		}
		return true
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 1 || n > 7200 {
		fail(w, http.StatusBadRequest, codeAutoStopRequired, "Free-trial Sandboxes cannot run without auto-stop. Set a TTL of 2 hours or less, or end the trial (first payment) to lift it.")
		return false
	}
	return true
}

// forkSandbox makes a new sandbox of a copy of the source's disk, labeled
// with the labels asked alone, and starts it, as Boat does. Its source
// must be stopped here: the driver forks only a stopped sandbox, and a
// fork of a running one would copy files still being written.
func (f *fakeAPI) forkSandbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Labels     map[string]string `json:"labels"`
		Type       string            `json:"type"`
		NoEnv      bool              `json:"noEnv"`
		KeepFiles  bool              `json:"keepFiles"`
		TTLSeconds json.RawMessage   `json:"ttlSeconds"`
		Network    *networkPolicy    `json:"network"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !req.NoEnv || !req.KeepFiles {
		fail(w, http.StatusBadRequest, "invalid_request", "the fake wants noEnv and keepFiles on a fork, as the driver sends: a fork keeps the guest's own files")
		return
	}
	if !f.ttlTaken(w, req.TTLSeconds) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Network != nil && !f.checkPolicy(w, req.Network) {
		return
	}
	src := f.sandbox(w, r)
	if src == nil {
		return
	}
	if src.state != stateArchived {
		fail(w, http.StatusConflict, "sandbox_running", "the fake forks a stopped sandbox alone; this one is "+src.state)
		return
	}
	if req.Type == "" {
		req.Type = src.size
	}
	if _, ok := fakeSizes[req.Type]; !ok {
		fail(w, http.StatusBadRequest, "invalid_request", "unknown type "+req.Type)
		return
	}
	if f.atCap(w) {
		return
	}
	f.seq++
	root := filepath.Join(f.dir, fmt.Sprintf("sb%d", f.seq))
	if err := os.CopyFS(root, os.DirFS(src.root)); err != nil {
		fail(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	now := f.createdAt()
	s := &fakeSandbox{
		id: randomID("bx_", 8), name: src.name, state: "provisioning", next: stateReady, labels: req.Labels,
		root: root, size: req.Type, created: now, listed: now.Add(f.lag), staleNext: f.staleStarts,
	}
	if s.labels == nil {
		s.labels = map[string]string{}
	}
	// A fork sent no policy keeps its source's, as on Boat.
	if req.Network != nil {
		f.netSends++
	}
	if req.Network != nil && !f.ignoreNetwork {
		s.net.set(req.Network, true)
	} else if src.net.own && !f.forkDropsPolicy {
		s.net.set(&networkPolicy{Mode: src.net.mode, Allow: src.net.allow}, true)
	}
	f.sandboxes = append(f.sandboxes, s)
	if f.loseAnswer {
		f.loseAnswer = false
		fail(w, http.StatusBadGateway, "bad_gateway", "the fake lost the answer")
		return
	}
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.forking", "id": s.id, "status": "forking", "sandbox": s.view()})
}

func (f *fakeAPI) sshKey(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	noSSH := f.noSSH
	f.mu.Unlock()
	if noSSH {
		fail(w, http.StatusForbidden, "api_key_action_forbidden", "This API key cannot perform ssh.")
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(req.Key))
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_ssh_key", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if s.ssh == nil {
		fail(w, http.StatusConflict, "machine_not_running", "The sandbox is "+s.state)
		return
	}
	s.ssh.authorize(key)
	reply(w, http.StatusOK, map[string]any{
		"ok": true, "type": "sandbox.sshkey", "success": true, "machineIp": nil, "sshUser": "user",
		"sshEndpoint": s.ssh.addr(), "hostKey": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.ssh.hostKey.PublicKey()))),
	})
}

// fakeSSH is one sandbox's SSH server, for one run of it.
type fakeSSH struct {
	f       *fakeAPI
	s       *fakeSandbox
	ln      net.Listener
	hostKey ssh.Signer

	mu    sync.Mutex
	keys  [][]byte
	conns []net.Conn
	cmds  []*exec.Cmd
	done  bool
	// procs kills a running command by its pidfile, as killScript does.
	procs map[string]context.CancelFunc
	// started holds every pidfile a command was started with, so a kill
	// of one never started answers as killScript does with no pidfile.
	started map[string]bool
	// sessions counts the sessions served, and open the connections open.
	sessions, open int
}

func newFakeSSH(f *fakeAPI, s *fakeSandbox) (*fakeSSH, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	hostKey, err := ssh.NewSignerFromKey(private)
	if err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	srv := &fakeSSH{f: f, s: s, ln: ln, hostKey: hostKey, procs: map[string]context.CancelFunc{}, started: map[string]bool{}}
	go srv.serve()
	return srv, nil
}

func (srv *fakeSSH) addr() string { return srv.ln.Addr().String() }

func (srv *fakeSSH) authorize(key ssh.PublicKey) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.keys = append(srv.keys, key.Marshal())
}

// close ends the server, every connection, and every process it runs, as
// a stop of the machine does.
func (srv *fakeSSH) close() {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.done = true
	_ = srv.ln.Close()
	for _, c := range srv.conns {
		_ = c.Close()
	}
	for _, cmd := range srv.cmds {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
}

func (srv *fakeSSH) serve() {
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if meta.User() != "user" {
				return nil, fmt.Errorf("no account %q", meta.User())
			}
			if slices.ContainsFunc(srv.keys, func(k []byte) bool { return bytes.Equal(k, key.Marshal()) }) {
				return nil, nil
			}
			return nil, errors.New("key not installed")
		},
	}
	config.AddHostKey(srv.hostKey)
	for {
		conn, err := srv.ln.Accept()
		if err != nil {
			return
		}
		srv.mu.Lock()
		if srv.done {
			srv.mu.Unlock()
			_ = conn.Close()
			return
		}
		srv.conns = append(srv.conns, conn)
		srv.mu.Unlock()
		go srv.handle(conn, config)
	}
}

func (srv *fakeSSH) handle(conn net.Conn, config *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		_ = conn.Close()
		return
	}
	srv.mu.Lock()
	srv.open++
	srv.mu.Unlock()
	defer func() {
		srv.mu.Lock()
		srv.open--
		srv.mu.Unlock()
	}()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "sessions alone")
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			continue
		}
		go srv.session(ch, requests)
	}
}

// session serves one session: its exec request runs. A signal is ignored,
// as sudo, which runs every command, forwards no SIGKILL: a command is
// killed by killScript.
func (srv *fakeSSH) session(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	srv.mu.Lock()
	srv.sessions++
	srv.mu.Unlock()
	for req := range requests {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			go func() {
				for r := range requests {
					if r.WantReply {
						_ = r.Reply(false, nil)
					}
				}
			}()
			code := srv.exec(payload.Command, ch)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)})) //nolint:gosec // G115: an exit code
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

// readEnvLine reads envScript's line from r a byte at a time, leaving the
// rest for the command, and gives its variables, as envScript gives them to
// env.
func readEnvLine(r io.Reader) ([]string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, fmt.Errorf("no variables line on stdin: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	return unquote(string(line))
}

// unquote splits a command line the driver made (commandLine), or
// envLine's line: words each single-quoted, a ' in one written '\”, and
// envLine's "$nl" a newline.
func unquote(line string) ([]string, error) {
	var words []string
	for line != "" {
		if line[0] == ' ' {
			line = line[1:]
			continue
		}
		var word strings.Builder
		for line != "" && line[0] != ' ' {
			switch {
			case strings.HasPrefix(line, `\'`):
				word.WriteByte('\'')
				line = line[2:]
			case strings.HasPrefix(line, `"$nl"`):
				word.WriteByte('\n')
				line = line[len(`"$nl"`):]
			case line[0] == '\'':
				end := strings.IndexByte(line[1:], '\'')
				if end < 0 {
					return nil, fmt.Errorf("an unclosed quote in %q", line)
				}
				word.WriteString(line[1 : 1+end])
				line = line[2+end:]
			default:
				return nil, fmt.Errorf("an unquoted word at %q", line)
			}
		}
		words = append(words, word.String())
	}
	return words, nil
}

func isScript(argv []string, text string) bool {
	return len(argv) >= 3 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == text
}

// exec plays one command in the sandbox's root and returns its exit code.
// The command must be execScript's under sudo, as the driver sends it.
func (srv *fakeSSH) exec(line string, ch ssh.Channel) int {
	stderr := ch.Stderr()
	argv, err := unquote(line)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 127
	}
	if len(argv) < 2 || argv[0] != "sudo" || argv[1] != "-n" {
		_, _ = fmt.Fprintf(stderr, "the fake runs commands under sudo -n alone: %q", argv)
		return 127
	}
	argv = argv[2:]
	if isScript(argv, killScript) && len(argv) == 5 {
		srv.mu.Lock()
		kill, started := srv.procs[argv[4]], srv.started[argv[4]]
		srv.mu.Unlock()
		if !started {
			return killNoPidfile
		}
		if kill != nil {
			kill()
		}
		return 0
	}
	if !isScript(argv, execScript) || len(argv) < 9 || argv[7] != envScript {
		_, _ = fmt.Fprintf(stderr, "the fake runs execScript with envScript, and killScript, alone: %q", argv)
		return 127
	}
	dir, pid, argv := argv[4], argv[6], argv[8:]
	// envScript's line, read a byte at a time as sh's read does, so the
	// command's own input is left whole after it.
	env, err := readEnvLine(ch)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 127
	}
	root := srv.s.root
	srv.mu.Lock()
	srv.started[pid] = true
	srv.mu.Unlock()
	switch {
	case len(argv) == 1 && argv[0] == "true":
		return 0
	case isScript(argv, infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(ch, arch+"\n"+srv.s.name+"\n")
		return 0
	case isScript(argv, syncScript):
		return 0
	}
	// The copy scripts, staged copies' included, under the root. A kill
	// ends one by closing its channel, which its reads and writes fail on.
	srv.mu.Lock()
	srv.procs[pid] = func() { _ = ch.Close() }
	srv.mu.Unlock()
	code, played := copyin.Play(root, argv, ch, ch, stderr)
	srv.mu.Lock()
	delete(srv.procs, pid)
	srv.mu.Unlock()
	if played {
		return code
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.mu.Lock()
	srv.procs[pid] = cancel
	srv.mu.Unlock()
	defer func() {
		srv.mu.Lock()
		delete(srv.procs, pid)
		srv.mu.Unlock()
	}()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, dir)
	cmd.Env = append(append(os.Environ(), guest.RootEnv+"="+root), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, stderr
	cmd.WaitDelay = 5 * time.Second
	srv.mu.Lock()
	if srv.done {
		srv.mu.Unlock()
		return 255
	}
	srv.cmds = append(srv.cmds, cmd)
	srv.mu.Unlock()
	err = cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		return 137
	}
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 126
	}
	return 0
}

// requestsTo are the requests the fake took for a method and a path's
// suffix.
func (f *fakeAPI) requestsTo(method, suffix string) []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*http.Request
	for _, r := range f.requests {
		if r.Method == method && strings.HasSuffix(r.URL.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

type fakeHost struct {
	port      uint32
	localhost bool
}

// hostPort hosts a port of a sandbox at the edge (POST .../host), with the
// token made at its first call and given at every one after.
func (f *fakeAPI) hostPort(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Port      uint32 `json:"port"`
		Public    bool   `json:"public"`
		Localhost bool   `json:"localhost"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Port == 0 {
		fail(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("a port to host: %v", err))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = append(f.hosts, fakeHost{req.Port, req.Localhost})
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if f.stopAtHost {
		f.stopAtHost, s.state = false, stateArchived
	}
	if !up(s.state) {
		fail(w, http.StatusBadRequest, codeNotRunning, "Sandbox "+s.id+" is stopped")
		return
	}
	if s.hosted == nil {
		s.hosted = map[uint32]fakeHosted{}
	}
	h, ok := s.hosted[req.Port]
	if !ok {
		h = fakeHosted{randomID("", 32), randomID("", 44)}
		s.hosted[req.Port] = h
	}
	u := fmt.Sprintf("%s/%s-%d", f.edge.URL, s.id, req.Port)
	access := "public"
	if !req.Public {
		u += "?_token=" + h.token + "&_generation=1"
		access = "private"
	}
	reply(w, http.StatusOK, map[string]any{
		"ok": true, "type": "port.hosted", "success": true, "port": req.Port, "url": u,
		"isProtected": !req.Public, "access": access, "localhost": req.Localhost,
	})
}

// serveHosted is the edge (fakeAPI.edge): a hosted port's URL, its token
// traded for its cookie, answered with the cookie and refused otherwise.
func (f *fakeAPI) serveHosted(w http.ResponseWriter, r *http.Request) {
	id, rawPort, _ := strings.Cut(strings.Trim(r.URL.Path, "/"), "-")
	port, _ := strconv.ParseUint(rawPort, 10, 32)
	f.mu.Lock()
	var h fakeHosted
	var state string
	var gone bool
	for _, s := range f.sandboxes {
		if s.id == id {
			h, state, gone = s.hosted[uint32(port)], s.state, !s.deleted.IsZero()
		}
	}
	f.mu.Unlock()
	q := r.URL.Query()
	c, _ := r.Cookie("_port_auth")
	switch {
	case h.token != "" && q.Get("_token") == h.token:
		q.Del("_token")
		q.Del("_generation")
		http.SetCookie(w, &http.Cookie{Name: "_port_auth", Value: h.cookie, Path: r.URL.Path, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
		r.URL.RawQuery = q.Encode()
		http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound) //nolint:gosec // G710: a path of this edge's own, as Boat's redirect is
	case gone || h.cookie == "" || c == nil || c.Value != h.cookie:
		// A deleted sandbox's token still earns the redirect and its
		// cookie, as on Boat, and is refused after it.
		http.Error(w, "not found", http.StatusNotFound)
	case !up(state):
		http.Error(w, "the sandbox is not running", http.StatusBadGateway)
	default:
		// A fake guest's loopback is this host's, which other programs
		// share, so the edge answers for the guest's service itself.
		fmt.Fprintf(w, "the service of sandbox %s\n", id)
	}
}
