package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("daytona: no key: set %s to an API key from the Daytona dashboard", APIKeyEnv)

// api is Daytona's API over REST, as its OpenAPI documents give it: the
// control plane at base, and each sandbox's toolbox at the proxy URL Daytona
// reports for it. It asks keys for the key on every call.
type api struct {
	base string
	keys machine.KeySource
	http *http.Client
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base := cfg.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	// No client-wide Timeout: it would cut a long upload or download off.
	// A JSON call is bounded by callTimeout instead, and a stream by its
	// caller's context.
	return &api{base: strings.TrimRight(base, "/"), keys: keys, http: &http.Client{Transport: transport}}
}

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
	resp, err := a.send(ctx, method, a.base+"/api"+path, query, body, contentType)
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
	return a.send(ctx, method, base+path, query, body, contentType)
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
// proxy, or baseUrl's /toolbox for a test. Any other is refused, since the
// key would go there.
func (a *api) toolboxBase(sb sandbox) (string, error) {
	want := a.base + "/toolbox"
	if a.base == defaultBaseURL {
		want = "https://" + toolboxHost + "/toolbox"
	}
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
func (a *api) send(ctx context.Context, method, u string, query url.Values, body io.Reader, contentType string) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona %s %s", method, u) }()
	if a.keys == nil {
		return nil, errNoKey
	}
	key, err := a.keys(ctx)
	if err != nil {
		return nil, err
	}
	if key.Secret == "" {
		return nil, errNoKey
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key.Secret)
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
	ae := &apiError{Status: resp.StatusCode, Message: errorMessage(raw, resp.Status)}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case unavailable(resp.StatusCode):
		return nil, fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return nil, ae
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

func decodeBody(resp *http.Response, out any) error {
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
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
	Name      string            `json:"name"`
	Snapshot  string            `json:"snapshot,omitempty"`
	Labels    map[string]string `json:"labels"`
	Target    string            `json:"target"`
	CPU       int               `json:"cpu,omitempty"`
	MemoryGiB uint64            `json:"memory,omitempty"`
	// AutoStopInterval is always sent, 0: Daytona stops a sandbox idle for
	// 15 minutes by default, and a VM's power is its caller's.
	AutoStopInterval int `json:"autoStopInterval"`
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
// them.
func (a *api) sandboxes(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	filter, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	var all []sandbox
	cursor := ""
	for {
		query := url.Values{"labels": {string(filter)}, "limit": {"200"}}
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
		cursor = page.NextCursor
	}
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

func (a *api) logs(ctx context.Context, sb sandbox, session, id string) (commandLogs, error) {
	var out commandLogs
	err := a.toolboxJSON(ctx, sb, http.MethodGet, "/process/session/"+url.PathEscape(session)+"/command/"+url.PathEscape(id)+"/logs", nil, &out)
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
