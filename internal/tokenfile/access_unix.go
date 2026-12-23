//go:build !windows

package tokenfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// secureDir makes dir, or takes the one there is, as a directory of this
// user's that only they can use.
func secureDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("not a directory this user can open: %w", err)
	}
	defer f.Close()
	if err := checkOwner(f); err != nil {
		return err
	}
	if err := f.Chmod(0o700); err != nil {
		return err
	}
	return checkAccess(f)
}

// openOwned opens a file that is there, for reading and writing, following no
// link, and refuses one that another user owns or can open.
func openOwned(path string) (*os.File, error) {
	// O_NONBLOCK, or opening a named pipe put in the file's place could wait
	// forever.
	return checked(os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0))
}

// createOwned makes a file that is not there, which only this user can open.
func createOwned(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if _, err := checked(f, nil); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return f, nil
}

// checked is f, or, closing it, why it is not a file that only this user can
// open.
func checked(f *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a file", f.Name())
	}
	if err == nil {
		err = checkOwner(f)
	}
	if err == nil {
		err = checkAccess(f)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func checkOwner(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: its owner cannot be read", f.Name())
	}
	if int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("%s belongs to user %d, not to this one (%d)", f.Name(), stat.Uid, os.Geteuid())
	}
	return nil
}

// checkAccess refuses what another user can open: by its mode, which on Linux
// also bounds what a POSIX access list grants, or by what else the host goes
// by (checkHost).
func checkAccess(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %#o: other users can open it", f.Name(), perm)
	}
	return checkHost(f)
}

func replace(from, to string) error { return os.Rename(from, to) }
