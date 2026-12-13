package snapshot

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

func hasUnsnapshotMetadata(fd, parent int, name string) (bool, error) {
	if fd < 0 {
		var err error
		fd, err = unix.Openat(parent, name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return false, err
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return false, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			return false, fmt.Errorf("entri bukan symlink")
		}
	}
	n, err := unix.Flistxattr(fd, nil)
	if n > 0 || err != nil {
		return n > 0, err
	}
	return hasDarwinACL(fd)
}

func hasDarwinACL(fd int) (bool, error) {
	// <sys/attr.h>: a length word, attribute_set_t, then attrreference_t.
	const returnedAttrs = 0x80000000
	const extendedSecurity = 0x00400000
	attrs := unix.Attrlist{Bitmapcount: 5, Commonattr: returnedAttrs | extendedSecurity}
	var buf [4 + 5*4 + 8]byte
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_PACK_INVAL_ATTRS, 0)
	if errno != 0 {
		return false, errno
	}
	if binary.NativeEndian.Uint32(buf[:4]) < uint32(len(buf)) {
		return false, fmt.Errorf("hasil inspeksi ACL tidak lengkap")
	}
	return binary.NativeEndian.Uint32(buf[4:8])&extendedSecurity != 0 && binary.NativeEndian.Uint32(buf[28:32]) != 0, nil
}
