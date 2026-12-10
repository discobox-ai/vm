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
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("daytona: no key: set %s to a project API key from the Daytona dashboard", APIKeyEnv)

// api is Daytona's v2 API over REST, as its reference documents it
// (https://www.daytona.com/docs/api, read Dec 5, 2026): the control plane at
// base, called with the key, and each sandbox's toolbox at the URL Daytona
// reports for it, called with a token minted for that sandbox (toolbox.go).
type api struct {
	base string
	keys machine.KeySource
	http *http.Client

	// tokens are the toolbox tokens minted so far, by sandbox ID.
	mu     sync.Mutex
	tokens map[string]accessToken
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base := defaultBaseURL
	if cfg.BaseURL != "" {
		base = strings.TrimRight(cfg.BaseURL, "/")
	}
	// HTTP/1.1 alone: over HTTP/2 every process's output stream to a
	// toolbox host shares one connection, and one stream its reader has
	// not drained fills the connection's flow-control window, so every
	// other call on it waits, a new process's start among them (seen as
	// starts that hung during concurrent copies, Dec 5, 2026). Each stream
	// on a connection of its own holds back nothing but itself.
	if transport != nil {
		transport = transport.Clone()
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if transport.TLSClientConfig != nil {
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}
	// No client-wide Timeout: it would cut a process's output stream off.
	// A JSON call is bounded by callTimeout instead, and a stream by its
	// caller.
	return &api{base: base, keys: keys, http: &http.Client{Transport: transport, CheckRedirect: refuseRedirect}, tokens: map[string]accessToken{}}
}

// refuseRedirect follows no redirect. Every call carries the key or a
// sandbox's token, and the definition declares where each goes; Go's own
// policy keeps Authorization on a redirect to the same hostname at another
// port, or to a subdomain, which the definition does not name. The live
// run of test:daytona checks that Daytona answers no call with one.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("daytona: refused a redirect to %s://%s%s: the driver follows none, so its credentials go nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// callTimeout bounds each JSON call, answer included.
const callTimeout = 2 * time.Minute

// apiError is an error Daytona answered with: its HTTP status, and the
// stable code and message of its body (ErrorBody on the control plane,
// ErrorEnvelope on the toolbox).
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("daytona: %s (%s, %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("daytona: %s (%d)", e.Message, e.Status)
}

func statusOf(err error) (int, string) {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status, ae.Code
	}
	return 0, ""
}

func isNotFound(err error) bool { s, _ := statusOf(err); return s == http.StatusNotFound }

func isConflict(err error) bool { s, _ := statusOf(err); return s == http.StatusConflict }

// unavailable reports an HTTP status that says Daytona, or its gateway,
// could not serve the request for now: machine.ErrUnavailable.
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// call is a control plane call: in sent as JSON (none when nil), the answer
// decoded into out (skipped when nil).
func (a *api) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	_, err := a.callHeader(ctx, method, path, query, nil, in, out)
	return err
}

// callHeader is call with headers of its own, which returns the answer's.
func (a *api) callHeader(ctx context.Context, method, path string, query url.Values, header http.Header, in, out any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	key, err := a.key(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := a.send(ctx, method, a.base+path, query, "Bearer "+key, header, in)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return resp.Header, decodeBody(resp, out)
}

// key is the key keys answers now.
func (a *api) key(ctx context.Context) (string, error) {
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
	return key.Secret, nil
}

// send makes one request with bearer as its Authorization, in as its JSON
// body. An answer of 300 or over is an error: a 401 or 403 is
// machine.ErrUnauthorized, and a 502, 503 or 504 machine.ErrUnavailable.
func (a *api) send(ctx context.Context, method, u string, query url.Values, bearer string, header http.Header, in any) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona %s %s", method, u) }()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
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
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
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
	return nil, statusError(errorOf(resp.StatusCode, raw, resp.Status))
}

// errorOf reads Daytona's error body, {"code", "message"}, or else takes the
// body, or else the status, as the message.
func errorOf(status int, raw []byte, statusText string) *apiError {
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	ae := &apiError{Status: status}
	if json.Unmarshal(raw, &body) == nil && (body.Code != "" || body.Message != "") {
		ae.Code, ae.Message = body.Code, body.Message
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw))
	}
	if ae.Message == "" {
		ae.Message = statusText
	}
	return ae
}

