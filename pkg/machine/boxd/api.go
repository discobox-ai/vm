package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

const (
	// APIKeyEnv is a boxd API key (bxd_...), from `boxd auth keys create`.
	// BOXD_TOKEN, which the boxd CLI reads, is accepted too, and may hold a
	// key or an already-exchanged JWT.
	APIKeyEnv = "BOXD_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	TokenEnv  = "BOXD_TOKEN"

	// apiKeyPrefix starts a boxd API key, which the driver exchanges for a
	// token; anything else is taken to be a token already.
	apiKeyPrefix = "bxd_"
	// serviceName is boxd's gRPC service, every call's path's first part.
	serviceName = "boxd.api.v1.BoxdApi"
)

// errNoCredentials names the fix, since Check is where a user meets it first.
var errNoCredentials = fmt.Errorf("boxd: no credentials: set %s to an API key from `boxd auth keys create disco-vm`, or, on a boxd machine that is not isolated, turn on inMachine (%s)", APIKeyEnv, InMachineEnv)

// client is boxd's API, dialed lazily: the home endpoint (addr), which
// answers account and API key calls and lists the regions, and the region's
// endpoint, where calls on machines and snapshots go. Construction touches
// nothing, so `disco-vm info` can list the driver on a host with no account.
type client struct {
	addr     string
	tokenURL string
	// region is the boxd region ID the driver's machines and snapshots live
	// in, which the configuration requires.
	region string
	// keys is asked for the key on every call, so a key replaced where it
	// reads is used from the next one. With none, vm, the in-machine token,
	// is the credential where the configuration's inMachine asks for it.
	keys machine.KeySource
	vm   *vmToken
	// creds secure every connection, and connect, when set, dials it: the
	// embedder's dialer, or else a SOCKS5 ALL_PROXY's; nil is gRPC's own,
	// which takes HTTPS_PROXY. proxyErr is an ALL_PROXY that could not be
	// used.
	creds    credentials.TransportCredentials
	connect  func(context.Context, string) (net.Conn, error)
	proxyErr error
	// http makes the token exchange (machine.Config.HTTPTransport).
	http *http.Client

	dialMu sync.Mutex
	// conns are the endpoints dialed, by address.
	conns map[string]*grpc.ClientConn
	// regional is the region's endpoint, once ListRegions has named it.
	regional boxdapi.BoxdApiClient

	mu sync.Mutex
	// jwt is exchanged from the API key jwtFor, and lives until expires.
	jwt     string
	jwtFor  string
	expires time.Time
}

// newClient is a client of the cluster conf names, calling it with
// cfg.Keys, or, where that is nil and conf.InMachine is set, the machine's
// in-machine token, and connecting as cfg says: through cfg.Dial, reading no proxy
// variable, or, where it is nil, as gRPC and net/http do, with a SOCKS5
// ALL_PROXY honored too.
func newClient(conf Config, cfg machine.Config) *client {
	c := &client{
		addr:     conf.Addr,
		tokenURL: conf.TokenURL,
		region:   conf.Region,
		keys:     cfg.Keys,
		creds:    credentials.NewTLS(cfg.TLSConfig()),
		http:     &http.Client{Transport: cfg.HTTPTransport()},
	}
	if c.keys == nil && conf.InMachine {
		c.vm = newVMToken(cfg)
	}
	if dial := cfg.Dial; dial != nil {
		c.connect = func(ctx context.Context, addr string) (net.Conn, error) { return dial(ctx, "tcp", addr) }
		return c
	}
	c.connect, c.proxyErr = socksDialer()
	return c
}

// Account is the API at the home endpoint, where account and API key calls
// go whatever the region.
func (c *client) Account() (boxdapi.BoxdApiClient, error) { return c.dial(c.addr) }

// API is the API at the region's endpoint, where calls on machines and
// snapshots go: the one ListRegions names for it (the home endpoint itself
// for the home region), asked once it answers.
func (c *client) API(ctx context.Context) (boxdapi.BoxdApiClient, error) {
	c.dialMu.Lock()
	api := c.regional
	c.dialMu.Unlock()
	if api != nil {
		return api, nil
	}
	addr, err := c.regionAddr(ctx)
	if err != nil {
		return nil, err
	}
	if api, err = c.dial(addr); err != nil {
		return nil, err
	}
	c.dialMu.Lock()
	c.regional = api
	c.dialMu.Unlock()
	return api, nil
}

// regionAddr is the endpoint of the region, which the key's org must have
// enabled. A failure is not kept, so the next call asks again.
func (c *client) regionAddr(ctx context.Context) (string, error) {
	home, err := c.Account()
	if err != nil {
		return "", err
	}
	list, err := home.ListRegions(ctx, &boxdapi.ListRegionsRequest{})
	if err != nil {
		return "", fmt.Errorf("boxd: list regions at %s: %w", c.addr, err)
	}
	var ids []string
	for _, r := range list.GetRegions() {
		ids = append(ids, r.GetId())
		if r.GetId() != c.region {
			continue
		}
		if state := r.GetOrgState(); state != "" && state != "enabled" {
			return "", fmt.Errorf("boxd: region %s is %s for this key's org, not enabled: an org admin can ask boxd for it", c.region, state)
		}
		if r.GetId() == list.GetThisRegion() {
			return c.addr, nil
		}
		return endpointAddr(r.GetApiEndpoint(), c.addr)
	}
	return "", fmt.Errorf("boxd: no region %q at %s (it has %s)", c.region, c.addr, strings.Join(ids, ", "))
}

