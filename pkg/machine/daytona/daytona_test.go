package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// fakeAPI is Daytona's control plane and toolbox with no cloud behind them,
// as the driver calls them: a sandbox changes state at once, and a command
// in a session answers what the test's exec says.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	sandboxes map[string]*sandbox // by ID
	next      int
	// status, when set, is every answer's status.
	status int
	// exec answers a command line with its stdout, stderr and exit code.
	exec     func(line string) (string, string, int)
	commands []string
	// toolboxURL, when set, is the toolbox URL every sandbox reports.
	toolboxURL string
	// calls are every request's host, path and Authorization header.
	calls []string
	// plainLogs answers every command's logs in plain text, as Daytona's
	// toolbox does to a client older than 0.167.0.
	plainLogs bool
	// guests, when set, run every toolbox command on this host
	// (realGuests), and exec is not asked.
	guests *fakeGuests
	// page, when over 0, is the most sandboxes a listing answers at once,
	// whatever its limit. repeatCursor answers every page's cursor as the
	// first page's, as a listing that never ends would.
	page         int
	repeatCursor bool
	// settle is the states a sandbox reads as next, by ID, one a read; ""
	// is gone. asyncDelete makes a delete leave its sandbox destroying for
	// a read, as Daytona deletes in the background.
	settle      map[string][]string
	asyncDelete bool
	// creates are the bodies of the creates the fake was sent, as JSON.
	creates []map[string]any
	// listLag makes a deleted sandbox stay in listings, as it was, for
	// that many more listings, though it reads 404 by its ID at once, as
	// Daytona's listing lags (ghosts).
	listLag int
	ghosts  map[string]*ghost
	// snaps are the organization's snapshots of sandboxes, by ID. A new
	// one reads pending for one listing, then active.
	snaps   map[string]*snapshot
	pending map[string]bool
	// lagNames makes a new sandbox read 404 by its name for that many
	// reads (nameLag), though its ID finds it, as Daytona's did.
	lagNames int
	nameLag  map[string]int
}

// ghost is a deleted sandbox the fake's listing still shows.
type ghost struct {
	sb   sandbox
	left int
}

// name is a sandbox's name, for the fake's info script.
func (f *fakeAPI) name(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb := f.sandboxes[id]; sb != nil {
		return sb.Name
	}
	return ""
}

