//go:build unix

package fake

import (
	"os"
	"path/filepath"
	"testing"
)

// A socket directory that others can write in, or a link to one, is refused,
// and keeps no VM from being removed.
func TestServiceSocketDirOthersCanUse(t *testing.T) {
	base := t.TempDir()
	open, link := filepath.Join(base, "open"), filepath.Join(base, "link")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil { //nolint:gosec // G302: the directory under test
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	for _, tmp := range []string{open, link} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, serviceSocketName), []byte(filepath.Join(tmp, "s")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := makeServiceDir(dir); err == nil {
			t.Errorf("%s was not refused", tmp)
		}
		if err := removeServiceDir(dir); err != nil {
			t.Errorf("remove a VM whose socket directory is %s: %v", tmp, err)
		}
		if _, err := os.Lstat(tmp); err != nil {
			t.Errorf("%s, which is not the VM's: %v", tmp, err)
		}
	}
}
