//go:build !windows && !darwin

package tokenfile

import "os"

// checkHost has nothing to add: the mode of a file bounds its access list.
func checkHost(*os.File) error { return nil }
