package engine_test

import (
	"context"
	"errors"
	"testing"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

func TestUpgradePreservesRoot(t *testing.T) {
	ctx := context.Background()
	e, err := engine.Open(fakeDriver(t, t.TempDir(), ""), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Install(ctx, "base", engine.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	inst, err := e.Create(ctx, engine.CreateOptions{Name: "workspace", From: "base"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Upgrade(ctx, inst.Name, engine.UpgradeOptions{}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("upgrade: %v", err)
	}
	got, err := e.Get(ctx, inst.Name)
	if err != nil || got.ID != inst.ID {
		t.Fatalf("workspace changed: %+v, %v", got, err)
	}
}
