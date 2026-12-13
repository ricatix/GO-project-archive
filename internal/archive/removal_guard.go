package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
	"project-archive/internal/snapshot"
)

func guardRemoval(ctx context.Context, source string, tree *snapshot.Tree) error {
	inspection, err := newRemovalWalk(ctx, tree)
	if err != nil {
		return err
	}
	if err := checkRemovalMounts(source); err != nil {
		return err
	}
	parent, err := fsops.OpenDir(filepath.Dir(source))
	if err != nil {
		return removalInspectError(".", err)
	}
	defer parent.Close()
	if err := inspection.visit(int(parent.Fd()), filepath.Base(source), ".", false); err != nil {
		return err
	}
	if err := inspectOpenFiles(ctx, source); err != nil {
		return err
	}
	if err := checkRemovalMounts(source); err != nil {
		return err
	}
	return ctx.Err()
}

func checkRemovalMounts(source string) error {
	mounted, err := fsops.MountsUnder(source)
	if err != nil {
		return removalInspectError(".", err)
	}
	if mounted {
		return failed("source_unsafe", "sumber adalah mount point atau berisi mount point")
	}
	return nil
}

func inspectOpenFiles(ctx context.Context, source string) error {
	probe, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// NUL-terminated fields protect record boundaries when filenames contain newlines.
	cmd := exec.CommandContext(probe, "lsof", "+w", "-nP", "-F", "pfn0", "+D", source)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	var warned lsofWarnings
	cmd.Stdout, cmd.Stderr = &stdout, &warned
	err := cmd.Run()
	if err := ctx.Err(); err != nil {
		return err
	}
	if probe.Err() != nil {
		return failed("source_inspection_failed", "lsof melewati batas waktu inspeksi sumber")
	}
	status := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return failed("source_inspection_failed", "lsof tidak dapat dijalankan untuk memeriksa sumber")
		}
		status = exit.ExitCode()
	}
	err = checkLsofResult(status, stdout.Bytes(), bool(warned), os.Getpid())
	if err != nil {
		return fmt.Errorf("%w (lsof exit=%d, warning=%t, output_bytes=%d)", err, status, bool(warned), stdout.Len())
	}
	return nil
}

type lsofWarnings bool

func (w *lsofWarnings) Write(p []byte) (int, error) {
	*w = *w || len(p) != 0
	return len(p), nil
}

func checkLsofResult(status int, stdout []byte, warned bool, ownPID int) error {
	if warned || (status != 0 && status != 1) || (status == 1 && len(stdout) != 0) {
		return failed("source_inspection_failed", "lsof tidak dapat memastikan akses ke sumber")
	}
	if status == 1 {
		return nil
	}
	invalid := failed("source_inspection_failed", "hasil inspeksi lsof tidak lengkap atau tidak dapat dibaca")
	if len(stdout) == 0 {
		return invalid
	}

	var pid int
	var hasFile, inUse bool
	for len(stdout) != 0 {
		field, rest, ok := bytes.Cut(stdout, []byte{0})
		if !ok || len(field) < 2 || len(rest) == 0 {
			return invalid
		}
		switch field[0] {
		case 'p':
			if rest[0] != '\n' || (pid != 0 && !hasFile) {
				return invalid
			}
			n, err := strconv.Atoi(string(field[1:]))
			if err != nil || n <= 0 || field[1] == '+' {
				return invalid
			}
			pid, hasFile = n, false
			stdout = rest[1:]
		case 'f':
			name, rest, ok := bytes.Cut(rest, []byte{0})
			if pid == 0 || !ok || len(name) < 2 || name[0] != 'n' || len(rest) == 0 || rest[0] != '\n' || !validLsofDescriptor(field[1:]) {
				return invalid
			}
			hasFile = true
			inUse = inUse || pid != ownPID
			stdout = rest[1:]
		default:
			return invalid
		}
	}
	if !hasFile {
		return invalid
	}
	if inUse {
		return failed("source_in_use", "proses lain masih menggunakan sumber; tutup editor dan watcher sebelum mencoba lagi")
	}
	return nil
}

