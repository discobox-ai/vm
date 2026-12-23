package served_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/served"
)

// orphanThenLater leaves an interrupted install of the pool "served" in dir,
// whose name "taken" a later VM holds now, as an older disco-vm's stale claim
// let it: the orphan has its record and no claim on the name.
func orphanThenLater(t *testing.T, dir string, server machine.Driver) (orphan, later machine.Instance) {
	t.Helper()
	gone := exec.CommandContext(t.Context(), "go", "version")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	const id = "orphan00001"
	if err := os.MkdirAll(filepath.Join(dir, "instances", id), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"id": id, "name": "taken", "pool": "served", "guestOS": runtime.GOOS,
		"created": time.Now().UTC(), "pid": gone.Process.Pid,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instances", id, "installing.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	later, err = server.Create(t.Context(), machine.InstanceSpec{Name: "taken"})
	if err != nil {
		t.Fatal(err)
	}
	all, err := server.Instances(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range all {
		if inst.ID == id && inst.Interrupted {
			return inst, later
		}
	}
	t.Fatalf("instances = %+v, want the interrupted install %s", all, id)
	return orphan, later
}

// Removing an interrupted install by its ID leaves the later VM of its name.
func TestRemovingByIDLeavesALaterVMOfTheName(t *testing.T) {
	dir := t.TempDir()
	server := fakeDriver(t, agent(t), dir, "served")
	orphan, later := orphanThenLater(t, dir, server)
	d := client(t, serve(t, server, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields}), "v1")

	err := d.Destroy(t.Context(), orphan)
	got, getErr := server.Instance(t.Context(), "taken")
	if getErr != nil || got.ID != later.ID {
		t.Fatalf("after removing %s by ID (error %v), the VM taken is %q, %v; want %s", orphan.ID, err, got.ID, getErr, later.ID)
	}
	gone(t, server, orphan, err)
}

// Nor does a forced removal of it stop the later VM, running under its name.
func TestForceRemovingByIDLeavesALaterVMRunning(t *testing.T) {
	dir := t.TempDir()
	server := fakeDriver(t, agent(t), dir, "served")
	orphan, later := orphanThenLater(t, dir, server)
	m, err := server.Start(t.Context(), later, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Not t.Context(), which is done by now: the shim has to be gone before
	// Windows will remove the directory it holds a lock in.
	t.Cleanup(func() {
		if err := m.Kill(context.Background()); err != nil {
			t.Error(err)
		}
		if err := server.Destroy(context.Background(), later); err != nil {
			t.Error(err)
		}
	})
	d := client(t, serve(t, server, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields}), "v1")

	e := &engine.Engine{Driver: d}
	removeErr := e.Remove(t.Context(), orphan, true)
	state, err := server.State(t.Context(), later)
	if err != nil || state != machine.StateRunning {
		t.Fatalf("after removing %s by force (error %v), the later VM is %q, %v; want running", orphan.ID, removeErr, state, err)
	}
	gone(t, server, orphan, removeErr)
}

// gone fails the test unless removing inst succeeded and the server no longer
// lists it. A removal that answered not found would succeed on the client too.
func gone(t *testing.T, server machine.Driver, inst machine.Instance, removeErr error) {
	t.Helper()
	if removeErr != nil {
		t.Fatalf("removing %s: %v", inst.ID, removeErr)
	}
	all, err := server.Instances(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(all, func(i machine.Instance) bool { return i.ID == inst.ID }) {
		t.Fatalf("instances = %+v, want %s gone", all, inst.ID)
	}
}
