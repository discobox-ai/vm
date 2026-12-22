package tokenfile

import (
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	// busyLimit bounds how long a file that another process has open, or is
	// replacing, is tried again.
	busyLimit = 2 * time.Second
	busyEvery = 10 * time.Millisecond
)

// ownerOnly is the access of a directory or file that only this user can
// open: they own it, and its list names them alone and inherits nothing.
func ownerOnly(inherit string) (*windows.SID, *windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, nil, fmt.Errorf("this user: %w", err)
	}
	sid := user.User.Sid
	sd, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;" + inherit + ";FA;;;" + sid.String() + ")")
	if err != nil {
		return nil, nil, err
	}
	return sid, sd, nil
}

func attributes(sd *windows.SECURITY_DESCRIPTOR) *windows.SecurityAttributes {
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return sa
}

// secureDir makes dir, or takes the one there is, as a directory of this
// user's that only they can use.
func secureDir(dir string) error {
	sid, sd, err := ownerOnly("OICI")
	if err != nil {
		return err
	}
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(path, attributes(sd)); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return &os.PathError{Op: "mkdir", Path: dir, Err: err}
	}
	h, err := windows.CreateFile(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES, shareAll, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := checkKind(h, dir, true); err != nil {
		return err
	}
	if err := checkOwner(h, dir, sid); err != nil {
		return err
	}
	if checkAccess(h, dir, sid) == nil {
		return nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("%s: set its access list: %w", dir, err)
	}
	return checkAccess(h, dir, sid)
}

// openOwned opens a file that is there, for reading and writing, following no
// link, and refuses one that another user owns or can open.
func openOwned(path string) (*os.File, error) {
	var f *os.File
	err := whileBusy(func() error {
		var err error
		f, err = openFile(path, nil, windows.OPEN_EXISTING)
		return err
	})
	return f, err
}

// createOwned makes a file that is not there, which only this user can open.
func createOwned(path string) (*os.File, error) {
	_, sd, err := ownerOnly("")
	if err != nil {
		return nil, err
	}
	f, err := openFile(path, attributes(sd), windows.CREATE_NEW)
	if errors.Is(err, errNotOwned) {
		_ = os.Remove(path)
	}
	return f, err
}

// errNotOwned marks a file that was opened and then refused.
var errNotOwned = errors.New("not a file only this user can open")

func openFile(path string, sa *windows.SecurityAttributes, mode uint32) (*os.File, error) {
	sid, _, err := ownerOnly("")
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, shareAll, sa,
		mode, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	err = checkKind(h, path, false)
	if err == nil {
		err = checkOwner(h, path, sid)
	}
	if err == nil {
		err = checkAccess(h, path, sid)
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%w: %w", errNotOwned, err)
	}
	return os.NewFile(uintptr(h), path), nil
}

func checkKind(h windows.Handle, path string, dir bool) error {
	kind, err := windows.GetFileType(h)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var info windows.ByHandleFileInformation
	if kind == windows.FILE_TYPE_DISK {
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if kind != windows.FILE_TYPE_DISK || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || isDir != dir {
		return fmt.Errorf("%s is a link, or not the kind of file it should be", path)
	}
	return nil
}

func checkOwner(h windows.Handle, path string, sid *windows.SID) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("%s: read its owner: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("%s: read its owner: %w", path, err)
	}
	if owner == nil || !owner.Equals(sid) {
		return fmt.Errorf("%s belongs to another user (%s)", path, owner)
	}
	return nil
}

// checkAccess refuses a list that names anyone but this user, inherits from
// the directory above, or is missing, as on a file system that keeps none,
// which lets everyone in.
func checkAccess(h windows.Handle, path string, sid *windows.SID) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("%s: read its access list: %w", path, err)
	}
	refused := fmt.Errorf("%s: other users can open it", path)
	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("%s: read its access list: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || control&windows.SE_DACL_PROTECTED == 0 || dacl.AceCount != 1 {
		return refused
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return fmt.Errorf("%s: read its access list: %w", path, err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(sid) {
		return refused
	}
	return nil
}

// replace renames from to to, over the file there. Windows refuses it while
// another process has that file open.
func replace(from, to string) error {
	return whileBusy(func() error { return os.Rename(from, to) })
}

// whileBusy runs f again while Windows answers it as it does for a file that
// another process has open or is replacing.
func whileBusy(f func() error) error {
	for deadline := time.Now().Add(busyLimit); ; time.Sleep(busyEvery) {
		err := f()
		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || time.Now().After(deadline) {
			return err
		}
	}
}
