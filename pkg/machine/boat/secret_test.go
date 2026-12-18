package boat

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// recordingDial is an embedder's dialer that records every address dialed.
type recordingDial struct {
	mu     sync.Mutex
	dialed []string
}

func (r *recordingDial) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	r.mu.Lock()
	r.dialed = append(r.dialed, addr)
	r.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func (r *recordingDial) addrs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.dialed)
}

// TestTheKeyGoesWhereTheDefinitionSays calls Boat's API at a baseUrl through
// an embedder's dialer, and checks the key arrived only as
// machine.SecretSends says: at its host, below its path, in its header with
// its prefix; and that the dialer made every connection.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	const key = "boat_the-real-key" //nolint:gosec // G101: a stand-in, no credential
	var (
		mu    sync.Mutex
		calls []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/limits") {
			_, _ = w.Write([]byte(`{"canStart":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"sandboxes":[],"pageInfo":{"hasMore":false}}`))
	}))
	t.Cleanup(srv.Close)
	config := json.RawMessage(`{"baseUrl":"` + srv.URL + `"}`)
	sends, err := machine.SecretSends("boat", config)
	if err != nil {
		t.Fatal(err)
	}
	send := sends["apiKey"][0]
	rec := &recordingDial{}
	d, err := New(machine.Config{DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: key}), Dial: rec.dial})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.api.network(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.api.setNetwork(t.Context(), "sb", networkPolicy{Mode: netDeny}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("calls %q, want the listing, the limits, and a policy read and written", calls)
	}
	for _, c := range calls {
		host, rest, _ := strings.Cut(c, " ")
		path, auth, _ := strings.Cut(rest, " ")
		if host != send.Hosts[0] || !strings.HasPrefix(path, send.Path) || auth != send.ValuePrefix+key {
			t.Errorf("call %q, want host %s, below %s, %s%s", c, send.Hosts[0], send.Path, send.ValuePrefix, key)
		}
	}
	if addrs := rec.addrs(); len(addrs) == 0 || slices.ContainsFunc(addrs, func(a string) bool { return a != send.Hosts[0] }) {
		t.Errorf("dialed %v, want %s alone", addrs, send.Hosts[0])
	}
}

// TestTheGuestIsDialedThroughTheEmbeddersDialer: the SSH connection to a
// guest is the embedder's dialer's too, and carries no API key: the fake's
// SSH server lets in only the driver's own key.
func TestTheGuestIsDialedThroughTheEmbeddersDialer(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	rec := &recordingDial{}
	d, err := New(machine.Config{Pool: "p", DriverConfig: json.RawMessage(`{"baseUrl":"` + f.srv.URL + `"}`),
		Keys: machine.StaticKey(machine.Key{Secret: fakeKey}), Dial: rec.dial})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = f.driver(t, "p").poll
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	sshAddr := f.sshOf(t, inst.ID).addr()
	api := strings.TrimPrefix(f.srv.URL, "http://")
	addrs := rec.addrs()
	if !slices.Contains(addrs, sshAddr) || !slices.Contains(addrs, api) {
		t.Fatalf("dialed %v, want the API at %s and the guest's SSH server at %s", addrs, api, sshAddr)
	}
	if slices.ContainsFunc(addrs, func(a string) bool { return a != sshAddr && a != api }) {
		t.Fatalf("dialed %v: something else than the API and the guest", addrs)
	}
}

// TestTheDialerCanRefuse: an embedder's dialer that refuses Boat's API
// refuses the driver's call there.
func TestTheDialerCanRefuse(t *testing.T) {
	refused := errors.New("not a host this embedder lets the driver reach")
	d, err := New(machine.Config{Keys: machine.StaticKey(machine.Key{Secret: "k"}),
		Dial: func(context.Context, string, string) (net.Conn, error) { return nil, refused }})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err == nil || !strings.Contains(err.Error(), refused.Error()) {
		t.Fatalf("Check through a refusing dialer: %v", err)
	}
}
