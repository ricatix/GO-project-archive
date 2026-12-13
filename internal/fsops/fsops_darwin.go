package fsops

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func renameExclusive(oldFD int, oldName string, newFD int, newName string) error {
	return unix.RenameatxNp(oldFD, oldName, newFD, newName, unix.RENAME_EXCL)
}

func mountsUnder(abs string) (bool, error) {
	dir, err := OpenDir(abs)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	var source unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &source); err != nil {
		return false, err
	}

	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return false, err
	}
	table := make([]unix.Statfs_t, n+1)
	n, err = unix.Getfsstat(table, unix.MNT_NOWAIT)
	if err != nil {
		return false, err
	}
	if n == 0 || n >= len(table) {
		return false, fmt.Errorf("incomplete mount table")
	}
	for i := range n {
		mount := unix.ByteSliceToString(table[i].Mntonname[:])
		if !cleanAbsolute(mount) || len(mount) >= len(table[i].Mntonname)-1 {
			return false, fmt.Errorf("invalid mount point in mount table")
		}
		if withinMountPath(abs, mount) {
			return true, nil
		}
		// Paths can address the same directory via another spelling or a firmlink.
		for p := mount; p != "/"; p = filepath.Dir(p) {
			var ancestor unix.Stat_t
			if err := unix.Stat(p, &ancestor); err != nil {
				return false, fmt.Errorf("inspect mount path %q: %w", p, err)
			}
			if ancestor.Dev == source.Dev && ancestor.Ino == source.Ino {
				return true, nil
			}
		}
	}
	return false, nil
}
