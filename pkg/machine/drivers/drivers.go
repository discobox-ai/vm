// Package drivers links every driver this OS can run into the binary. Import it
// for its side effects; the build-tagged files decide what that means per OS.
package drivers

import (
	// archil's hypervisor is in the cloud, so every host can drive it.
	_ "github.com/discobox-ai/vm/pkg/machine/archil"
	// boat's sandboxes are in the cloud too.
	_ "github.com/discobox-ai/vm/pkg/machine/boat"
	// boxd's hypervisor is in the cloud too.
	_ "github.com/discobox-ai/vm/pkg/machine/boxd"
	// daytona's sandboxes are in the cloud too.
	_ "github.com/discobox-ai/vm/pkg/machine/daytona"
	// docker's daemon may be on another host, or in Docker Desktop's VM, so
	// every host can drive it too.
	_ "github.com/discobox-ai/vm/pkg/machine/docker"
	// The fake driver is in every build: it is what CI and the neutral tests
	// boot, on every OS.
	_ "github.com/discobox-ai/vm/pkg/machine/fake"
)
