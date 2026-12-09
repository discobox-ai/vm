package local_test

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func buildAgent(t *testing.T) string {
	t.Helper()
	agent := filepath.Join(t.TempDir(), "disco-vm")
	if runtime.GOOS == "windows" {
		agent += ".exe"
	}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", agent, "../../../cmd/disco-vm").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return agent
}