// endpointAddr is a region's api_endpoint as a host and port to dial. boxd
// documents one as a host and port (nyc.boxd.sh:9443); a URL is taken as
// its host, at its scheme's port when it names none, and a bare host at the
// home endpoint's port.
func endpointAddr(endpoint, home string) (string, error) {
	addr := endpoint
	if strings.Contains(addr, "://") {
		u, err := url.Parse(addr)
		if err != nil {
			return "", fmt.Errorf("boxd: region endpoint %q: %w", endpoint, err)
		}
		if u.Hostname() == "" {
			return "", fmt.Errorf("boxd: region endpoint %q names no host", endpoint)
		}
		port := u.Port()
		if port == "" {
			if port = map[string]string{"https": "443", "http": "80"}[u.Scheme]; port == "" {
				return "", fmt.Errorf("boxd: region endpoint %q names no port", endpoint)
			}
		}
		return net.JoinHostPort(u.Hostname(), port), nil
	}
	if addr == "" {
		return "", fmt.Errorf("boxd: region endpoint %q names no host", endpoint)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		_, port, herr := net.SplitHostPort(home)
		if herr != nil {
			return "", fmt.Errorf("boxd: region endpoint %q names no port: %w", endpoint, err)
		}
		addr = net.JoinHostPort(addr, port)
	}
	return addr, nil
}

// dial returns the generated client for the endpoint at addr, dialing it on
// first use.
func (c *client) dial(addr string) (boxdapi.BoxdApiClient, error) {
	if c.proxyErr != nil {
		return nil, c.proxyErr
	}
	c.dialMu.Lock()
	defer c.dialMu.Unlock()
	if conn, ok := c.conns[addr]; ok {
		return boxdapi.NewBoxdApiClient(conn), nil
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(c.creds)}
	// Debugging first, so a call its key refuses is reported too.
	opts = append(opts, debugOptions()...)
	opts = append(opts, c.authOptions()...)
	target := addr
	if c.connect != nil {
		// passthrough hands the dialer the host name, as socks5h means and
		// as an embedder's check at dial needs: gRPC's own resolver would
		// look it up here first.
		opts = append(opts, grpc.WithContextDialer(c.connect))
		target = "passthrough:///" + addr
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, err
	}
	if c.conns == nil {
		c.conns = map[string]*grpc.ClientConn{}
	}
	c.conns[addr] = conn
	return boxdapi.NewBoxdApiClient(conn), nil
}

// authOptions have every call carry a JWT, exchanged from the API key and
// renewed before it expires. They are interceptors, not per-RPC credentials,
// whose errors gRPC flattens to a status: a key that is missing or refused
// reaches the caller as errNoCredentials or machine.ErrUnauthorized, and so
// does boxd's Unauthenticated answer to a call.
func (c *client) authOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx, err := c.authorize(ctx)
			if err != nil {
				return err
			}
			return c.refused(invoker(ctx, method, req, reply, cc, opts...))
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			ctx, err := c.authorize(ctx)
			if err != nil {
				return nil, err
			}
			stream, err := streamer(ctx, desc, cc, method, opts...)
			if err != nil {
				return nil, c.refused(err)
			}
			return &refusedStream{ClientStream: stream, c: c}, nil
		}),
	}
}

// bearerKey is the context key of withBearer's token.
type bearerKey struct{}

// withBearer has the calls made with ctx carry bearer, not the token of
// whatever key the source answers when they are made.
func withBearer(ctx context.Context, bearer string) context.Context {
	return context.WithValue(ctx, bearerKey{}, bearer)
}

// authorize is ctx carrying the bearer of the key's JWT, or withBearer's.
func (c *client) authorize(ctx context.Context) (context.Context, error) {
	token, ok := ctx.Value(bearerKey{}).(string)
	if !ok {
		cred, err := c.credential(ctx)
		if err != nil {
			return nil, err
		}
		token = cred.bearer
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), nil
}

// refused marks boxd's Unauthenticated answer as machine.ErrUnauthorized,
// keeping its status, and drops the JWT it was sent with, so the next call
// exchanges the key, or mints an in-machine token, again rather than resend
// a JWT boxd no longer takes.
func (c *client) refused(err error) error {
	if status.Code(err) != codes.Unauthenticated {
		return err
	}
	c.mu.Lock()
	c.jwt = ""
	c.mu.Unlock()
	if c.vm != nil {
		c.vm.drop()
	}
	return fmt.Errorf("%w: %w", err, machine.ErrUnauthorized)
}

