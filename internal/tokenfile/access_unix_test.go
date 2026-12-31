//go:build !windows

package tokenfile

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// openRoot is a directory that every user can write to.
func openRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o777); err != nil { //nolint:gosec // G302: open to every user, which is the test
		t.Fatal(err)
	}
	return root
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// Under a root open to every user, only this user can open the directory and
// each file in it, and a directory that was open is closed.
func TestOnlyThisUserCanOpenTheFiles(t *testing.T) {
	old := unix.Umask(0)
	t.Cleanup(func() { unix.Umask(old) })
	dir := filepath.Join(openRoot(t), "tokens")
	if err := os.Mkdir(dir, 0o777); err != nil { //nolint:gosec // G301: open to every user, which is the test
		t.Fatal(err)
	}
	c := open(t, dir)
	c.Update(entryA, put(live()))
	if got := mode(t, dir); got != 0o700 {
		t.Errorf("the directory has mode %#o", got)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) != 2 {
		t.Fatalf("files %v: %v, want an entry and a lock", files, err)
	}
	for _, f := range files {
		if got := mode(t, f); got != 0o600 {
			t.Errorf("%s has mode %#o", f, got)
		}
	}
}

// A directory or a file that is a link, or that others can open, is not used.
func TestWhatOthersCouldHavePutThereIsRefused(t *testing.T) {
	filled := func(t *testing.T, root string) string {
		t.Helper()
		dir := filepath.Join(root, "tokens")
		open(t, dir).Update(entryA, put(live()))
		return dir
	}
	t.Run("directory link", func(t *testing.T) {
		root := openRoot(t)
		dir := filled(t, root)
		link := filepath.Join(root, "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		refuses(t, link)
	})
	t.Run("file link", func(t *testing.T) {
		dir := filled(t, openRoot(t))
		entry := filepath.Join(dir, entryA+entrySuffix)
		if err := os.Rename(entry, filepath.Join(dir, "elsewhere")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("elsewhere", entry); err != nil {
			t.Fatal(err)
		}
		refuses(t, dir)
	})
	t.Run("file others can read", func(t *testing.T) {
		dir := filled(t, openRoot(t))
		if err := os.Chmod(filepath.Join(dir, entryA+entrySuffix), 0o644); err != nil { //nolint:gosec // G302: open to every user, which is the test
			t.Fatal(err)
		}
		refuses(t, dir)
	})
	t.Run("named pipe", func(t *testing.T) {
		dir := filled(t, openRoot(t))
		entry := filepath.Join(dir, entryA+entrySuffix)
		if err := os.Remove(entry); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(entry, 0o600); err != nil {
			t.Fatal(err)
		}
		refuses(t, dir)
	})
	t.Run("another user's", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("only root can give a file to another user")
		}
		dir := filled(t, openRoot(t))
		if err := os.Chown(filepath.Join(dir, entryA+entrySuffix), 12345, -1); err != nil {
			t.Fatal(err)
		}
		refuses(t, dir)
		dir = filled(t, openRoot(t))
		if err := os.Chown(dir, 12345, -1); err != nil {
			t.Fatal(err)
		}
		refuses(t, dir)
	})
}
