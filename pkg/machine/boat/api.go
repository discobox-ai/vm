package boat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("boat: no key: set %s to a Boat API key", APIKeyEnv)

// api is Boat's v1 API over REST, as its OpenAPI document describes it
// (https://docs.boat.dev/openapi/boat-v1.yaml, read Dec 8, 2026), called
// with the key.
type api struct {
	base string
	keys machine.KeySource
	http *http.Client
	// retryLimit bounds how long a call waits out Boat's 429s in all.
	retryLimit time.Duration
	// autoStop is the ttlSeconds the driver sends, 0 for none (null).
	// It stays 0 until Boat refuses a sandbox with no auto-stop
	// (trial_auto_stop_required, a free trial's rule), and is trialAutoStop
	// from then on.
	autoStop atomic.Int64
}

// codeAutoStopRequired is the code of the 400 Boat answers a free trial's
// create, fork or resume with no ttlSeconds or one over two hours (Dec 8,
// 2026).
const codeAutoStopRequired = "trial_auto_stop_required"

// codeActionForbidden is Boat's 403 to a key that may not take the action a
// call needs (api_key_action_forbidden), such as account.read.
const codeActionForbidden = "api_key_action_forbidden"

// trialAutoStop is the longest auto-stop a free trial takes, two hours.
const trialAutoStop = 2 * 60 * 60

// ttl is the ttlSeconds to send: nil (null, never) unless Boat asked for
// one.
func (a *api) ttl() *int {
	n := int(a.autoStop.Load())
	if n == 0 {
		return nil
	}
	return &n
}

// expiring makes a call that starts a sandbox with the ttlSeconds ttl gives,
// and again once with trialAutoStop if Boat refuses it for having none, as
// a free trial does: such a VM stops on its own two hours after each start.
// The call is told whether it is the second, so it sends a new
// idempotency key: Boat may answer the first's key with its refusal again.
func (a *api) expiring(call func(ttl *int, again bool) error) error {
	ttl := a.ttl()
	err := call(ttl, false)
	// Decided by what this call sent, not by autoStop now: another call may
	// have learned the trial's rule in the meantime.
	if _, code := statusOf(err); code == codeAutoStopRequired && ttl == nil {
		a.autoStop.Store(trialAutoStop)
		err = call(a.ttl(), true)
	}
	return err
}

// keyFor is the idempotency key of a call's first or second try.
func keyFor(key string, again bool) string {
	if again {
		return key + "-ttl"
	}
	return key
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base := defaultBaseURL
	if cfg.BaseURL != "" {
		base = strings.TrimRight(cfg.BaseURL, "/")
	}
	// A nil *http.Transport in the interface would not be the default.
	var rt http.RoundTripper
	if transport != nil {
		rt = transport
	}
	return &api{base: base + apiPath, keys: keys, http: &http.Client{Transport: rt, CheckRedirect: refuseRedirect}, retryLimit: 2 * time.Minute}
}

// refuseRedirect follows no redirect: every call carries the key, and the
// definition declares the one host it goes to.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("boat: refused a redirect to %s://%s%s: the driver follows none, so its key goes nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// callTimeout bounds each JSON call, answer included.
const callTimeout = 2 * time.Minute

// apiError is an error Boat answered with: its HTTP status, and the code,
// message and request ID of its body (ErrorEnvelope).
type apiError struct {
	Status    int
	Code      string
	Message   string
	RequestID string
}

func (e *apiError) Error() string {
	msg := fmt.Sprintf("boat: %s (%d)", e.Message, e.Status)
	if e.Code != "" {
		msg = fmt.Sprintf("boat: %s (%s, %d)", e.Message, e.Code, e.Status)
	}
	if e.RequestID != "" {
		msg += " request " + e.RequestID
	}
	return msg
}

func statusOf(err error) (int, string) {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status, ae.Code
	}
	return 0, ""
}

func isNotFound(err error) bool { s, _ := statusOf(err); return s == http.StatusNotFound }

