package daytona

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays drives the client through an
// embedder's dialer against the fake at a baseUrl, on the control plane and
// the toolbox, and checks every request carried the key only as one of
// machine.SecretSends says: at its host, below its path, in its header after
// its prefix; and that the dialer made every connection.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	f := newFake(t)
	f.exec = func(string) (string, string, int) { return "", "", 0 }
	config := json.RawMessage(`{"region":"us","baseUrl":"` + f.srv.URL + `"}`)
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
	d, err := New(machine.Config{Pool: "p", Base: "linux-vm-test", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "dtn-test"}), Dial: dial})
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
	toolbox := false
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		parts := strings.SplitN(call, " ", 3)
		toolbox = toolbox || strings.HasPrefix(parts[1], "/toolbox/")
		declared := false
		for _, s := range sends["apiKey"] {
			declared = declared || parts[0] == s.Hosts[0] && strings.HasPrefix(parts[1], s.Path) && parts[2] == s.ValuePrefix+"dtn-test"
		}
		if !declared {
			t.Errorf("a request the definition does not declare: %s", call)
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

// TestTheToolboxKeyGoesWhereTheDefinitionSays: for every configuration, a
// toolbox URL the driver accepts, and so sends the key to, is one the
// definition's toolbox send names. An explicit baseUrl of Daytona's own URL
// is a baseUrl like any other: its toolbox is below it, not Daytona's
// toolbox proxy, which the definition then doesn't name.
func TestTheToolboxKeyGoesWhereTheDefinitionSays(t *testing.T) {
	proxies := []string{
		"https://" + toolboxHost + "/toolbox",
		defaultBaseURL + "/toolbox",
		"https://api.example/toolbox",
		"https://elsewhere.example/toolbox",
	}
	for _, base := range []string{"", defaultBaseURL, defaultBaseURL + "/", "https://api.example"} {
		config := json.RawMessage(`{"region":"us"}`)
		if base != "" {
			config = json.RawMessage(`{"region":"us","baseUrl":"` + base + `"}`)
		}
		sends, err := machine.SecretSends("daytona", config)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := decode(config)
		if err != nil {
			t.Fatal(err)
		}
		a := newAPI(cfg, nil, nil)
		accepted := 0
		for _, proxy := range proxies {
			got, err := a.toolboxBase(sandbox{ID: "sb", ToolboxProxyURL: proxy})
			if err != nil {
				continue
			}
			accepted++
			u, err := url.Parse(got)
			if err != nil {
				t.Fatal(err)
			}
			declared := false
			for _, s := range sends["apiKey"] {
				declared = declared || slices.Contains(s.Hosts, u.Host+":443") && strings.HasPrefix(u.Path+"/", s.Path)
			}
			if !declared {
				t.Errorf("baseUrl %q: the key would go to %s, which the definition doesn't name (%+v)", base, got, sends["apiKey"])
			}
		}
		if accepted != 1 {
			t.Errorf("baseUrl %q: %d of the toolbox URLs accepted, want exactly 1", base, accepted)
		}
	}
}
