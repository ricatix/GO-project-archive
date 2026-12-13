package snapshot

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

// Extract restores into an empty private directory. The caller owns root and
// must discard the staging tree on error rather than publish it.
func Extract(ctx context.Context, src io.Reader, root *os.File) error {
	x := extraction{rootFD: int(root.Fd())}
	defer x.closeDir()
	var hasLinks bool
	entries, err := readSnapshot(ctx, src, func(e Entry, body io.Reader) error {
		switch {
		case e.Kind == tar.TypeSymlink:
			hasLinks = true
		case e.Path != ".":
			return x.at(e, func(fd int, leaf string) error {
				if e.Kind == tar.TypeReg {
					return x.regular(fd, leaf, e, body)
				}
				if err := unix.Mkdirat(fd, leaf, 0o700); err != nil {
					return err
				}
				// The newly created directory is private even if umask masked owner bits.
				return unix.Fchmodat(fd, leaf, 0o700, 0)
			})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if hasLinks {
		if err := x.symlinks(ctx, entries); err != nil {
			return err
		}
	}
	// Parents precede children in the tar; set restrictive modes only after their descendants.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Kind != tar.TypeDir {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		fd, err := x.dir(e.Path)
		if err == nil {
			err = setExtractTime(fd, ".", e)
		}
		if err == nil {
			err = unix.Fchmod(fd, uint32(e.Mode))
		}
		if err != nil {
			return &os.PathError{Op: "restore directory metadata", Path: e.Path, Err: err}
		}
	}
	return ctx.Err()
}

type extraction struct {
	rootFD int
	last   *os.File
	path   string
	buf    [64 << 10]byte
}

func (x *extraction) dir(name string) (int, error) {
	if name == "" || name == "." {
		return x.rootFD, nil
	}
	if name == x.path {
		return int(x.last.Fd()), nil
	}
	fd := x.rootFD
	if x.last != nil && strings.HasPrefix(name, x.path+"/") {
		fd = int(x.last.Fd())
		name = name[len(x.path)+1:]
	} else {
		x.closeDir()
	}
	for component := range strings.SplitSeq(name, "/") {
		next, err := fsops.OpenDirAt(fd, component)
		if err != nil {
			return -1, err
		}
		path := component
		if x.path != "" {
			path = x.path + "/" + component
		}
		x.closeDir()
		x.last, x.path = next, path
		fd = int(next.Fd())
	}
	return fd, nil
}

func (x *extraction) closeDir() {
	if x.last != nil {
		_ = x.last.Close()
		x.last, x.path = nil, ""
	}
}

func (x *extraction) at(e Entry, f func(int, string) error) error {
	parent := snapshotParent(e.Path)
	leaf := e.Path
	if parent != "" {
		leaf = leaf[len(parent)+1:]
	}
	fd, err := x.dir(parent)
	if err == nil {
		err = f(fd, leaf)
	}
	if err != nil {
		return &os.PathError{Op: "extract snapshot entry", Path: e.Path, Err: err}
	}
	return nil
}

func (x *extraction) regular(parentFD int, leaf string, e Entry, body io.Reader) (err error) {
	fd, err := unix.Openat(parentFD, leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()
	n, err := io.CopyBuffer(struct{ io.Writer }{f}, body, x.buf[:])
	if err != nil {
		return err
	}
	if n != e.Size {
		return io.ErrUnexpectedEOF
	}
	if err := setExtractTime(parentFD, leaf, e); err != nil {
		return err
	}
	return unix.Fchmod(fd, uint32(e.Mode))
}

func (x *extraction) symlinks(ctx context.Context, entries []Entry) error {
	for _, e := range entries {
		if e.Kind != tar.TypeSymlink {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := x.at(e, func(fd int, leaf string) error {
			if err := unix.Symlinkat(e.Link, fd, leaf); err != nil {
				return err
			}
			if err := setExtractTime(fd, leaf, e); err != nil {
				return err
			}
			// Darwin applies umask to symlinks and checks their mode in readlink.
			if runtime.GOOS == "darwin" {
				return unix.Fchmodat(fd, leaf, uint32(e.Mode), unix.AT_SYMLINK_NOFOLLOW)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	// Inspect only names absent from the validated graph. The filesystem may
	// resolve them as aliases, even if they name dangling symlinks themselves.
	_, err := validateLinkView(entries, false, func(parent, leaf string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fd, err := x.dir(parent)
		if err != nil {
			return err
		}
		var st unix.Stat_t
		err = unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil
		case err == nil:
			return fmt.Errorf("target component %q aliases a snapshot entry", leaf)
		default:
			return err
		}
	})
	return err
}

func setExtractTime(fd int, name string, e Entry) error {
	ts := unix.Timespec{Sec: e.ModTime.Unix(), Nsec: int64(e.ModTime.Nanosecond())}
	return unix.UtimesNanoAt(fd, name, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}
