package boxd

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// TestAProcessThatExitsWithItsStdinOpenIsReported: the fake reports a
// command's exit whether or not its stdin was closed.
func TestAProcessThatExitsWithItsStdinOpenIsReported(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake runs commands in a Linux guest")
	}
	d, _ := fakeDriver(t, t.TempDir())
	api, err := d.api.API(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	created, err := api.CreateVm(ctx, &boxdapi.CreateVmRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := newVM(api, vmRef{ID: created.GetVmId(), Name: created.GetName()})
	defer m.stop()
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