func validLsofDescriptor(fd []byte) bool {
	switch string(fd) {
	case "cwd", "ltx", "mem", "mmap", "pd", "rtd", "txt":
		return true
	}
	for _, c := range fd {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(fd) != 0
}

func unlinkTree(ctx context.Context, parent *os.File, name string, tree *snapshot.Tree) error {
	walk, err := newRemovalWalk(ctx, tree)
	if err != nil {
		return err
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return removalInspectError(".", unix.EINVAL)
	}
	fd := int(parent.Fd())
	// Check the entire namespace before risking a partial deletion of a changed tree.
	if err := walk.visit(fd, name, ".", false); err != nil {
		return err
	}
	err = walk.visit(fd, name, ".", true)
	if err != nil && walk.started {
		return &partialRemovalError{err: err}
	}
	return err
}

type partialRemovalError struct{ err error }

func (e *partialRemovalError) Error() string { return e.err.Error() }
func (e *partialRemovalError) Unwrap() error { return e.err }

func removalStarted(err error) bool {
	var partial *partialRemovalError
	return errors.As(err, &partial)
}

type removalWalk struct {
	ctx      context.Context
	uid      uint32
	entries  map[string]*snapshot.Entry
	children map[string]int
	started  bool
}

func newRemovalWalk(ctx context.Context, tree *snapshot.Tree) (*removalWalk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid())
	if uid == 0 || os.Getuid() == 0 {
		return nil, failed("source_unsafe", "mode penghapusan tidak dapat dijalankan sebagai root")
	}
	if tree == nil || tree.FullDigest == "" {
		return nil, failed("source_unsafe", "pemeriksaan lengkap sumber diperlukan sebelum penghapusan")
	}
	if len(tree.DeleteBlockers) != 0 {
		return nil, failed("source_unsafe", strings.Join(tree.DeleteBlockers, "; "))
	}
	w := &removalWalk{ctx: ctx, uid: uid, entries: make(map[string]*snapshot.Entry, len(tree.Entries)), children: make(map[string]int)}
	for i := range tree.Entries {
		e := &tree.Entries[i]
		w.entries[e.Path] = e
		if e.Path != "." {
			w.children[path.Dir(e.Path)]++
		}
	}
	return w, nil
}

func (w *removalWalk) visit(parent int, name, rel string, remove bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	e := w.entries[rel]
	if e == nil || (rel == "." && e.Kind != tar.TypeDir) {
		return removalChanged(rel)
	}
	if err := w.checkAt(parent, name, e, true); err != nil {
		return err
	}
	flags := 0
	if e.Kind == tar.TypeDir {
		dir, err := fsops.OpenDirAt(parent, name)
		if err != nil {
			return removalInspectError(rel, err)
		}
		defer dir.Close()
		fd := int(dir.Fd())
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return removalInspectError(rel, err)
		}
		if err := w.checkStat(e, &st, true); err != nil {
			return err
		}
		// Enumerate before unlinking: removing children can disturb a directory stream.
		names, err := dir.Readdirnames(-1)
		if err != nil {
			return removalInspectError(rel, err)
		}
		if len(names) != w.children[rel] {
			return removalChanged(rel)
		}
		for _, child := range names {
			childRel := child
			if rel != "." {
				childRel = rel + "/" + child
			}
			if err := w.visit(fd, child, childRel, remove); err != nil {
				return err
			}
		}
		if err := w.checkAt(parent, name, e, !remove); err != nil {
			return err
		}
		flags = unix.AT_REMOVEDIR
	}
	if !remove {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(parent, name, flags); err != nil {
		return failed("source_unlink_failed", fmt.Sprintf("tidak dapat menghapus %q: %v", rel, err))
	}
	w.started = true
	return nil
}

func (w *removalWalk) checkAt(parent int, name string, e *snapshot.Entry, checkTime bool) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return removalInspectError(e.Path, err)
	}
	return w.checkStat(e, &st, checkTime)
}

func (w *removalWalk) checkStat(e *snapshot.Entry, st *unix.Stat_t, checkTime bool) error {
	var wantType uint32
	switch e.Kind {
	case tar.TypeDir:
		wantType = unix.S_IFDIR
	case tar.TypeReg:
		wantType = unix.S_IFREG
	case tar.TypeSymlink:
		wantType = unix.S_IFLNK
	default:
		return removalChanged(e.Path)
	}
	mode := uint32(st.Mode)
	if uint64(st.Dev) != e.Dev || st.Ino != e.Ino || mode&unix.S_IFMT != wantType || int64(mode&0777) != e.Mode {
		return removalChanged(e.Path)
	}
	// Symlink permission bits do not grant write access to either link or target.
	if st.Uid != w.uid || mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) != 0 || (e.Kind != tar.TypeSymlink && mode&0022 != 0) {
		return failed("source_unsafe", fmt.Sprintf("kepemilikan atau izin tidak aman pada %q", e.Path))
	}
	if (checkTime && !time.Unix(st.Mtim.Sec, st.Mtim.Nsec).Equal(e.ModTime)) ||
		(e.Kind == tar.TypeReg && st.Size != e.Size) || (e.Kind == tar.TypeSymlink && st.Size != int64(len(e.SourceLink()))) {
		return removalChanged(e.Path)
	}
	return nil
}

func removalChanged(rel string) error {
	return failed("source_changed", fmt.Sprintf("%q berubah sejak pemeriksaan terakhir", rel))
}

func removalInspectError(rel string, err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return removalChanged(rel)
	}
	return failed("source_inspection_failed", fmt.Sprintf("tidak dapat memeriksa %q: %v", rel, err))
}
