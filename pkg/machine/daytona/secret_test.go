package daytona

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays drives the driver through an
// embedder's dialer against the fake at a baseUrl, on the control plane and
// the toolbox, and checks that every request that carried the key did so
// only as machine.SecretSends says: at its host, below its path, in its
// header after its prefix; that every toolbox request carried a token of
// its own sandbox, never the key; and that the dialer made every
// connection.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	config := json.RawMessage(`{"region":"us-east","baseUrl":"` + f.srv.URL + `"}`)
	sends, err := machine.SecretSends("daytona", config)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(f.srv.URL, "http://")
	var (
		mu     sync.Mutex
		dialed []string
	)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey}), Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 0
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec: %d, %v", code, err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	toolbox := false
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.requests {
		if strings.HasPrefix(req.path, "/toolbox/") {
			toolbox = true
			if strings.Contains(req.auth, fakeKey) {
				t.Errorf("the key went to the toolbox: %s", req.path)
			}
			continue
		}
		declared := false
		for _, s := range sends["apiKey"] {
			declared = declared || hostMatches(s.Hosts, req.host) && strings.HasPrefix(req.path, s.Path) && req.auth == s.ValuePrefix+fakeKey
		}
		if !declared {
			t.Errorf("a request the definition does not declare: %s %s %q", req.host, req.path, req.auth)
		}
	}
	if !toolbox {
		t.Error("no request reached the toolbox")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, addr := range dialed {
		if addr != host {
			t.Errorf("dialed %s, want only %s", addr, host)
		}
	}
	if len(dialed) == 0 {
		t.Error("the embedder's dialer made no connection")
	}
}

// hostMatches reports whether a request's host is one a send names.
func hostMatches(hosts []string, host string) bool {
	for _, h := range hosts {
		if h == host || strings.TrimSuffix(h, ":80") == host {
			return true
		}
	}
	return false
}

// TestTheDefaultKeyGoesToDaytonaAlone checks that, with no baseUrl, the key
// is declared for Daytona's API host alone, and that the driver calls it
// there.
func TestTheDefaultKeyGoesToDaytonaAlone(t *testing.T) {
	sends, err := machine.SecretSends("daytona", json.RawMessage(`{"region":"us-east"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(sends["apiKey"]) != 1 || len(sends["apiKey"][0].Hosts) != 1 || sends["apiKey"][0].Hosts[0] != apiHost {
		t.Fatalf("the key is declared for %+v, want %s alone", sends["apiKey"], apiHost)
	}
	cfg, err := decode(json.RawMessage(`{"region":"us-east"}`))
	if err != nil {
		t.Fatal(err)
	}
	if a := newAPI(cfg, nil, nil); a.base != defaultBaseURL {
		t.Fatalf("the driver calls %s, want %s", a.base, defaultBaseURL)
	}
}

// TestTheClientSpeaksHTTP1 checks the driver's client never speaks
// HTTP/2, over which one undrained output stream would hold up every call
// sharing its connection.
func TestTheClientSpeaksHTTP1(t *testing.T) {
	d, err := New(machine.Config{DriverConfig: json.RawMessage(`{"region":"us-east"}`)})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := d.api.http.Transport.(*http.Transport)
	if !ok || tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 || !slices.Equal(tr.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("the client's transport may speak HTTP/2: %+v", tr)
	}
}

// TestNoRedirectCarriesACredential: a control plane, or a toolbox, that
// answers with a redirect to the same hostname at another port, which Go's
// own policy would follow with Authorization, is not followed, and the
// call fails: neither the key nor a toolbox token reaches the redirect's
// target.
func TestNoRedirectCarriesACredential(t *testing.T) {
	var (
		mu     sync.Mutex
		caught []string
	)
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		caught = append(caught, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(trap.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, trap.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the test redirects to its own trap on purpose
	}))
	t.Cleanup(redirect.Close)
	ctx := t.Context()

	// The control plane.
	config := json.RawMessage(`{"region":"us-east","baseUrl":"` + redirect.URL + `"}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "dtn_synthetic"})})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(ctx); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Fatalf("check through a redirect: %v, want the redirect refused", err)
	}

	// The toolbox.
	f := newFakeAPI(t, t.TempDir())
	fd := f.driver(t, "p", "")
	inst, err := fd.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.toolboxURL = redirect.URL + "/toolbox"
	f.mu.Unlock()
	fd.api.dropToken(inst.ID)
	m, err := fd.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Fatalf("exec through a redirect: %v, want the redirect refused", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(caught) > 0 {
		t.Fatalf("a redirect was followed: %q", caught)
	}
}