func isConflict(err error) bool { s, _ := statusOf(err); return s == http.StatusConflict }

// codeNotRunning is the code of a 400 Boat answers a call that needs a
// running sandbox, such as hosting a port, on a stopped one (seen Dec 10,
// 2026).
const codeNotRunning = "machine_not_running"

func isNotRunning(err error) bool { _, c := statusOf(err); return c == codeNotRunning }

// refused is whether Boat answered err with a 4xx, a call it did not take
// (ErrCapacity's 429 included), rather than leave its outcome unknown.
func refused(err error) bool {
	if errors.Is(err, machine.ErrCapacity) {
		return true
	}
	s, _ := statusOf(err)
	return s >= 400 && s < 500
}

// unavailable reports an HTTP status that says Boat, or its gateway, could
// not serve the request for now: machine.ErrUnavailable.
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// call is one API call: in sent as JSON (none when nil), the answer decoded
// into out (skipped when nil). A 429 is waited out for as long as its
// Retry-After says, and the call made again, within retryLimit: Boat sends
// one on every 429 (a start rate, a concurrency cap, or a request rate),
// and a refused start does not count against the limit.
func (a *api) call(ctx context.Context, method, path string, query url.Values, header http.Header, in, out any) error {
	deadline := time.Now().Add(a.retryLimit)
	key := header.Get("Idempotency-Key")
	for try := 1; ; try++ {
		wait, err := a.once(ctx, method, path, query, header, in, out)
		if wait == 0 {
			return err
		}
		// A 429 made nothing, so a retry takes an idempotency key of its
		// own: Boat may hold the refused call's key for a while
		// (idempotency_in_progress).
		if key != "" {
			header = header.Clone()
			header.Set("Idempotency-Key", fmt.Sprintf("%s-%d", key, try))
		}
		if time.Now().Add(wait).After(deadline) {
			return fmt.Errorf("%w (Boat asks to wait %s more)", err, wait)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (while waiting out: %w)", ctx.Err(), err)
		case <-time.After(wait):
		}
	}
}

