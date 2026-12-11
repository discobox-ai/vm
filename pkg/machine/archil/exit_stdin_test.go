package archil

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestAProcessThatExitsWithItsStdinOpenIsReported: the fake reports a
// command's exit whether or not its stdin was closed.
func TestAProcessThatExitsWithItsStdinOpenIsReported(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "p", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"sh", "-c", "echo up"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	type exit struct {
		code int
		err  error
	}
	ended := make(chan exit, 1)
	go func() {
		code, err := p.Wait(nil, nil)
		ended <- exit{code, err}
	}()
	select {
	case e := <-ended:
		if e.code != 0 || e.err != nil {
			t.Fatalf("Wait = %d, %v, want 0, nil", e.code, e.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit within 10s of a command that exits on its own, its stdin left open")
	}
}
