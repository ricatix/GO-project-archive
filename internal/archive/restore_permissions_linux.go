package archive

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func allowRestoreDirAccess(parentFD int, name string) error {
	fd, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Geteuid() {
		return unix.EPERM
	}
	// Use the pinned O_PATH descriptor even where fchmodat2 is filtered by seccomp.
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), 0o700)
}