func decodeJSON(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

// writeLogs answers a command's logs as Daytona's toolbox does
// (GetSessionCommandLogs, v0.190.0): JSON with stdout and stderr apart to a
// client whose X-Daytona-SDK-Version is 0.167.0 or later, else plain text
// with the two merged.
func (f *fakeAPI) writeLogs(w http.ResponseWriter, r *http.Request, stdout, stderr string) {
	var major, minor, patch int
	if _, err := fmt.Sscanf(r.Header.Get("X-Daytona-SDK-Version"), "%d.%d.%d", &major, &minor, &patch); err == nil && (major > 0 || minor >= 167) && !f.plainLogs {
		f.json(w, commandLogs{Stdout: stdout, Stderr: stderr})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, stdout+stderr)
}

func newFake(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, sandboxes: map[string]*sandbox{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// driver is a driver of pool "p" calling the fake with a key.
func (f *fakeAPI) driver(t *testing.T) *Driver {
	t.Helper()
	config, err := json.Marshal(Config{Region: "us", BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "p", Keys: machine.StaticKey(machine.Key{Driver: "daytona", Secret: "dtn-test"}), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = time.Millisecond
	return d
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/toolbox/"); ok && f.guests != nil {
		id, op, _ := strings.Cut(rest, "/")
		f.mu.Lock()
		f.calls = append(f.calls, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		sb, authorized := f.sandboxes[id], r.Header.Get("Authorization") == "Bearer dtn-test"
		running := sb != nil && sb.State == stateStarted
		f.mu.Unlock()
		switch {
		case !authorized:
			http.Error(w, `{"error":"no key"}`, http.StatusUnauthorized)
		case !running:
			http.Error(w, `{"error":"no running sandbox"}`, http.StatusNotFound)
		default:
			f.guests.serve(f, w, r, id, "/"+op)
		}
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	if r.Header.Get("Authorization") != "Bearer dtn-test" {
		http.Error(w, `{"message":"no key"}`, http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		http.Error(w, `{"message":"for now"}`, f.status)
		return
	}
	path := r.URL.Path
	if rest, ok := strings.CutPrefix(path, "/toolbox/"); ok {
		id, op, _ := strings.Cut(rest, "/")
		f.toolbox(w, r, id, "/"+op)
		return
	}
	if rest, ok := strings.CutPrefix(path, "/api/snapshots"); ok {
		f.snapshotsAPI(w, r, rest)
		return
	}
	rest, ok := strings.CutPrefix(path, "/api/sandbox")
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case rest == "" && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		var body createSandbox
		_ = json.Unmarshal(raw, &body)
		var sent map[string]any
		_ = json.Unmarshal(raw, &sent)
		f.creates = append(f.creates, sent)
		if sent["cpu"] != nil || sent["memory"] != nil || sent["disk"] != nil {
			// As Daytona answers: every create here is from a snapshot.
			http.Error(w, `{"message":"Cannot specify Sandbox resources when using a snapshot"}`, http.StatusBadRequest)
			return
		}
		for _, sb := range f.sandboxes {
			if sb.Name == body.Name {
				http.Error(w, `{"message":"name taken"}`, http.StatusConflict)
				return
			}
		}
		f.next++
		toolbox := f.toolboxURL
		if toolbox == "" {
			toolbox = f.srv.URL + "/toolbox"
		}
		sb := &sandbox{ID: "sb" + strconv.Itoa(f.next), Name: body.Name, State: stateStarted, Labels: body.Labels,
			CPU: 1, MemoryGiB: 1, Target: body.Target, ToolboxProxyURL: toolbox,
			Snapshot: body.Snapshot, Class: classContainer}
		if body.Snapshot == "" {
			sb.Snapshot = "daytonaio/sandbox:0.11.0" // Daytona's default, a container
		}
		if strings.HasPrefix(body.Snapshot, "linux-vm") {
			sb.Class = "linux-vm"
		}
		var from *snapshot
		for _, s := range f.snaps {
			if s.Name == body.Snapshot {
				from = s
			}
		}
		if f.guests != nil {
			err := f.guests.made(sb.ID)
			if err == nil && from != nil {
				err = os.CopyFS(f.guests.root(sb.ID), os.DirFS(f.guests.snapRoot(from.ID)))
			}
			if err != nil {
				http.Error(w, `{"message":"no root"}`, http.StatusInternalServerError)
				return
			}
		}
		f.sandboxes[sb.ID] = sb
		if f.lagNames > 0 {
			if f.nameLag == nil {
				f.nameLag = map[string]int{}
			}
			f.nameLag[sb.ID] = f.lagNames
		}
		f.json(w, sb)
	case rest == "" && r.Method == http.MethodGet:
		// As Daytona's listSandboxes: errored sandboxes only when asked
		// for, and pages of at most limit, by an opaque cursor.
		q := r.URL.Query()
		var want map[string]string
		_ = json.Unmarshal([]byte(q.Get("labels")), &want)
		items := []sandbox{}
		listed := []*sandbox{}
		for _, sb := range f.sandboxes {
			listed = append(listed, sb)
		}
		for id, g := range f.ghosts {
			if g.left--; g.left < 0 {
				delete(f.ghosts, id)
				continue
			}
			listed = append(listed, &g.sb)
		}
		for _, sb := range listed {
			match := q.Get("includeErroredDeleted") == "true" || sb.State != stateError
			match = match && strings.HasPrefix(sb.ID, q.Get("id"))
			for k, v := range want {
				match = match && sb.Labels[k] == v
			}
			if match {
				items = append(items, *sb)
			}
		}
		slices.SortFunc(items, func(a, b sandbox) int { return strings.Compare(a.ID, b.ID) })
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 200 {
			limit = 100
		}
		if f.page > 0 {
			limit = min(limit, f.page)
		}
		from := 0
		if c := q.Get("cursor"); c != "" {
			from, _ = strconv.Atoi(strings.TrimPrefix(c, "after-"))
		}
		from = min(from, len(items))
		to := min(from+limit, len(items))
		next := ""
		if to < len(items) {
			next = "after-" + strconv.Itoa(to)
			if f.repeatCursor {
				next = "after-" + strconv.Itoa(min(limit, len(items)))
			}
		}
		f.json(w, map[string]any{"items": items[from:to], "nextCursor": next})
	default:
		ref, op, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		sb := f.find(ref)
		if sb == nil {
			http.Error(w, `{"message":"no sandbox"}`, http.StatusNotFound)
			return
		}
		if op == "" && r.Method == http.MethodDelete {
			f.finishCommits(sb.Name)
		}
		switch {
		case op == "" && r.Method == http.MethodGet:
			if next := f.settle[sb.ID]; len(next) > 0 {
				f.settle[sb.ID] = next[1:]
				if next[0] == "" {
					delete(f.sandboxes, sb.ID)
					http.Error(w, `{"message":"no sandbox"}`, http.StatusNotFound)
					return
				}
				sb.State = next[0]
			}
		case op == "" && r.Method == http.MethodDelete && f.asyncDelete:
			sb.State = "destroying"
			if f.settle == nil {
				f.settle = map[string][]string{}
			}
			f.settle[sb.ID] = []string{"destroying", ""}
		case op == "" && r.Method == http.MethodDelete:
			if f.listLag > 0 {
				if f.ghosts == nil {
					f.ghosts = map[string]*ghost{}
				}
				f.ghosts[sb.ID] = &ghost{sb: *sb, left: f.listLag}
			}
			delete(f.sandboxes, sb.ID)
			if f.guests != nil {
				f.guests.gone(sb.ID)
			}
		case op == "snapshot" && r.Method == http.MethodPost:
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, s := range f.snaps {
				if s.Name == body.Name {
					http.Error(w, `{"message":"snapshot name taken"}`, http.StatusConflict)
					return
				}
			}
			f.next++
			s := &snapshot{ID: "snap" + strconv.Itoa(f.next), Name: body.Name, State: "pending", Class: sb.Class, CPU: sb.CPU, MemoryGiB: sb.MemoryGiB}
			if f.guests != nil {
				if err := os.CopyFS(f.guests.snapRoot(s.ID), os.DirFS(f.guests.root(sb.ID))); err != nil {
					http.Error(w, `{"message":"`+err.Error()+`"}`, http.StatusInternalServerError)
					return
				}
			}
			if f.snaps == nil {
				f.snaps, f.pending = map[string]*snapshot{}, map[string]bool{}
			}
			f.snaps[s.ID], f.pending[s.ID] = s, true
		case op == "start" && (sb.State == "starting" || sb.State == "resuming"):
			// An assumption: Daytona's documents don't say how a start
			// while one is under way is answered.
			http.Error(w, `{"message":"sandbox is already starting"}`, http.StatusBadRequest)
			return
		case op == "start":
			sb.State = stateStarted
		case op == "stop" && sb.State == stateStopped:
			http.Error(w, `{"message":"sandbox is not started"}`, http.StatusBadRequest)
			return
		case op == "stop":
			sb.State = stateStopped
			if f.guests != nil {
				f.guests.stopped(sb.ID)
			}
		default:
			http.NotFound(w, r)
			return
		}
		f.json(w, sb)
	}
}

func (f *fakeAPI) find(ref string) *sandbox {
	for _, sb := range f.sandboxes {
		if sb.ID == ref {
			return sb
		}
		if sb.Name == ref {
			// As Daytona's lookup by name lagged a create.
			if f.nameLag[sb.ID] > 0 {
				f.nameLag[sb.ID]--
				return nil
			}
			return sb
		}
	}
	return nil
}

func (f *fakeAPI) toolbox(w http.ResponseWriter, r *http.Request, id, op string) {
	if f.sandboxes[id] == nil {
		http.Error(w, `{"error":"no sandbox"}`, http.StatusNotFound)
		return
	}
	switch {
	case op == "/process/session" && r.Method == http.MethodPost:
		w.WriteHeader(http.StatusCreated)
	case strings.HasSuffix(op, "/exec"):
		var body struct {
			Command string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.commands = append(f.commands, body.Command)
		f.json(w, map[string]string{"cmdId": strconv.Itoa(len(f.commands) - 1)})
	case strings.Contains(op, "/command/"):
		_, rest, _ := strings.Cut(op, "/command/")
		n, logs := strings.CutSuffix(rest, "/logs")
		if logs && r.URL.Query().Get("follow") == "true" {
			// A scripted command has no stream: the driver makes its
			// output whole from the logs, as when a stream never opens.
			http.Error(w, `{"error":"no stream"}`, http.StatusNotFound)
			return
		}
		i, _ := strconv.Atoi(n)
		out, errOut, code := "", "", 0
		if f.exec != nil {
			out, errOut, code = f.exec(f.commands[i])
		}
		if logs {
			f.writeLogs(w, r, out, errOut)
			return
		}
		f.json(w, map[string]any{"id": n, "exitCode": code})
	case strings.HasPrefix(op, "/process/session/") && r.Method == http.MethodDelete:
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAPI) json(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		f.t.Error(err)
	}
}

func TestLifecycle(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", CPUs: 2, Memory: 3<<30 + 1})
	if err != nil {
		t.Fatal(err)
	}
	// A size is ignored (no Definition.Sizes): the sandbox is its
	// snapshot's size, and the create sends none, which Daytona refuses.
	if inst.Name != "a" || inst.Pool != "p" || inst.CPUs != 1 || inst.Memory != 1<<30 {
		t.Fatalf("created %+v", inst)
	}
	if sent := f.creates[0]; sent["cpu"] != nil || sent["memory"] != nil || sent["disk"] != nil {
		t.Fatalf("the create sent a size: %v", sent)
	}
	if sb := f.sandboxes[inst.ID]; sb.Name != "dvm-p--a" || sb.Target != "us" {
		t.Fatalf("sandbox %+v", sb)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Fatalf("a create not asked to start: %s, %v", state, err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a second create of a name: %v", err)
	}
	if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach to a stopped VM: %v", err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := d.State(ctx, inst); state != machine.StateRunning {
		t.Fatalf("started, the VM is %s", state)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the machine never read as stopped")
	}
	list, err := d.Instances(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "a" {
		t.Fatalf("instances %v, %v", list, err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a destroyed VM: %v", err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatalf("a second destroy: %v", err)
	}
}

func TestOtherPoolsAreNotListed(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	other := f.driver(t)
	other.pool = "q"
	if list, err := other.Instances(ctx); err != nil || len(list) != 0 {
		t.Fatalf("another pool lists %v, %v", list, err)
	}
	if _, err := other.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("another pool finds %v", err)
	}
}

func TestCreateRefusesWhatItDoesNotDo(t *testing.T) {
	d := newFake(t).driver(t)
	for _, spec := range []machine.InstanceSpec{
		{Name: "a", From: &machine.Instance{Name: "b", Pool: "another"}},
		{Name: "a", Bare: true},
		{Name: "a", Networks: []string{"n"}},
		{Name: "a", Egress: &machine.Egress{}},
		{Name: "a", Data: &machine.DataVolume{}},
		{Name: "a", Forwards: []machine.Forward{{Port: 1, Socket: "/s"}}},
	} {
		if _, err := d.Create(context.Background(), spec); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%+v: %v", spec, err)
		}
	}
	// A VM from a committed one that isn't there: nothing is made.
	if _, err := d.Create(context.Background(), machine.InstanceSpec{Name: "a", From: &machine.Instance{Name: "b"}}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a VM from a committed VM that isn't there: %v, want ErrNotFound", err)
	}
	// A base of another class (a Linux VM): the sandbox Daytona made is
	// deleted.
	f := newFake(t)
	d = f.driver(t)
	d.base = "linux-vm-snapshot"
	if _, err := d.Create(context.Background(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), `"linux-vm"`) {
		t.Errorf("a fresh VM of a Linux VM snapshot: %v, want ErrUnsupported naming the class", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sandboxes) != 0 {
		t.Errorf("refused creates left %d sandboxes", len(f.sandboxes))
	}
}

func TestExecAndInfo(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.exec = func(line string) (string, string, int) {
		if strings.Contains(line, "uname -m; hostname") {
			return "x86_64\nbox\n", "", 0
		}
		return "out", "err", 3
	}
	var stdout, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"echo", "it's"}, Env: []string{"K=V"}, Dir: "/w", User: "u"}, nil, &stdout, &stderr)
	if err != nil || code != 3 || stdout.String() != "out" || stderr.String() != "err" {
		t.Fatalf("exec: %d %q %q %v", code, stdout.String(), stderr.String(), err)
	}
	want := `'sudo' '-n' '-H' '-u' 'u' '--' 'env' '-C' '/w' '--' 'K=V' 'echo' 'it'\''s' <'/dev/null'`
	if got := f.commands[0]; got != want {
		t.Fatalf("command line %s, want %s", got, want)
	}
	info, err := m.Info(ctx)
	if err != nil || info.Arch != "amd64" || info.Hostname != "box" {
		t.Fatalf("info %+v, %v", info, err)
	}
}

func TestKeyGoesToNoOtherToolbox(t *testing.T) {
	f := newFake(t)
	f.toolboxURL = "https://toolbox.example.com/toolbox"
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}}); err == nil || !strings.Contains(err.Error(), "the key is not sent there") {
		t.Fatalf("a toolbox on another host: %v", err)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	f.status = http.StatusServiceUnavailable
	if err := d.Check(ctx); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("a 503: %v", err)
	}
	f.status = 0
	d.api.keys = machine.StaticKey(machine.Key{Driver: "daytona", Secret: "wrong"})
	if err := d.Check(ctx); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("a refused key: %v", err)
	}
	d.api.keys = nil
	if err := d.Check(ctx); !errors.Is(err, errNoKey) {
		t.Fatalf("no key: %v", err)
	}
}

func TestConfig(t *testing.T) {
	if err := Validate(nil); err == nil || !strings.Contains(err.Error(), "region is required") {
		t.Fatalf("no region: %v", err)
	}
	if err := Validate(json.RawMessage(`{"region":"us","baseUrl":"http://example.com"}`)); err == nil {
		t.Fatal("a key sent over plain HTTP to another host")
	}
	if err := Validate(json.RawMessage(`{"region":"eu"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestKillAStoppedVM(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatalf("a second kill, which Daytona refuses: %v", err)
	}
}

// TestASandboxInErrorIsTheMachinesError: a machine whose sandbox Daytona
// reports in its error state is done, with the reason as its error; one
// resizing is not done.
func TestASandboxInErrorIsTheMachinesError(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sandboxes[inst.ID].State = "resizing"
	f.mu.Unlock()
	select {
	case <-m.Done():
		t.Fatal("a resizing sandbox ended its machine")
	case <-time.After(50 * time.Millisecond):
	}
	f.mu.Lock()
	f.sandboxes[inst.ID].State, f.sandboxes[inst.ID].ErrorReason = stateError, "disk full"
	f.mu.Unlock()
	select {
	case <-m.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a sandbox in error never ended its machine")
	}
	if err := m.Err(); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Err() = %v, want the error reason", err)
	}
}

// TestLogsInPlainTextFail: the driver names its toolbox version, so the
// fake answers its logs as JSON; a toolbox that answers plain text anyway,
// as Daytona's does to a client that names none, fails the exec rather
// than give merged output as stdout.
func TestLogsInPlainTextFail(t *testing.T) {
	f := newFake(t)
	f.exec = func(string) (string, string, int) { return "out", "err", 0 }
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, &stdout, &stderr); err != nil || code != 0 || stdout.String() != "out" || stderr.String() != "err" {
		t.Fatalf("exec: %d %q %q %v", code, stdout.String(), stderr.String(), err)
	}
	f.mu.Lock()
	f.plainLogs = true
	f.mu.Unlock()
	if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "not JSON") {
		t.Fatalf("logs in plain text: %v", err)
	}
}

// TestListingReadsEveryPage: Instances reads the listing to its last page,
// lists a VM whose sandbox is in error (which Daytona leaves out unless
// asked), and fails on a cursor that comes back rather than loop.
func TestListingReadsEveryPage(t *testing.T) {
	f := newFake(t)
	f.page = 2
	d := f.driver(t)
	ctx := context.Background()
	var want []string
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if _, err := d.Create(ctx, machine.InstanceSpec{Name: name}); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
	}
	f.mu.Lock()
	for _, sb := range f.sandboxes {
		if sb.Name == d.sandboxName("c") {
			sb.State, sb.ErrorReason = stateError, "disk full"
		}
	}
	f.mu.Unlock()
	listed, err := d.Instances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, inst := range listed {
		got = append(got, inst.Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}

	f.repeatCursor = true
	if listed, err := d.Instances(ctx); err == nil {
		t.Fatalf("a cursor that came back listed %d VMs and no error", len(listed))
	}
}

// TestOutputOverTheAnswerCapIsWhole: a command's logs are not held to the
// cap on Daytona's other answers (maxBody), so output past it is made whole
// rather than fail once it was all given.
func TestOutputOverTheAnswerCapIsWhole(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("0123456789abcdef", (maxBody+1<<20)/16)
	f.exec = func(string) (string, string, int) { return big, "", 0 }
	var stdout bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"cat", "big.log"}}, nil, &stdout, io.Discard)
	if err != nil || code != 0 || stdout.Len() != len(big) || stdout.String() != big {
		t.Fatalf("exit %d %v, %d bytes of stdout, want %d", code, err, stdout.Len(), len(big))
	}
}

// TestAFailedCreateLeavesNothing: Daytona deletes a sandbox in the
// background, so a create that fails after its sandbox was made waits for it
// to go: nothing is listed after, and the name can be made again at once.
func TestAFailedCreateLeavesNothing(t *testing.T) {
	f := newFake(t)
	f.asyncDelete = true
	d := f.driver(t)
	ctx := context.Background()
	d.base = "linux-vm-snapshot"
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a create of a Linux VM: %v, want ErrUnsupported", err)
	}
	if listed, err := d.Instances(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("a failed create left %+v listed: %v", listed, err)
	}
	d.base = ""
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); err != nil {
		t.Fatalf("the name of a failed create, made again: %v", err)
	}
}

// TestStartWaitsForAStartUnderWay: a VM whose sandbox is already starting
// is waited for, not asked to start again.
func TestStartWaitsForAStartUnderWay(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sandboxes[inst.ID].State = "starting"
	f.settle = map[string][]string{inst.ID: {"starting", "starting", stateStarted}}
	f.mu.Unlock()
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatalf("start of a VM already starting: %v", err)
	}
}

// TestASandboxIsMadeToKeepItsPower: Daytona stops, pauses, or deletes an
// idle sandbox by default (a Linux VM pauses after 60 minutes when neither
// interval is given), and a VM's power is its caller's, so every create
// turns all three off, by name.
func TestASandboxIsMadeToKeepItsPower(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	if _, err := d.Create(context.Background(), machine.InstanceSpec{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	want := map[string]any{"autoStopInterval": 0.0, "autoPauseInterval": 0.0, "autoDeleteInterval": -1.0, "public": false}
	for k, v := range want {
		if got, ok := f.creates[0][k]; !ok || got != v {
			t.Errorf("create sent %s = %v (sent: %v), want %v", k, got, ok, v)
		}
	}
}

// TestStatusErrors: a refused key is ErrUnauthorized, but a guest file the
// toolbox can't open (its 403, as Daytona answered a copy out) is a
// permission error, not a refused key.
func TestStatusErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
		want   error
	}{
		{http.StatusUnauthorized, "Unauthorized", machine.ErrUnauthorized},
		{http.StatusForbidden, "Forbidden", machine.ErrUnauthorized},
		{http.StatusForbidden, "open /var/tmp/dvm-copy-ab.tar: permission denied", fs.ErrPermission},
		{http.StatusServiceUnavailable, "down", machine.ErrUnavailable},
	} {
		err := statusError(&apiError{Status: c.status, Message: c.msg})
		if !errors.Is(err, c.want) {
			t.Errorf("%d %q: %v, want %v", c.status, c.msg, err, c.want)
		}
		if errors.Is(c.want, fs.ErrPermission) && errors.Is(err, machine.ErrUnauthorized) {
			t.Errorf("%d %q reads as a refused key: %v", c.status, c.msg, err)
		}
	}
}

// TestDestroyWaitsForTheListing: Daytona's listing still showed a deleted
// sandbox half a second after it read 404 by its ID, so Destroy returns
// only once the listing no longer shows it, and no VM is listed after.
func TestDestroyWaitsForTheListing(t *testing.T) {
	f := newFake(t)
	f.listLag = 3
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if listed, err := d.Instances(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("listed after Destroy: %+v, %v", listed, err)
	}
}

// snapshotsAPI is GET /api/snapshots (a page of those whose name holds
// name, as Daytona's filter matches anywhere), and DELETE
// /api/snapshots/{id}.
func (f *fakeAPI) snapshotsAPI(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "" && r.Method == http.MethodGet:
		q := r.URL.Query()
		items := []snapshot{}
		for id, s := range f.snaps {
			if !strings.Contains(s.Name, q.Get("name")) {
				continue
			}
			if f.pending[id] {
				delete(f.pending, id) // active from the next listing on
			} else {
				s.State = snapshotActive
			}
			items = append(items, *s)
		}
		slices.SortFunc(items, func(a, b snapshot) int { return strings.Compare(a.Name, b.Name) })
		limit, _ := strconv.Atoi(q.Get("limit"))
		page, _ := strconv.Atoi(q.Get("page"))
		limit, page = max(limit, 1), max(page, 1)
		pages := max(1, (len(items)+limit-1)/limit)
		from := min((page-1)*limit, len(items))
		f.json(w, map[string]any{"items": items[from:min(from+limit, len(items))], "total": len(items), "page": page, "totalPages": pages})
	case strings.HasPrefix(rest, "/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(rest, "/")
		if f.snaps[id] == nil {
			http.Error(w, `{"message":"no snapshot"}`, http.StatusNotFound)
			return
		}
		delete(f.snaps, id)
		if f.guests != nil {
			_ = os.RemoveAll(f.guests.snapRoot(id))
		}
		f.json(w, map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

// TestCommit: a stopped VM commits to a snapshot of its name, and its
// sandbox goes; a running one is refused; a committed VM reads stopped,
// attaches as not running, refuses a start, makes VMs that say so, and is
// destroyed with its snapshot.
func TestCommit(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(ctx, inst); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("commit of a running VM: %v, want refused", err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	left := len(f.sandboxes)
	f.mu.Unlock()
	if committed.Name != "a" || committed.ID == inst.ID || left != 0 {
		t.Fatalf("committed %+v, %d sandboxes left: want the snapshot, and the sandbox gone", committed, left)
	}
	if state, err := d.State(ctx, committed); err != nil || state != machine.StateStopped {
		t.Fatalf("state of a committed VM: %s, %v", state, err)
	}
	if _, err := d.Attach(ctx, committed); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach to a committed VM: %v, want ErrNotRunning", err)
	}
	if _, err := d.Start(ctx, committed, machine.BootOptions{}); !errors.Is(err, machine.ErrCommitted) {
		t.Fatalf("start of a committed VM: %v, want ErrCommitted", err)
	}
	copied, err := d.Create(ctx, machine.InstanceSpec{Name: "b", From: &committed})
	if err != nil || copied.From != "a" {
		t.Fatalf("a VM from the committed one: %+v, %v", copied, err)
	}
	if err := d.Destroy(ctx, committed); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	snaps := len(f.snaps)
	f.mu.Unlock()
	if snaps != 0 {
		t.Fatalf("a destroyed committed VM left %d snapshots", snaps)
	}
	if got, err := d.Instance(ctx, "b"); err != nil || got.From != "a" {
		t.Fatalf("the copy, once its source is destroyed: %+v, %v", got, err)
	}
}

// TestAVMIsFoundByItsIDRightAfterItsCreate: Daytona read a sandbox just
// made as not found by its name, so a VM made started and attached at once
// is found by its ID.
func TestAVMIsFoundByItsIDRightAfterItsCreate(t *testing.T) {
	f := newFake(t)
	f.lagNames = 3
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Attach(ctx, inst); err != nil {
		t.Fatalf("attach right after the create: %v", err)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("state right after the create: %s, %v", state, err)
	}
}

// TestACommitInFlightGoesWithItsVM: a snapshot of the VM's name that wasn't
// active when the VM was destroyed is its own commit in flight, and goes
// with it, even if it turns active meanwhile; a commit tried again after
// one that failed takes the name back.
func TestACommitInFlightGoesWithItsVM(t *testing.T) {
	f := newFake(t)
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// A commit given up: its snapshot is pending, and turns active at the
	// next listing, as Daytona finishes it.
	f.mu.Lock()
	f.next++
	f.snaps = map[string]*snapshot{"snapx": {ID: "snapx", Name: "dvm-p--a", State: "pending", Class: classContainer}}
	f.pending = map[string]bool{"snapx": true}
	f.mu.Unlock()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	left := len(f.snaps)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("destroying a VM left %d snapshots of its commit in flight", left)
	}
	if listed, err := d.Instances(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("listed after the destroy: %+v, %v", listed, err)
	}
	// A commit tried again over a failed one's snapshot.
	inst, err = d.Create(ctx, machine.InstanceSpec{Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.snaps["snapy"] = &snapshot{ID: "snapy", Name: "dvm-p--b", State: "error", Class: classContainer}
	f.mu.Unlock()
	committed, err := d.Commit(ctx, inst)
	if err != nil || committed.ID == "snapy" {
		t.Fatalf("a commit over a failed one's snapshot: %+v, %v", committed, err)
	}
}

// finishCommits makes a pending snapshot of name active, as Daytona may
// finish a commit while its sandbox is deleted.
func (f *fakeAPI) finishCommits(name string) {
	for id, s := range f.snaps {
		if s.Name == name && f.pending[id] {
			delete(f.pending, id)
			s.State = snapshotActive
		}
	}
}
