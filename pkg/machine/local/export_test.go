package local

import "time"

// SetDestroyKillLimit bounds a removal's kill at limit until the function
// it returns is called.
func SetDestroyKillLimit(limit time.Duration) (restore func()) {
	was := destroyKillLimit
	destroyKillLimit = limit
	return func() { destroyKillLimit = was }
}
