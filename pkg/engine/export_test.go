package engine

import (
	"testing"
	"time"
)

// SetKillBudget sets how long a forced stop may take on a driver that
// reports no Capabilities.KillLimit, for the length of t.
func SetKillBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := defaultKillBudget
	defaultKillBudget = d
	t.Cleanup(func() { defaultKillBudget = old })
}
