//go:build darwin || linux

package fsops

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// OpenDir opens a clean absolute path without following symlinks, including
// intermediate components. The caller owns the returned descriptor.
func OpenDir(abs string) (*os.File, error) {
	if !cleanAbsolute(abs) {
		return nil, &os.PathError{Op: "open directory", Path: abs, Err: unix.EINVAL}
	}
	fd, err := unix.Open("/", dirFlags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open directory", Path: "/", Err: err}
	}
	if abs != "/" {
		for name := range strings.SplitSeq(abs[1:], "/") {
			next, err := unix.Openat(fd, name, dirFlags, 0)
			_ = unix.Close(fd)
			if err != nil {
				return nil, &os.PathError{Op: "open directory", Path: abs, Err: err}
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), abs), nil
}

// OpenDirAt opens a single child directory of parentFD without following a link.
// Use Readdirnames and descriptor-relative stat calls to inspect its entries.
func OpenDirAt(parentFD int, name string) (*os.File, error) {
	if parentFD < 0 || !childName(name) {
		return nil, &os.PathError{Op: "open directory at", Path: name, Err: unix.EINVAL}
	}
	fd, err := unix.Openat(parentFD, name, dirFlags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open directory at", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// RenameExclusive publishes a single name relative to newFD without replacing
// an existing entry. Unsupported kernels and filesystems return an error.
func RenameExclusive(oldFD int, oldName string, newFD int, newName string) error {
	var err error
	if oldFD < 0 || newFD < 0 || !childName(oldName) || !childName(newName) {
		err = unix.EINVAL
	} else {
		err = renameExclusive(oldFD, oldName, newFD, newName)
	}
	if err != nil {
		return &os.LinkError{Op: "rename exclusive", Old: oldName, New: newName, Err: err}
	}
	return nil
}

// MountsUnder reports whether an existing, symlink-free directory is a mount
// point or contains one. It does not prevent new mounts.
func MountsUnder(abs string) (bool, error) {
	if !cleanAbsolute(abs) {
		return false, &os.PathError{Op: "inspect mounts", Path: abs, Err: unix.EINVAL}
	}
	return mountsUnder(abs)
}

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && !strings.ContainsRune(path, 0) && filepath.Clean(path) == path
}

func childName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

func withinMountPath(root, mount string) bool {
	return root == "/" || mount == root ||
		(len(mount) > len(root) && mount[len(root)] == '/' && strings.HasPrefix(mount, root))
}
