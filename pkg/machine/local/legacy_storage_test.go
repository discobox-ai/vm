package local_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

func TestLegacyStorageBlocksLocalLifecycle(t *testing.T) {
	for _, signal := range []struct {
		name      string
		recordKey string
	}{
		{name: "data", recordKey: "data"},
		{name: "cache", recordKey: "cache"},
		{name: "upgrading", recordKey: "upgrading"},
		{name: "machine.next"},
		{name: "machine.old"},
		{name: "next.ready"},
	} {
		t.Run(signal.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			d, err := local.New(machine.Config{Dir: root}, &fake.Hypervisor{BaseName: "stock"})
			if err != nil {
				t.Fatal(err)
			}
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "legacy"})
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "instances", inst.ID)
			record := filepath.Join(dir, "instance.json")
			raw, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			var artifact string
			if signal.recordKey != "" {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				fields[signal.recordKey] = json.RawMessage("{}")
				raw, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(record, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				artifact = filepath.Join(dir, signal.name)
				if err := os.WriteFile(artifact, []byte("keep legacy root"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, startErr := d.Start(ctx, inst, machine.BootOptions{})
			_, bootErr := d.Boot(ctx, inst, machine.BootOptions{})
			_, commitErr := d.Commit(ctx, inst)
			_, copyErr := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &inst})
			destroyErr := d.Destroy(ctx, inst)
			for name, err := range map[string]error{"start": startErr, "boot": bootErr, "commit": commitErr, "clone": copyErr, "destroy": destroyErr} {
				if !errors.Is(err, machine.ErrUnsupported) {
					t.Errorf("%s: %v, want ErrUnsupported", name, err)
				}
			}
			if found, err := os.ReadFile(record); err != nil || string(found) != string(raw) {
				t.Fatalf("legacy record changed: %s, %v", found, err)
			}
			if artifact != "" {
				if found, err := os.ReadFile(artifact); err != nil || string(found) != "keep legacy root" {
					t.Fatalf("legacy artifact changed: %s, %v", found, err)
				}
			}
		})
	}
}
