package engine

import (
	"testing"
	"time"
)

// SetKillBudget sets how long a forced stop may take, for the length of t.
func SetKillBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := killBudget
	killBudget = d
	t.Cleanup(func() { killBudget = old })
}