// statusError is the error an answer of 300 or over is.
func statusError(ae *apiError) error {
	switch {
	case ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden:
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case unavailable(ae.Status):
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return ae
}

// maxBody is the most of an answer decodeBody reads.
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
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	Class      string            `json:"class"`
	Labels     map[string]string `json:"labels"`
	Persistent *bool             `json:"persistent"`
	// CoresMax is the size the sandbox boots at, in cores of two vCPUs
	// each.
	CoresMax     float64   `json:"cores_max"`
	MemoryMiB    uint64    `json:"memory_mib"`
	MemoryMaxMiB *uint64   `json:"memory_max_mib"`
	Created      time.Time `json:"created_at"`
	// Started is when it last started, zero if it never has. It holds
	// through a stop.
	Started    time.Time `json:"started_at"`
	Error      string    `json:"error"`
	ForkedFrom string    `json:"forked_from"`
	ToolboxURL string    `json:"toolbox_proxy_url"`
}

// vcpus is the sandbox's vCPUs: its boot size's cores, two each.
func (sb sandbox) vcpus() int { return int(sb.CoresMax*2 + 0.5) }

// memory is the sandbox's memory in bytes: its limit, where it has one, or
// else what it reserves.
func (sb sandbox) memory() uint64 {
	if sb.MemoryMaxMiB != nil && *sb.MemoryMaxMiB > 0 {
		return *sb.MemoryMaxMiB << 20
	}
	return sb.MemoryMiB << 20
}

// Sandbox statuses the driver reads (the search's status filter lists them
// all: queued, pending, assigned, booting, running, pausing, paused,
// stopping, stopped, deleting, deleted, failed, lost).
const (
	statusRunning  = "running"
	statusPausing  = "pausing"
	statusPaused   = "paused"
	statusStopping = "stopping"
	statusStopped  = "stopped"
	statusDeleting = "deleting"
	statusDeleted  = "deleted"
	statusFailed   = "failed"
	statusLost     = "lost"
)

// runs is a sandbox that may have a guest running: running, or read as
// starting, which a read right after a start was seen to answer (settled).
func (sb sandbox) runs() bool { return sb.Status == statusRunning || starting[sb.Status] }

// live is a sandbox not deleted or being deleted.
func live(sb sandbox) bool { return sb.Status != statusDeleted && sb.Status != statusDeleting }

// createSandbox is the body of POST /sandboxes (CreateSandboxRequest).
type createSandbox struct {
	Name   string            `json:"name"`
	Image  string            `json:"image,omitempty"`
	Labels map[string]string `json:"labels"`
	Region string            `json:"region_id"`
	// Persistent is always true: Daytona stops, starts, pauses, and forks
	// only a persistent Linux sandbox, and keeps its disk across a stop.
	Persistent bool `json:"persistent"`
	// The size, in cores of two vCPUs and in MiB: what the sandbox
	// reserves, and what it boots at (cores_max, memory_max_mib), both the
	// size asked for, so a VM never boots bigger than it reports. Zero is
	// Daytona's default.
	CPU          float64 `json:"cpu,omitempty"`
	CoresMax     float64 `json:"cores_max,omitempty"`
	MemoryMiB    uint64  `json:"memory_mib,omitempty"`
	MemoryMaxMiB uint64  `json:"memory_max_mib,omitempty"`
	// Lifecycle is always sent: with none, Daytona deletes a sandbox 300 s
	// after it is made (seen Dec 5, 2026).
	Lifecycle lifecycle `json:"lifecycle_policy"`
	// Network is the fence, nil for none.
	Network *networkRules `json:"network_policy,omitempty"`
	// WaitSeconds is 0: the driver waits itself.
	WaitSeconds int `json:"wait_seconds"`
	// IdempotencyKey is new for each create: Daytona refuses a create
	// without one in some regions ("creates in this region require an
	// idempotency key", in us, Dec 5, 2026).
	IdempotencyKey string `json:"idempotency_key"`
}

// lifecycle is a sandbox's automatic timeout (UpdateSandboxLifecyclePolicyRequest).
type lifecycle struct {
	TimeoutSeconds int    `json:"timeout_seconds"`
	OnTimeout      string `json:"on_timeout"`
	// IdleExpirySeconds is -1, no idle expiry: a VM's power is its
	// caller's.
	IdleExpirySeconds int `json:"idle_expiry_seconds"`
}

// runLimit is the longest timeout Daytona's plan allows (86400 s: a create
// with more was refused as "exceeds the organization's plan maximum", Dec
// 5, 2026), and every timeout runs out at some point: a persistent sandbox
// with no policy is paused after 300 s. So a VM is paused when it runs
// out, which keeps its memory, and Start resumes it, as a provider pause
// at a session's limit is; every Start and Attach restarts the countdown.
const runLimit = 86400