// once makes the call once. A 429 returns how long to wait before the next.
func (a *api) once(ctx context.Context, method, path string, query url.Values, header http.Header, in, out any) (wait time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	key, err := a.key(ctx)
	if err != nil {
		return 0, err
	}
	started := time.Now()
	u := a.base + path
	defer func() { machine.DebugCall(started, err, "boat %s %s", method, u) }()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, err
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("boat: %s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 {
		return 0, decodeBody(resp, out)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	ae := errorOf(resp.StatusCode, raw, resp.Status)
	if resp.StatusCode == http.StatusTooManyRequests {
		// A concurrency cap frees only when a sandbox stops, which may
		// never happen while the caller waits: it is machine.ErrCapacity
		// at once. A rate is waited out.
		if ae.Code == codeLimitReached || ae.Code == codeMemberLimitReached {
			return 0, fmt.Errorf("%w: %w", machine.ErrCapacity, ae)
		}
		return retryAfter(resp.Header.Get("Retry-After")), ae
	}
	return 0, statusError(ae)
}

// codeLimitReached is the code of a 429 Boat answers when the account
// runs as many sandboxes as its plan allows (its API overview, read Dec 8,
// 2026); a rate limit is rate_limited, or IP_RATE_LIMIT_EXCEEDED.
const codeLimitReached = "limit_reached"

// codeMemberLimitReached is the code of a 429 Boat answers when an
// organization's owner caps how many sandboxes a member runs: a
// concurrency cap too (RateLimited, read Dec 8, 2026).
const codeMemberLimitReached = "member_limit_reached"

// retryAfter reads a Retry-After of seconds; one missing or unread is a
// second.
func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return time.Second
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

// errorOf reads Boat's error body (ErrorEnvelope: code, message and
// requestId at the top, and again under error), or else takes the body, or
// else the status, as the message.
func errorOf(status int, raw []byte, statusText string) *apiError {
	var body struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"requestId"`
		Error     struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	ae := &apiError{Status: status}
	if json.Unmarshal(raw, &body) == nil {
		ae.Code, ae.Message, ae.RequestID = body.Code, body.Message, body.RequestID
		if ae.Code == "" {
			ae.Code = body.Error.Code
		}
		if ae.Message == "" {
			ae.Message = body.Error.Message
		}
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw))
	}
	if ae.Message == "" {
		ae.Message = statusText
	}
	return ae
}

// statusError is the error an answer of 300 or over is: a 401 or 403 is
// machine.ErrUnauthorized, and a 502, 503 or 504 machine.ErrUnavailable.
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
		return fmt.Errorf("boat: %s %s answered more than %d MiB", resp.Request.Method, resp.Request.URL.Path, maxBody>>20)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// sandbox is a sandbox as Boat reports it (Sandbox), with the fields the
// driver reads.
type sandbox struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	State    string            `json:"state"`
	Error    *string           `json:"error"`
	Labels   map[string]string `json:"labels"`
	Type     string            `json:"type"`
	VCPU     int               `json:"vcpu"`
	MemoryGB int               `json:"memoryGB"`
	IP       *string           `json:"ip"`
	SSH      *string           `json:"sshEndpoint"`
	Created  *time.Time        `json:"createdAt"`
}

// memory is the sandbox's memory in bytes.
func (sb sandbox) memory() uint64 { return uint64(sb.MemoryGB) << 30 } //nolint:gosec // G115: Boat reports a size of a few GB

// created is when Boat made the sandbox, or the zero time where it did not
// say.
func (sb sandbox) created() time.Time {
	if sb.Created == nil {
		return time.Time{}
	}
	return *sb.Created
}

// reason is why Boat says the sandbox stopped or failed, or "".
func (sb sandbox) reason() string {
	if sb.Error == nil {
		return ""
	}
	return *sb.Error
}

// Sandbox states (Sandbox.state). Boat's lifecycle page (read Dec 8, 2026)
// says init, provisioning, provisioned and cloning are a sandbox being
// made or prepared; ready and idle accept commands, and running is Boat's
// own agent at work, commands still accepted; archiving is a stop in
// progress and archived a stopped sandbox; error failed (a resume, a fork
// or a delete is all it takes); and stateCancelled a create or fork that got no
// machine, read once and then 404.
const (
	stateReady     = "ready"
	stateIdle      = "idle"
	stateRunning   = "running"
	stateArchiving = "archiving"
	stateArchived  = "archived"
	stateError     = "error"
	stateCancelled = "cancelled" //nolint:misspell // Boat's own spelling of the state
)

// starting are the states of a sandbox on its way to accepting commands.
var starting = map[string]bool{"init": true, "provisioning": true, "provisioned": true, "cloning": true}

// up is a sandbox that accepts commands.
func up(state string) bool { return state == stateReady || state == stateIdle || state == stateRunning }

// live is a sandbox Boat still has: not stateCancelled. A deleted sandbox is
// gone from every read (404) once its deletion operation exists.
func live(sb sandbox) bool { return sb.State != stateCancelled && sb.ID != "" }

// createSandbox is the body of POST /sandboxes (CreateSandboxRequest).
type createSandbox struct {
	Name   string            `json:"name"`
	Type   string            `json:"type"`
	Labels map[string]string `json:"labels"`
	// NoEnv is always true: a VM gets none of the account's secrets,
	// variables or credentials, and can't act on the account or other
	// sandboxes, as Boat offers for sandboxes given to others. Without it a
	// guest would hold what the account's default environment passes in.
	NoEnv bool `json:"noEnv"`
	// TTLSeconds is null where Boat takes it: Boat stops a sandbox after
	// ttlSeconds, 3600 by default, and null is never, so discobox decides
	// when a VM stops. On a free trial it is trialAutoStop (api.expiring).
	TTLSeconds *int `json:"ttlSeconds"`
	// Network is the sandbox's fence, nil for none (the account's default,
	// open), sent only with Config.NetworkControls.
	Network *networkPolicy `json:"network,omitempty"`
}

func (a *api) createSandbox(ctx context.Context, body createSandbox, idempotency string) (sandbox, error) {
	var answer struct {
		Sandbox sandbox `json:"sandbox"`
	}
	body.NoEnv = true
	err := a.expiring(func(ttl *int, again bool) error {
		body.TTLSeconds = ttl
		return a.call(ctx, http.MethodPost, "/sandboxes", nil, http.Header{"Idempotency-Key": {keyFor(idempotency, again)}}, body, &answer)
	})
	if err == nil && answer.Sandbox.ID == "" {
		err = errors.New("boat: a create answered no sandbox")
	}
	return answer.Sandbox, err
}

// sandbox reads one sandbox by ID (GET /sandboxes/{sandboxId}).
func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var answer struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, nil, &answer)
	return answer.Sandbox, err
}

// sandboxes lists every sandbox whose labels include labels, every page of
// them, oldest first (GET /sandboxes, label=key=value repeated, by
// cursor, while Boat says it has more, an empty page included). A cursor
// that comes back again fails the listing rather than read it forever.
func (a *api) sandboxes(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	var all []sandbox
	seen := map[string]bool{}
	cursor := ""
	for {
		query := url.Values{"limit": {"200"}, "sort": {"asc"}}
		for k, v := range labels {
			query.Add("label", k+"="+v)
		}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			Sandboxes []sandbox `json:"sandboxes"`
			PageInfo  struct {
				NextCursor *string `json:"nextCursor"`
				HasMore    bool    `json:"hasMore"`
			} `json:"pageInfo"`
		}
		if err := a.call(ctx, http.MethodGet, "/sandboxes", query, nil, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sandboxes...)
		if !page.PageInfo.HasMore {
			return all, nil
		}
		// A listing cut short would read a VM as gone: one that says it has
		// more with no cursor to read it by fails.
		next := page.PageInfo.NextCursor
		if next == nil || *next == "" {
			return nil, errors.New("boat: listing sandboxes: Boat says there are more, with no cursor to read them by")
		}
		if seen[*next] {
			return nil, fmt.Errorf("boat: listing sandboxes: cursor %q came back again", *next)
		}
		seen[*next] = true
		cursor = *next
	}
}

// stop asks Boat to stop a sandbox (POST .../stop); force stops it without
// waiting on the guest.
func (a *api) stop(ctx context.Context, id string, force bool) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/stop", nil, nil, map[string]bool{"force": force}, nil)
}

// resume asks Boat to start a stopped sandbox (POST .../resume), keeping
// its size and settings: the body is empty, so nothing it was made with is
// overridden.
func (a *api) resume(ctx context.Context, id string) error {
	return a.expiring(func(ttl *int, _ bool) error {
		return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", nil, nil, noExpiry{TTLSeconds: ttl}, nil)
	})
}

// noExpiry is a resume's body: its ttlSeconds, null (never) unless Boat
// asked for one (api.expiring).
type noExpiry struct {
	TTLSeconds *int `json:"ttlSeconds"`
}

// forkSandbox is the body of POST /sandboxes/{sandboxId}/fork.
type forkSandbox struct {
	Labels map[string]string `json:"labels"`
	// Type is the fork's size, empty for its source's.
	Type string `json:"type,omitempty"`
	// NoEnv is always true, as at a create (createSandbox.NoEnv), so a
	// sandbox made before the driver sent it becomes no-env at its first
	// fork. KeepFiles goes with it: without it Boat removes credential
	// files from the fork's disk (~/.aws/credentials, ~/.netrc, Docker
	// logins), which in a VM are the guest's own writes that a commit and
	// a copy must carry.
	NoEnv      bool `json:"noEnv"`
	KeepFiles  bool `json:"keepFiles"`
	TTLSeconds *int `json:"ttlSeconds"`
	// Network is the fork's fence. Nil keeps its source's: Boat gives a
	// fork without one the source's policy (seen Dec 9, 2026).
	Network *networkPolicy `json:"network,omitempty"`
}

// fork makes a new sandbox of the newest snapshot of a sandbox's disk
// (POST /sandboxes/{sandboxId}/fork), labeled with labels alone, and
// returns its ID. Boat starts the fork: a fork of a stopped sandbox read
// provisioning, then idle, with the source's files (Dec 8, 2026), and it
// kept them once the source was deleted.
func (a *api) fork(ctx context.Context, id string, body forkSandbox, idempotency string) (string, error) {
	var answer struct {
		ID      string  `json:"id"`
		Sandbox sandbox `json:"sandbox"`
	}
	body.NoEnv, body.KeepFiles = true, true
	err := a.expiring(func(ttl *int, again bool) error {
		body.TTLSeconds = ttl
		return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/fork", nil, http.Header{"Idempotency-Key": {keyFor(idempotency, again)}}, body, &answer)
	})
	if err != nil {
		return "", err
	}
	if answer.Sandbox.ID != "" {
		return answer.Sandbox.ID, nil
	}
	if answer.ID == "" {
		return "", errors.New("boat: a fork answered no sandbox")
	}
	return answer.ID, nil
}

// deletion is a deletion operation (DeletionOperation).
type deletion struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// deleteSandbox deletes a sandbox (DELETE /sandboxes/{sandboxId}, with
// X-Ascii-Confirm-Delete naming it, as Boat requires), and returns the
// deletion operation, which a delete can't take back. The sandbox is gone
// from every read once the operation exists.
func (a *api) deleteSandbox(ctx context.Context, id string) (deletion, error) {
	var answer struct {
		Operation deletion `json:"operation"`
	}
	err := a.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, http.Header{"X-Ascii-Confirm-Delete": {id}}, nil, &answer)
	return answer.Operation, err
}

// sshAccess is how to reach a sandbox's SSH server (SshKeyResponse).
type sshAccess struct {
	MachineIP *string `json:"machineIp"`
	User      string  `json:"sshUser"`
	Endpoint  *string `json:"sshEndpoint"`
	HostKey   string  `json:"hostKey"`
}

// addr is where the SSH server is: sshEndpoint, set when the machine has no
// public IPv4 of its own, else its IP at port 22.
func (s sshAccess) addr() string {
	if s.Endpoint != nil && *s.Endpoint != "" {
		return *s.Endpoint
	}
	if s.MachineIP != nil && *s.MachineIP != "" {
		return net.JoinHostPort(*s.MachineIP, "22")
	}
	return ""
}

// authorize installs a public key, in OpenSSH form, on a running sandbox
// (POST .../sshkey), and returns where its SSH server is and its host key,
// which changes at every resume and fork.
func (a *api) authorize(ctx context.Context, id, publicKey string) (sshAccess, error) {
	var answer sshAccess
	err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/sshkey", nil, nil, map[string]string{"key": publicKey}, &answer)
	return answer, err
}

// limits is what Boat allows the account now (GET /limits, LimitsFields).
type limits struct {
	CanStart           bool    `json:"canStart"`
	CheckoutRequired   bool    `json:"checkoutRequired"`
	StartBlockedReason *string `json:"startBlockedReason"`
	ActiveSandboxes    int     `json:"activeSandboxes"`
	MaxActiveSandboxes int     `json:"maxActiveSandboxes"`
	// Features is each plan feature and whether the account has it
	// (?include=features).
	Features []struct {
		Key       string `json:"key"`
		Available bool   `json:"available"`
	} `json:"features"`
}

// featureNetworkControls is the plan feature Boat's network policy needs,
// as a plan_required answer's perk and the limits' features name it.
const featureNetworkControls = "networkControls"

// lacks is whether the account's plan is known to be without a feature: a
// feature Boat doesn't list is not known to be missing.
func (l limits) lacks(key string) bool {
	for _, f := range l.Features {
		if f.Key == key {
			return !f.Available
		}
	}
	return false
}

func (a *api) limits(ctx context.Context) (limits, error) {
	var l limits
	err := a.call(ctx, http.MethodGet, "/limits", url.Values{"include": {"features"}}, nil, nil, &l)
	return l, err
}

// hosted is a sandbox port Boat serves at a public HTTPS URL
// (HostPortResponse). The URL is a secret: it holds the port's token in its
// _token query parameter.
type hosted struct {
	URL       string `json:"url"`
	Protected bool   `json:"isProtected"`
	Access    string `json:"access"`
	Localhost bool   `json:"localhost"`
}

// host routes a sandbox's port to a public HTTPS URL, gated by the port's
// token, and relayed to a service that listens on the guest's loopback
// alone (POST .../host, localhost: true). Boat answers the same URL and
// token at every call for a sandbox and port, and mints no other.
func (a *api) host(ctx context.Context, id string, port uint32) (hosted, error) {
	var answer hosted
	body := map[string]any{"port": port, "localhost": true}
	err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/host", nil, nil, body, &answer)
	return answer, err
}

// Boat's outbound network modes (NetworkPolicyRequest.mode): deny opens no
// connection, allow only those to the entries of allow, open any, and
// environment drops a sandbox's own policy for its environment's, which is
// open where the account sets none.
const (
	netDeny        = "deny"
	netAllow       = "allow"
	netOpen        = "open"
	netEnvironment = "environment"
)

// netPending is a policy Boat has saved and the sandbox's host does not
// enforce yet: a stopped sandbox's until its next start.
const netPending = "pending"

// netEnforced is a policy the sandbox's host confirmed, and netNone the
// status of a sandbox with no policy to enforce (open).
const (
	netEnforced = "enforced"
	netNone     = "none"
)

// networkPolicy is a sandbox's outbound policy as the driver sends it
// (NetworkPolicyRequest): the inbound side is never named, so it stays as
// Boat has it, and the driver's SSH keeps working (Boat stops SSH only for
// an inbound of boat-only).
type networkPolicy struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow,omitempty"`
}

// sandboxNetwork is a sandbox's policy as Boat reports it (SandboxNetwork).
type sandboxNetwork struct {
	Mode   string   `json:"mode"`
	Allow  []string `json:"allow"`
	Status string   `json:"status"`
	// Source is where the policy comes from: the sandbox's own
	// (netSourceSandbox), or its environment's or Boat's default, which a
	// sandbox sent no policy, or environment, follows.
	Source string `json:"source"`
}

// netSourceSandbox is a policy a sandbox holds of its own, as against one
// it follows from its environment.
const netSourceSandbox = "sandbox"

// netSourceEnvironment and netSourceDefault are the sources of a policy a
// sandbox follows rather than holds.
const (
	netSourceEnvironment = "environment"
	netSourceDefault     = "default"
)

// own is whether the policy is the sandbox's own. Only Boat's environment
// and default sources are taken for another's: one with no source, or a
// source the driver doesn't know, is the sandbox's own where it limits
// anything, so a fence is never mistaken for an environment's.
func (n sandboxNetwork) own() bool {
	switch n.Source {
	case netSourceEnvironment, netSourceDefault:
		return false
	case netSourceSandbox:
		return true
	}
	return n.Mode != netOpen
}

// network reads a sandbox's policy (GET /sandboxes/{id}/network).
func (a *api) network(ctx context.Context, id string) (sandboxNetwork, error) {
	var answer struct {
		Network sandboxNetwork `json:"network"`
	}
	err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id)+"/network", nil, nil, nil, &answer)
	return answer.Network, err
}

// setNetwork replaces a sandbox's outbound policy (PUT
// /sandboxes/{id}/network), on a running or a stopped sandbox: a stopped
// one's reads pending until its next start. Sending it again is the same
// policy, so a retry is safe.
func (a *api) setNetwork(ctx context.Context, id string, p networkPolicy) (sandboxNetwork, error) {
	var answer struct {
		Network sandboxNetwork `json:"network"`
	}
	err := a.call(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/network", nil, nil, p, &answer)
	return answer.Network, err
}
