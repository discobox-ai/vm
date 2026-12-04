package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("daytona: no key: set %s to an API key from the Daytona dashboard", APIKeyEnv)

// api is Daytona's API over REST, as its OpenAPI documents give it: the
// control plane at base, and each sandbox's toolbox at the proxy URL Daytona
// reports for it. It asks keys for the key on every call.
type api struct {
	base string
	// toolboxProxy is the one toolbox proxy URL the key is sent below: Daytona's
	// where no baseUrl is configured, else baseUrl's /toolbox, whatever
	// baseUrl names (the definition's toolbox send says the same).
	toolboxProxy string
	keys         machine.KeySource
	http         *http.Client
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base, proxy := defaultBaseURL, "https://"+toolboxHost+"/toolbox"
	if cfg.BaseURL != "" {
		base = strings.TrimRight(cfg.BaseURL, "/")
		proxy = base + "/toolbox"
	}
	// No client-wide Timeout: it would cut a long upload or download off.
	// A JSON call is bounded by callTimeout instead, and a stream by its
	// caller's context.
	return &api{base: base, toolboxProxy: proxy, keys: keys, http: &http.Client{Transport: transport}}
}

// toolboxVersion is the release of Daytona's toolbox this client is written
// against (its last public source, v0.190.0), sent as X-Daytona-SDK-Version
// on every toolbox call. The toolbox answers a command's logs as JSON with
// stdout and stderr apart only to a client of 0.167.0 or later; to one that
// names no version it answers plain text, the two merged.
const toolboxVersion = "0.190.0"

// callTimeout bounds each JSON call, answer included.
const callTimeout = 2 * time.Minute

// apiError is an error Daytona answered with.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("daytona: %s (%d)", e.Message, e.Status) }

func statusOf(err error) int {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status
	}
	return 0
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

func isConflict(err error) bool { return statusOf(err) == http.StatusConflict }

// unavailable reports an HTTP status that says Daytona, or its gateway,
// could not serve the request for now: machine.ErrUnavailable.
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// call is a control plane call: in sent as JSON (none when nil), the answer
// decoded into out (skipped when nil).
func (a *api) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	resp, err := a.send(ctx, method, a.base+"/api"+path, query, body, contentType, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeBody(resp, out)
}

// toolbox is a call to sb's toolbox, its in-guest API, at the proxy URL
// Daytona reports for it. The key goes only to Daytona's toolbox host, or to
// baseUrl's host for a test: never to a host an answer names otherwise.
func (a *api) toolbox(ctx context.Context, sb sandbox, method, path string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	base, err := a.toolboxBase(sb)
	if err != nil {
		return nil, err
	}
	return a.send(ctx, method, base+path, query, body, contentType, http.Header{"X-Daytona-Sdk-Version": {toolboxVersion}})
}