// vmLifecycle is the policy every VM's sandbox holds.
var vmLifecycle = lifecycle{TimeoutSeconds: runLimit, OnTimeout: "pause", IdleExpirySeconds: -1}

// createAnswer is the answer to POST /sandboxes (SandboxCreateOperation).
type createAnswer struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	ToolboxURL string `json:"toolbox_proxy_url"`
}

func (a *api) createSandbox(ctx context.Context, body createSandbox) (createAnswer, error) {
	var out createAnswer
	// The access token the answer carries is not kept: what it may do is
	// not documented, and the toolbox gets one for its operations alone
	// (accessToken).
	err := a.call(ctx, http.MethodPost, "/sandboxes", nil, body, &out)
	return out, err
}

// sandbox is GET /sandboxes/{id}.
func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, &sb)
	return sb, err
}

// sandboxes lists every sandbox whose labels include labels, every page of
// them (GET /sandboxes/search, by cursor; GET /sandboxes is not served:
// "use GET /sandboxes/search", Dec 5, 2026). Daytona says its results "may
// be briefly stale after a change": a sandbox made was listed about 4 s
// later, and one deleted was listed for about 14 s more (Dec 5, 2026), so
// a create and a destroy wait for the listing (waitListed). A cursor that
// comes back again fails the listing rather than read it forever.
func (a *api) sandboxes(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	filter, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	return a.search(ctx, "labels", string(filter))
}

// named lists every sandbox whose name starts with prefix, labeled or not.
func (a *api) named(ctx context.Context, prefix string) ([]sandbox, error) {
	return a.search(ctx, "name_prefix", prefix)
}

// search is every page of GET /sandboxes/search with one filter. A page
// with nothing on it is not the last while it names another.
func (a *api) search(ctx context.Context, filter, value string) ([]sandbox, error) {
	var all []sandbox
	seen := map[string]bool{}
	cursor := ""
	for {
		query := url.Values{filter: {value}, "limit": {"200"}, "sort": {"created_at"}, "order": {"asc"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			Sandboxes  []sandbox `json:"sandboxes"`
			NextCursor *string   `json:"next_cursor"`
		}
		if err := a.call(ctx, http.MethodGet, "/sandboxes/search", query, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sandboxes...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			return all, nil
		}
		if seen[*page.NextCursor] {
			return nil, fmt.Errorf("daytona: listing sandboxes: cursor %q came back again", *page.NextCursor)
		}
		seen[*page.NextCursor] = true
		cursor = *page.NextCursor
	}
}

func (a *api) start(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

func (a *api) stop(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/stop", nil, nil, nil)
}

func (a *api) pause(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/pause", nil, nil, nil)
}

func (a *api) resume(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", nil, nil, nil)
}

// restart restarts a running sandbox (POST .../restart).
func (a *api) restart(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/restart", nil, nil, nil)
}

func (a *api) deleteSandbox(ctx context.Context, id string) error {
	a.dropToken(id)
	return a.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil, nil)
}

// renew restarts the sandbox's timeout countdown (PATCH .../lifecycle-policy:
// "Supplying a value restarts the countdown").
func (a *api) renew(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPatch, "/sandboxes/"+url.PathEscape(id)+"/lifecycle-policy", nil, vmLifecycle, nil)
}

// fork copies a stopped sandbox's disk into a new sandbox, name, which
// Daytona leaves stopped (POST .../fork, memory false). It took 3 s for
// discobox's base (Dec 5, 2026), and the source could be deleted after
// with the fork booting as before.
func (a *api) fork(ctx context.Context, id, name string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/fork", nil, map[string]any{"name": name, "memory": false}, &out)
	return out.ID, err
}

// setLabels replaces a sandbox's labels (PUT .../labels).
func (a *api) setLabels(ctx context.Context, id string, labels map[string]string) error {
	return a.call(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/labels", nil, map[string]any{"labels": labels}, nil)
}

// networkRules is a fence as Daytona takes it (SetSandboxNetworkPolicyRequest)
// and reports it (NetworkPolicyRules).
type networkRules struct {
	BlockAll     bool     `json:"block_all"`
	AllowDomains []string `json:"allow_domains,omitempty"`
	AllowCIDRs   []string `json:"allow_cidrs,omitempty"`
}

// networkPolicy is a sandbox's policy (NetworkPolicy): what is asked, what
// is held, and the ETag a change must name.
type networkPolicy struct {
	Desired         *networkRules `json:"desired"`
	DesiredRevision int64         `json:"desired_revision"`
	Applied         *networkRules `json:"applied"`
	AppliedRevision *int64        `json:"applied_revision"`
	Status          string        `json:"status"`
	Error           string        `json:"error"`
	etag            string
}

func (a *api) network(ctx context.Context, id string) (networkPolicy, error) {
	var p networkPolicy
	h, err := a.callHeader(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id)+"/network-policy", nil, nil, nil, &p)
	if h != nil {
		p.etag = h.Get("Etag")
	}
	return p, err
}

