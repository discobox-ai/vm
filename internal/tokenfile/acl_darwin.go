package tokenfile

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// attrList is struct attrlist of <sys/attr.h>.
type attrList struct {
	bitmapCount uint16
	_           uint16
	common      uint32
	volume      uint32
	directory   uint32
	file        uint32
	fork        uint32
}

const (
	// aclCountOffset is where struct kauth_filesec has its access list's
	// entry count: after the magic number, the owner, and the group.
	aclCountOffset = 4 + 16 + 16
	// noACL is that count for a file with no list (KAUTH_FILESEC_NOACL).
	noACL = ^uint32(0)
)

// checkHost refuses a file or directory whose owner and mode do not say who
// can open it: one on a volume that ignores ownership, as an external disk
// does by default, where macOS treats every user as the owner of every file,
// and one that has an access list.
func checkHost(f *os.File) error {
	var volume unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &volume); err != nil {
		return fmt.Errorf("%s: read its volume's options: %w", f.Name(), err)
	}
	if volume.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		return fmt.Errorf("%s is on a volume that ignores ownership, so other users can open it", f.Name())
	}
	return checkACL(f)
}

// checkACL refuses a file or directory that has an access list. macOS grants
// what a list allows whatever the mode is, and a new file can inherit one from
// its directory.
func checkACL(f *os.File) error {
	list := attrList{bitmapCount: unix.ATTR_BIT_MAP_COUNT, common: unix.ATTR_CMN_EXTENDED_SECURITY}
	// The answer is its own length, an attrreference (the offset, from
	// itself, and the length of the security information), and then that.
	var buf [8192]byte
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, f.Fd(), //nolint:staticcheck // SA1019: x/sys has no wrapper for this call
		uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0) //nolint:gosec // G103: the system call takes pointers
	runtime.KeepAlive(f)
	if errno != 0 {
		return fmt.Errorf("%s: read its access list: %w", f.Name(), errno)
	}
	const reference = 4
	offset := reference + int(int32(binary.NativeEndian.Uint32(buf[reference:])))
	length := int(binary.NativeEndian.Uint32(buf[reference+4:]))
	if length == 0 {
		return nil
	}
	if count := offset + aclCountOffset; length >= aclCountOffset+4 && offset >= 0 && count+4 <= len(buf) &&
		binary.NativeEndian.Uint32(buf[count:]) == noACL {
		return nil
	}
	return fmt.Errorf("%s has an access list, which can let other users open it", f.Name())
}