// toolboxJSON is toolbox with a JSON body and answer.
func (a *api) toolboxJSON(ctx context.Context, sb sandbox, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	resp, err := a.toolbox(ctx, sb, method, path, nil, body, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeBody(resp, out)
}

// toolboxBase is sb's toolbox URL, {toolboxProxyUrl}/{id}. The proxy URL
// must be the one the definition's toolbox send names: Daytona's toolbox
// proxy, or baseUrl's /toolbox wherever baseUrl is set, even to Daytona's
// own URL. Any other is refused, since the key would go there.
func (a *api) toolboxBase(sb sandbox) (string, error) {
	want := a.toolboxProxy
	proxy := strings.TrimRight(sb.ToolboxProxyURL, "/")
	if proxy == "" {
		return "", fmt.Errorf("daytona: sandbox %s reports no toolbox URL", sb.ID)
	}
	if proxy != want {
		return "", fmt.Errorf("daytona: sandbox %s reports its toolbox at %s, not %s: the key is not sent there", sb.ID, proxy, want)
	}
	return proxy + "/" + url.PathEscape(sb.ID), nil
}

// send makes one request with the key as its bearer. An answer of 300 or
// over is an error: a 401 or 403 is machine.ErrUnauthorized, and a 502, 503
// or 504 machine.ErrUnavailable.
func (a *api) send(ctx context.Context, method, u string, query url.Values, body io.Reader, contentType string, header http.Header) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona %s %s", method, u) }()
	bearer, err := a.bearer(ctx)
	if err != nil {
		return nil, err
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", bearer)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err = a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("daytona: %s %s: %w", method, req.URL.Path, err)
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return nil, statusError(&apiError{Status: resp.StatusCode, Message: errorMessage(raw, resp.Status)})
}

// statusError is the error an answer of 300 or over is: a 401 or 403 is
// machine.ErrUnauthorized, but a 403 the toolbox gives a guest file it
// can't open ("...: permission denied", seen on Daytona), which is
// fs.ErrPermission; a 502, 503 or 504 is machine.ErrUnavailable.
func statusError(ae *apiError) error {
	switch {
	case ae.Status == http.StatusForbidden && strings.HasSuffix(ae.Message, "permission denied"):
		return fmt.Errorf("%w: %w", fs.ErrPermission, ae)
	case ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden:
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case unavailable(ae.Status):
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return ae
}

// bearer is the Authorization header's value: the key keys answers now.
func (a *api) bearer(ctx context.Context) (string, error) {
	if a.keys == nil {
		return "", errNoKey
	}
	key, err := a.keys(ctx)
	if err != nil {
		return "", err
	}
	if key.Secret == "" {
		return "", errNoKey
	}
	return "Bearer " + key.Secret, nil
}

// errorMessage is the message of an error body, which Daytona's API gives as
// {"message": "..."} (or a list of them) and its toolbox as {"error": "..."};
// else the body, or else the status.
func errorMessage(raw []byte, status string) string {
	var body struct {
		Message json.RawMessage `json:"message"`
		Error   string          `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil {
		var msg string
		if json.Unmarshal(body.Message, &msg) == nil && msg != "" {
			return msg
		}
		var msgs []string
		if json.Unmarshal(body.Message, &msgs) == nil && len(msgs) > 0 {
			return strings.Join(msgs, "; ")
		}
		if body.Error != "" {
			return body.Error
		}
	}
	if msg := strings.TrimSpace(string(raw)); msg != "" {
		return msg
	}
	return status
}

// maxBody is the most of an answer decodeBody reads. A command's logs are
// not held to it (logs).
const maxBody = 16 << 20

func decodeBody(resp *http.Response, out any) error {
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBody {
		return fmt.Errorf("daytona: %s %s answered more than %d MiB", resp.Request.Method, resp.Request.URL.Path, maxBody>>20)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// sandbox is a sandbox as Daytona reports it (Sandbox, SandboxListItem),
// with the fields the driver reads.
type sandbox struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	State           string            `json:"state"`
	Snapshot        string            `json:"snapshot"`
	Class           string            `json:"sandboxClass"`
	Target          string            `json:"target"`
	CPU             int               `json:"cpu"`
	MemoryGiB       uint64            `json:"memory"`
	Labels          map[string]string `json:"labels"`
	CreatedAt       time.Time         `json:"createdAt"`
	ErrorReason     string            `json:"errorReason"`
	ToolboxProxyURL string            `json:"toolboxProxyUrl"`
}

// createSandbox is the body of POST /api/sandbox (CreateSandbox).
type createSandbox struct {
	Name     string            `json:"name"`
	Snapshot string            `json:"snapshot,omitempty"`
	Labels   map[string]string `json:"labels"`
	Target   string            `json:"target"`
	// No cpu, memory, or disk: Daytona refuses resources on a create from
	// a snapshot ("Cannot specify Sandbox resources when using a
	// snapshot", seen Dec 4, 2026), and every create is from one. The
	// snapshot fixes the size.
	// AutoStopInterval is always sent, 0: Daytona stops a sandbox idle for
	// 15 minutes by default, and a VM's power is its caller's.
	AutoStopInterval int `json:"autoStopInterval"`
	// AutoPauseInterval is always sent, 0: Daytona pauses a Linux VM idle
	// for 60 minutes when neither interval is given (CreateSandbox in its
	// OpenAPI document), and a VM's power is its caller's.
	AutoPauseInterval int `json:"autoPauseInterval"`
	// AutoDeleteInterval is always sent, -1: a stopped VM is never deleted
	// behind its caller's back.
	AutoDeleteInterval int `json:"autoDeleteInterval"`
	// Public is always sent, false: a preview URL answers only a token.
	Public bool `json:"public"`
}

// Sandbox states the driver reads (SandboxState).
const (
	stateStarted   = "started"
	stateStopped   = "stopped"
	statePaused    = "paused"
	statePausing   = "pausing"
	stateArchived  = "archived"
	stateDestroyed = "destroyed"
	stateError     = "error"
)

// classContainer is the one sandbox class a VM is (SandboxClass; ADR
// 26-12-03-271 §1).
const classContainer = "container"

func (a *api) createSandbox(ctx context.Context, body createSandbox) (sandbox, error) {
	var sb sandbox
	err := a.call(ctx, http.MethodPost, "/sandbox", nil, body, &sb)
	return sb, err
}

// sandbox is GET /api/sandbox/{idOrName}.
func (a *api) sandbox(ctx context.Context, idOrName string) (sandbox, error) {
	var sb sandbox
	err := a.call(ctx, http.MethodGet, "/sandbox/"+url.PathEscape(idOrName), nil, nil, &sb)
	return sb, err
}

// sandboxes lists every sandbox whose labels include labels, every page of
// them (GET /api/sandbox, listSandboxes: {items, nextCursor}, by cursor and
// limit). It asks for errored sandboxes too, which Daytona leaves out by
// default (includeErroredDeleted): a VM whose sandbox failed is still the
// pool's, and only a listing that shows it lets it be removed. A cursor
// that comes back again fails the listing rather than read it forever.
func (a *api) sandboxes(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	filter, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	var all []sandbox
	seen := map[string]bool{}
	cursor := ""
	for {
		query := url.Values{"labels": {string(filter)}, "limit": {"200"}, "includeErroredDeleted": {"true"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			Items      []sandbox `json:"items"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := a.call(ctx, http.MethodGet, "/sandbox", query, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == "" || len(page.Items) == 0 {
			return all, nil
		}
		if seen[page.NextCursor] {
			return nil, fmt.Errorf("daytona: listing sandboxes: cursor %q came back again", page.NextCursor)
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
}

// snapshot is a Daytona snapshot (SnapshotDto): a committed VM's, named
// dvm-<pool>--<name> as its sandbox was.
type snapshot struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Class       string    `json:"sandboxClass"`
	CPU         int       `json:"cpu"`
	MemoryGiB   uint64    `json:"mem"`
	CreatedAt   time.Time `json:"createdAt"`
	ErrorReason string    `json:"errorReason"`
}

// The states of a snapshot the driver reads (SnapshotState).
const (
	snapshotActive   = "active"
	snapshotRemoving = "removing"
)

// snapshotSandbox asks Daytona to snapshot the sandbox under name
// (POST /api/sandbox/{id}/snapshot), which it does in the background.
func (a *api) snapshotSandbox(ctx context.Context, id, name string) error {
	return a.call(ctx, http.MethodPost, "/sandbox/"+url.PathEscape(id)+"/snapshot", nil, map[string]any{"name": name, "includeMemory": false}, nil)
}

// snapshots lists the organization's snapshots whose name starts with
// prefix (GET /api/snapshots, every page). Daytona's name filter matches
// anywhere in the name, so the prefix is checked here.
func (a *api) snapshots(ctx context.Context, prefix string) ([]snapshot, error) {
	var all []snapshot
	for page := 1; ; page++ {
		var answer struct {
			Items      []snapshot `json:"items"`
			TotalPages int        `json:"totalPages"`
		}
		query := url.Values{"name": {prefix}, "limit": {"100"}, "page": {strconv.Itoa(page)}}
		if err := a.call(ctx, http.MethodGet, "/snapshots", query, nil, &answer); err != nil {
			return nil, err
		}
		for _, s := range answer.Items {
			if strings.HasPrefix(s.Name, prefix) {
				all = append(all, s)
			}
		}
		if page >= answer.TotalPages || len(answer.Items) == 0 {
			return all, nil
		}
		if page >= 1000 {
			return nil, fmt.Errorf("daytona: listing snapshots: more than %d pages", page)
		}
	}
}

// snapshotNamed is the snapshot of exactly name, or found false.
func (a *api) snapshotNamed(ctx context.Context, name string) (snapshot, bool, error) {
	all, err := a.snapshots(ctx, name)
	if err != nil {
		return snapshot{}, false, err
	}
	for _, s := range all {
		if s.Name == name {
			return s, true, nil
		}
	}
	return snapshot{}, false, nil
}

func (a *api) deleteSnapshot(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodDelete, "/snapshots/"+url.PathEscape(id), nil, nil, nil)
}

// listed reports whether the listing still has the sandbox of id, other
// than as destroyed. Daytona's listing lags its reads: a deleted sandbox
// read 404 by its ID, and was listed half a second later (seen Dec 4,
// 2026). The id filter matches a prefix, so the ID is compared whole.
func (a *api) listed(ctx context.Context, id string) (bool, error) {
	query := url.Values{"id": {id}, "limit": {"200"}, "includeErroredDeleted": {"true"}}
	var page struct {
		Items []sandbox `json:"items"`
	}
	if err := a.call(ctx, http.MethodGet, "/sandbox", query, nil, &page); err != nil {
		return false, err
	}
	for _, sb := range page.Items {
		if sb.ID == id && sb.State != stateDestroyed {
			return true, nil
		}
	}
	return false, nil
}

func (a *api) start(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandbox/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// stop asks Daytona to stop the sandbox: SIGKILL where force, else SIGTERM.
func (a *api) stop(ctx context.Context, id string, force bool) error {
	var query url.Values
	if force {
		query = url.Values{"force": {"true"}}
	}
	return a.call(ctx, http.MethodPost, "/sandbox/"+url.PathEscape(id)+"/stop", query, nil, nil)
}

func (a *api) deleteSandbox(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodDelete, "/sandbox/"+url.PathEscape(id), nil, nil, nil)
}

// sessionExec is the answer to POST /process/session/{id}/exec
// (SessionExecuteResponse).
type sessionExec struct {
	CmdID string `json:"cmdId"`
}

// sessionCommand is a session's command (Command): ExitCode is nil while it
// runs.
type sessionCommand struct {
	ID       string `json:"id"`
	ExitCode *int   `json:"exitCode"`
}

// commandLogs is a command's output (SessionCommandLogsResponse).
type commandLogs struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func (a *api) createSession(ctx context.Context, sb sandbox, id string) error {
	return a.toolboxJSON(ctx, sb, http.MethodPost, "/process/session", map[string]string{"sessionId": id}, nil)
}

func (a *api) deleteSession(ctx context.Context, sb sandbox, id string) error {
	return a.toolboxJSON(ctx, sb, http.MethodDelete, "/process/session/"+url.PathEscape(id), nil, nil)
}

// execAsync starts line in the session, returning before it ends.
func (a *api) execAsync(ctx context.Context, sb sandbox, session, line string) (string, error) {
	var out sessionExec
	err := a.toolboxJSON(ctx, sb, http.MethodPost, "/process/session/"+url.PathEscape(session)+"/exec",
		map[string]any{"command": line, "runAsync": true}, &out)
	if err == nil && out.CmdID == "" {
		err = fmt.Errorf("daytona: sandbox %s: the toolbox started a command and named none", sb.ID)
	}
	return out.CmdID, err
}

func (a *api) command(ctx context.Context, sb sandbox, session, id string) (sessionCommand, error) {
	var out sessionCommand
	err := a.toolboxJSON(ctx, sb, http.MethodGet, "/process/session/"+url.PathEscape(session)+"/command/"+url.PathEscape(id), nil, &out)
	return out, err
}

// logs is a command's output, stdout and stderr apart. An answer in plain
// text, which the toolbox gives a client older than toolboxVersion says, is
// an error, not output: stdout and stderr would be merged.
func (a *api) logs(ctx context.Context, sb sandbox, session, id string) (commandLogs, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := a.toolbox(ctx, sb, http.MethodGet, "/process/session/"+url.PathEscape(session)+"/command/"+url.PathEscape(id)+"/logs", nil, nil, "")
	if err != nil {
		return commandLogs{}, err
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return commandLogs{}, fmt.Errorf("daytona: sandbox %s: the toolbox answered a command's logs as %q, not JSON: stdout and stderr can't be told apart", sb.ID, ct)
	}
	// Not held to maxBody: the logs are the command's whole output, which
	// its caller asked for, and a cap would fail an exec whose output was
	// all streamed already.
	var out commandLogs
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// upload writes r to the guest file path (POST /files/upload-v2), creating
// its directory.
func (a *api) upload(ctx context.Context, sb sandbox, path string, r io.Reader) error {
	body, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	go func() {
		part, err := form.CreateFormFile("file", "upload")
		if err == nil {
			_, err = io.Copy(part, r)
		}
		if err == nil {
			err = form.Close()
		}
		writer.CloseWithError(err)
	}()
	resp, err := a.toolbox(ctx, sb, http.MethodPost, "/files/upload-v2", url.Values{"path": {path}}, body, form.FormDataContentType())
	_ = body.Close()
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeBody(resp, nil)
}

// download reads the guest file path (GET /files/download).
func (a *api) download(ctx context.Context, sb sandbox, path string) (io.ReadCloser, error) {
	resp, err := a.toolbox(ctx, sb, http.MethodGet, "/files/download", url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// follow streams a running command's output to stdout and stderr as the
// toolbox writes it (GET .../logs?follow=true, a WebSocket), until the
// stream ends or ctx does. Each binary message is the command's log as
// written: stdout and stderr each start with a marker (stdoutMarker,
// stderrMarker), and a marker may be split across messages. It returns
// when the stream ends, nil on a normal close.
func (a *api) follow(ctx context.Context, sb sandbox, session, id string, stdout, stderr io.Writer) error {
	base, err := a.toolboxBase(sb)
	if err != nil {
		return err
	}
	bearer, err := a.bearer(ctx)
	if err != nil {
		return err
	}
	u := base + "/process/session/" + url.PathEscape(session) + "/command/" + url.PathEscape(id) + "/logs?follow=true"
	conn, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: a.http.Transport},
		HTTPHeader: http.Header{"Authorization": {bearer}, "X-Daytona-Sdk-Version": {toolboxVersion}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("daytona: sandbox %s: follow a command's output: %w", sb.ID, err)
	}
	defer conn.CloseNow() //nolint:errcheck // the stream is done with either way
	conn.SetReadLimit(1 << 20)
	d := demux{stdout: stdout, stderr: stderr}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				return d.flush()
			}
			return err
		}
		if err := d.write(data); err != nil {
			return err
		}
	}
}

// The markers the toolbox writes before each run of a command's stdout and
// stderr in its log (STDOUT_PREFIX and STDERR_PREFIX in Daytona's source).
var (
	stdoutMarker = []byte{1, 1, 1}
	stderrMarker = []byte{2, 2, 2}
)

// demux splits a command's log into stdout and stderr by its markers, held
// back where a message ends in what may be the start of one.
type demux struct {
	stdout, stderr io.Writer
	cur            io.Writer
	buf            []byte
}

func (d *demux) write(p []byte) error {
	d.buf = append(d.buf, p...)
	for {
		i, w := d.next()
		if i < 0 {
			break
		}
		if err := d.emit(d.buf[:i]); err != nil {
			return err
		}
		d.cur, d.buf = w, d.buf[i+len(stdoutMarker):]
	}
	// Hold back a tail that may be a marker's start: up to two bytes, all
	// 1 or all 2.
	keep := 0
	for n := min(len(stdoutMarker)-1, len(d.buf)); n > 0; n-- {
		tail := d.buf[len(d.buf)-n:]
		if bytes.Equal(tail, stdoutMarker[:n]) || bytes.Equal(tail, stderrMarker[:n]) {
			keep = n
			break
		}
	}
	if err := d.emit(d.buf[:len(d.buf)-keep]); err != nil {
		return err
	}
	d.buf = append([]byte(nil), d.buf[len(d.buf)-keep:]...)
	return nil
}

// next is the index of the first marker in buf and the stream it starts,
// or -1.
func (d *demux) next() (int, io.Writer) {
	o, e := bytes.Index(d.buf, stdoutMarker), bytes.Index(d.buf, stderrMarker)
	switch {
	case o >= 0 && (e < 0 || o < e):
		return o, d.stdout
	case e >= 0:
		return e, d.stderr
	}
	return -1, nil
}

func (d *demux) emit(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	w := d.cur
	if w == nil { // before any marker: the toolbox writes none
		w = d.stdout
	}
	_, err := w.Write(p)
	return err
}

// flush writes what was held back, once the stream has ended.
func (d *demux) flush() error {
	err := d.emit(d.buf)
	d.buf = nil
	return err
}