// refusedStream is a stream whose Unauthenticated answer, which boxd gives
// on a message rather than at its start, is marked as a call's is.
type refusedStream struct {
	grpc.ClientStream
	c *client
}

func (s *refusedStream) RecvMsg(m any) error { return s.c.refused(s.ClientStream.RecvMsg(m)) }
func (s *refusedStream) SendMsg(m any) error { return s.c.refused(s.ClientStream.SendMsg(m)) }
func (s *refusedStream) CloseSend() error    { return s.c.refused(s.ClientStream.CloseSend()) }

func (s *refusedStream) Header() (metadata.MD, error) {
	md, err := s.ClientStream.Header()
	return md, s.c.refused(err)
}

// secret is the key's secret for the next call.
func (c *client) secret(ctx context.Context) (string, error) {
	if c.keys == nil {
		return "", errNoCredentials
	}
	key, err := c.keys(ctx)
	if err != nil {
		return "", fmt.Errorf("boxd: key: %w", err)
	}
	secret := strings.TrimSpace(key.Secret)
	if secret == "" {
		return "", errNoCredentials
	}
	return secret, nil
}

// credential is what a call is made with.
type credential struct {
	// id tells one credential from another: the key's secret, whatever token
	// it is exchanged for, or an in-machine token itself, since the machine
	// may have been shared, or made private, since the last was minted.
	id string
	// bearer is the token a call carries.
	bearer string
}

// credential is the credential for the next call. An API key (bxd_...) is exchanged for
// a JWT that lives an hour, again whenever the key changes; anything else is
// taken to be a JWT already. With no key source and inMachine, it is the
// machine's in-machine token.
func (c *client) credential(ctx context.Context) (credential, error) {
	if c.vm != nil {
		token, err := c.vm.get(ctx)
		return credential{id: token, bearer: token}, err
	}
	secret, err := c.secret(ctx)
	if err != nil {
		return credential{}, err
	}
	if !strings.HasPrefix(secret, apiKeyPrefix) {
		return credential{id: secret, bearer: secret}, nil
	}
	token, err := c.exchange(ctx, secret)
	return credential{id: secret, bearer: token}, err
}

// exchange is the JWT of an API key: the one kept for it, or a new one when
// that has under five minutes left.
func (c *client) exchange(ctx context.Context, secret string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jwt != "" && c.jwtFor == secret && time.Until(c.expires) > 5*time.Minute {
		return c.jwt, nil
	}
	body, err := json.Marshal(map[string]string{"api_key": secret})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	started := time.Now()
	resp, err := c.http.Do(req)
	machine.DebugCall(started, err, "boxd POST %s", c.tokenURL)
	if err != nil {
		return "", fmt.Errorf("boxd: exchange API key: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("boxd: exchange API key: %s: %s", resp.Status, bytes.TrimSpace(msg))
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			err = fmt.Errorf("%w: %w", err, machine.ErrUnauthorized)
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			// boxd's console, or its gateway, cannot serve the exchange for
			// now (it answers 504 while it cannot reach the home region). A
			// 500 or a 429 is boxd answering, and stays its own error.
			err = fmt.Errorf("%w: %w", err, machine.ErrUnavailable)
		}
		return "", err
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("boxd: exchange API key: %w", err)
	}
	if out.Token == "" {
		return "", errors.New("boxd: exchange API key: no token in the answer")
	}
	c.jwt, c.jwtFor, c.expires = out.Token, secret, time.Unix(out.ExpiresAt, 0)
	return c.jwt, nil
}

// socksDialer honors a SOCKS5 ALL_PROXY (socks5:// or socks5h://), as curl
// does, where no embedder's dialer is set. Without one, gRPC takes
// HTTPS_PROXY by itself, through HTTP CONNECT. A proxy that intercepts TLS
// and does not offer HTTP/2 (ALPN h2) breaks gRPC there, while SOCKS passes
// the stream through untouched.
func socksDialer() (func(context.Context, string) (net.Conn, error), error) {
	raw := os.Getenv("ALL_PROXY")
	if raw == "" {
		raw = os.Getenv("all_proxy")
	}
	u, err := url.Parse(raw)
	if raw == "" || err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return nil, nil //nolint:nilerr // an ALL_PROXY that is not a SOCKS URL is not ours to honor; gRPC goes direct or through HTTPS_PROXY
	}
	var auth *proxy.Auth
	if u.User != nil {
		password, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: password}
	}
	socks, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("boxd: ALL_PROXY: %w", err)
	}
	viaSocks, ok := socks.(proxy.ContextDialer)
	if !ok {
		return nil, errors.New("boxd: ALL_PROXY: the SOCKS5 dialer cannot dial with a context")
	}
	return func(ctx context.Context, addr string) (net.Conn, error) {
		return viaSocks.DialContext(ctx, "tcp", addr)
	}, nil
}

func isNotFound(err error) bool { return status.Code(err) == codes.NotFound }
