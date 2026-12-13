package archive

import (
	"os"

	"golang.org/x/sys/unix"
)

func allowRestoreDirAccess(parentFD int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != os.Geteuid() {
		return unix.EPERM
	}
	return unix.Fchmodat(parentFD, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
}
