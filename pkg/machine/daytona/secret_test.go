package daytona

import (
	"context"
	"encoding/json"
	"net"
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
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "dtn-test"}), Dial: dial})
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
