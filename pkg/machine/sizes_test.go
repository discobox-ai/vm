package machine_test

import (
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	_ "github.com/discobox-ai/vm/pkg/machine/drivers"
)

// TestSizes holds which drivers declare that they size a machine
// (Definition.Sizes): every one. The conformance suite holds a
// declaring driver to it, reading back the size its provider applied
// (machinetest.Config.Size); one that stops applying a size is taken out
// of this list, and an embedder then refuses a size for it.
func TestSizes(t *testing.T) {
	sizes := map[string]bool{"archil": true, "boat": true, "boxd": true, "daytona": true, "docker": true, "fake": true, "hcs": true, "libkrun": true, "vz": true}
	for _, name := range machine.Names() {
		if name == testDriver {
			continue
		}
		t.Run(name, func(t *testing.T) {
			def, err := machine.DefinitionOf(name)
			if err != nil {
				t.Fatal(err)
			}
			w, ok := sizes[name]
			if !ok {
				t.Fatalf("%s is not in the list", name)
			}
			if def.Sizes != w {
				t.Errorf("%s: sizes a machine %t, want %t", name, def.Sizes, w)
			}
		})
	}
}
