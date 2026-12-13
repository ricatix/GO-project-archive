package snapshot

import (
	"strconv"

	"golang.org/x/sys/unix"
)

func hasUnsnapshotMetadata(fd, parent int, name string) (bool, error) {
	var n int
	var err error
	if fd >= 0 {
		n, err = unix.Flistxattr(fd, nil)
	} else {
		// Linux exposes POSIX ACLs as xattrs. Llistxattr inspects the link itself.
		n, err = unix.Llistxattr("/proc/self/fd/"+strconv.Itoa(parent)+"/"+name, nil)
	}
	return n > 0, err
}
