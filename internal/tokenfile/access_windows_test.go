package tokenfile

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// openToAll gives path an access list that lets every user in, which what is
// made in it inherits.
func openToAll(t *testing.T, path, inherit string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:P(A;" + inherit + ";FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

// access is why another user can open path, or nil.
func access(t *testing.T, path string) error {
	t.Helper()
	sid, _, err := ownerOnly("")
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := checkOwner(h, path, sid); err != nil {
		return err
	}
	return checkAccess(h, path, sid)
}

// Under a root whose access list lets every user in, only this user can open
// the directory and each file in it, whether the directory is new or was
// this user's and open.
func TestOnlyThisUserCanOpenTheFiles(t *testing.T) {
	for _, made := range []bool{false, true} {
		root := t.TempDir()
		openToAll(t, root, "OICI")
		dir := filepath.Join(root, "tokens")
		if made {
			_, sd, err := ownerOnly("OICI")
			if err != nil {
				t.Fatal(err)
			}
			name, err := windows.UTF16PtrFromString(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.CreateDirectory(name, attributes(sd)); err != nil {
				t.Fatal(err)
			}
			openToAll(t, dir, "OICI")
			if access(t, dir) == nil {
				t.Fatal("a directory open to every user passes the check")
			}
		}
		open(t, dir).Update(entryA, put(live()))
		files, err := filepath.Glob(filepath.Join(dir, "*"))
		if err != nil || len(files) != 2 {
			t.Fatalf("files %v: %v, want an entry and a lock", files, err)
		}
		for _, path := range append(files, dir) {
			if err := access(t, path); err != nil {
				t.Error(err)
			}
		}
	}
}

// A file whose list lets others in, one that only inherits this user's, and
// a directory that is a junction are not used.
func TestWhatOthersCouldHavePutThereIsRefused(t *testing.T) {
	t.Run("file others can open", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "tokens")
		open(t, dir).Update(entryA, put(live()))
		openToAll(t, filepath.Join(dir, entryA+entrySuffix), "")
		refuses(t, dir)
	})
	t.Run("file with an inherited list", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "tokens")
		c := open(t, dir)
		c.Load(entryA)
		if err := os.WriteFile(c.path(entryA), []byte(`{"token":"`+secret+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		refuses(t, dir)
	})
	t.Run("directory link", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "tokens")
		open(t, dir).Update(entryA, put(live()))
		link := filepath.Join(root, "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Skipf("this user cannot make a link: %v", err)
		}
		refuses(t, link)
	})
}