// setNetwork replaces a sandbox's policy (PUT .../network-policy), which
// Daytona refuses without the ETag of the policy it replaces (428
// IF_MATCH_REQUIRED, Dec 5, 2026). Open is a policy of no rules.
func (a *api) setNetwork(ctx context.Context, id, etag string, rules networkRules) error {
	_, err := a.callHeader(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/network-policy", nil, http.Header{"If-Match": {etag}}, rules, nil)
	return err
}

// signedPreview is a port's signed preview URL (SignedPreviewUrl): the
// token stands in the hostname, so the URL alone reaches the port until it
// expires.
type signedPreview struct {
	URL     string    `json:"url"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires_at"`
}

// signedPreviewURL makes a signed preview URL of a port, lasting ttl (POST
// .../ports/{port}/signed-preview-urls).
func (a *api) signedPreviewURL(ctx context.Context, id string, port uint32, ttl time.Duration) (signedPreview, error) {
	var p signedPreview
	body := map[string]any{"expires_in_seconds": int(ttl.Seconds())}
	err := a.call(ctx, http.MethodPost, fmt.Sprintf("/sandboxes/%s/ports/%d/signed-preview-urls", url.PathEscape(id), port), nil, body, &p)
	return p, err
}

// image is a project image (Image), with the fields the driver reads.
type image struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// pullImage has Daytona pull a registry image into the project under name
// (POST /images), or replay a pull of the same name and reference ("an
// identical named import replay"), and waits until it is ready. discobox's
// base took 12 s (Dec 5, 2026). It names no region: Daytona refuses one as
// broad as a sandbox may be made in ("region_id 'us' is too broad for an
// image", Dec 5, 2026), and pulls into the project's default.
func (a *api) pullImage(ctx context.Context, name, ref string) (image, error) {
	var op struct {
		ID string `json:"id"`
	}
	body := map[string]any{"name": name, "source": map[string]string{"type": "registry", "ref": ref}}
	if err := a.call(ctx, http.MethodPost, "/images", nil, body, &op); err != nil {
		return image{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, imageLimit)
	defer cancel()
	for {
		var img image
		query := url.Values{"wait": {"ready"}, "timeout_ms": {"30000"}}
		if err := a.call(ctx, http.MethodGet, "/images/"+url.PathEscape(op.ID), query, nil, &img); err != nil {
			return img, err
		}
		switch img.Status {
		case "ready":
			return img, nil
		case "failed":
			return img, fmt.Errorf("daytona: pulling %s failed: %s", ref, img.Error)
		}
		select {
		case <-ctx.Done():
			return img, fmt.Errorf("daytona: %s is still %s, not pulled: %w", ref, img.Status, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// imageLimit bounds a pull's wait.
const imageLimit = 30 * time.Minute

// accessToken is a sandbox access token, the toolbox's bearer.
type accessToken struct {
	Token   string    `json:"access_token"`
	Expires time.Time `json:"expires_at"`
	// key is the key it was minted with, where it is cached.
	key string
}

// tokenSlack is how long before its expiry a token is minted again.
const tokenSlack = 5 * time.Minute

// accessToken is a token for the sandbox's toolbox: the one minted for it
// before, while it lasts and the key is the one it was minted with, or a
// new one (POST .../access-token, toolbox operations alone). It reaches nothing but that sandbox, so the key never
// goes to a toolbox's host, whatever the API names for it.
func (a *api) accessToken(ctx context.Context, id string, fresh bool) (string, error) {
	key, err := a.key(ctx)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	t, ok := a.tokens[id]
	a.mu.Unlock()
	if ok && !fresh && t.key == key && (t.Expires.IsZero() || time.Until(t.Expires) > tokenSlack) {
		return t.Token, nil
	}
	t = accessToken{key: key}
	err = a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/access-token", nil, map[string]any{"operations": []string{"toolbox"}}, &t)
	if err != nil {
		return "", fmt.Errorf("daytona: a toolbox token for %s: %w", id, err)
	}
	if t.Token == "" {
		return "", fmt.Errorf("daytona: a toolbox token for %s came empty", id)
	}
	a.keepToken(id, t)
	return t.Token, nil
}

func (a *api) keepToken(id string, t accessToken) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens[id] = t
}

func (a *api) dropToken(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.tokens, id)
}
