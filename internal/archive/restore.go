package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
	"project-archive/internal/rclone"
	"project-archive/internal/snapshot"
)

func (s *Service) Restore(ctx context.Context, id, to string, onProgress func(Progress)) (result RestoreResult, err error) {
	result.ID = id
	info, err := s.Inspect(ctx, id)
	if err != nil {
		return result, err
	}
	if !info.Ready {
		return result, failed("archive_not_ready", "payload tidak ditemukan atau ukurannya tidak cocok dengan manifest")
	}
	useDefault := to == ""
	destinationError := func(cause error) error {
		message := fmt.Sprintf("tujuan restore %q tidak tersedia: %v", result.Destination, cause)
		if useDefault {
			message += "; gunakan --to dengan direktori induk yang sudah ada dan dapat ditulis"
		}
		return restoreIOError("restore_destination_unavailable", message, cause)
	}
	if useDefault {
		to = filepath.Join(s.Config.ProjectsRoot, filepath.FromSlash(info.SourceRel))
		if !filepath.IsAbs(to) {
			return result, destinationError(errors.New("projects_root bukan path absolut"))
		}
	}
	result.Destination, err = filepath.Abs(to)
	if err != nil {
		return result, destinationError(err)
	}
	parentPath, name := filepath.Dir(result.Destination), filepath.Base(result.Destination)
	parent, err := fsops.OpenDir(parentPath)
	if err != nil {
		return result, destinationError(err)
	}
	defer parent.Close()
	parentFD := int(parent.Fd())
	exists := func() error {
		message := fmt.Sprintf("tujuan restore %q sudah ada; tidak ditimpa", result.Destination)
		if useDefault {
			message += "; pilih tujuan lain dengan --to"
		}
		return failed("destination_exists", message)
	}
	var targetStat unix.Stat_t
	switch err = unix.Fstatat(parentFD, name, &targetStat, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return result, exists()
	case !errors.Is(err, unix.ENOENT):
		return result, destinationError(err)
	}
	var space unix.Statfs_t
	if err := unix.Fstatfs(parentFD, &space); err != nil {
		return result, destinationError(err)
	}
	hi, available := bits.Mul64(uint64(space.Bavail), uint64(space.Bsize))
	if hi == 0 && available < uint64(info.SizeBytes) {
		return result, failed("insufficient_space", fmt.Sprintf("payload restore memerlukan %d byte, tersedia %d byte", info.SizeBytes, available))
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	stageName := ".project-archive-restore-" + randomID()
	stage, err := makeRestoreDir(parentFD, stageName)
	if err != nil {
		return result, destinationError(err)
	}
	defer stage.Close()
	stageFD := int(stage.Fd())
	published := false
	var tree *os.File
	defer func() {
		var cleanupErr error
		if tree != nil {
			if !published {
				cleanupErr = removeRestoreTree(stageFD, "tree", tree)
			}
			tree.Close()
		}
		if cleanupErr == nil {
			cleanupErr = unlinkRestoreDir(parentFD, stageName, stage)
		}
		if cleanupErr != nil {
			message := fmt.Sprintf("gagal membersihkan staging restore %q: %v", filepath.Join(parentPath, stageName), cleanupErr)
			if published {
				message = "proyek sudah dipulihkan; " + message
			}
			err = errors.Join(err, failed("restore_cleanup_failed", message))
		}
	}()

	var payloadFD int
	payloadFD, err = unix.Openat(stageFD, payloadName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return result, restoreIOError("restore_download_failed", "membuat file unduhan: "+err.Error(), err)
	}
	payload := os.NewFile(uintptr(payloadFD), payloadName)
	defer payload.Close()
	// The download is reachable only through its open descriptor.
	if err := unix.Unlinkat(stageFD, payloadName, 0); err != nil {
		return result, restoreIOError("restore_download_failed", "menyiapkan file unduhan privat: "+err.Error(), err)
	}
	if err := s.downloadRestore(ctx, info.Manifest, payload, onProgress); err != nil {
		return result, err
	}
	if _, err := payload.Seek(0, io.SeekStart); err != nil {
		return result, restoreIOError("restore_download_failed", "membaca ulang file unduhan: "+err.Error(), err)
	}
	tree, err = makeRestoreDir(stageFD, "tree")
	if err != nil {
		return result, restoreIOError("restore_extract_failed", "membuat direktori ekstraksi: "+err.Error(), err)
	}
	if onProgress != nil {
		onProgress(Progress{Stage: "extract"})
	}
	if err := snapshot.Extract(ctx, payload, tree); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, restoreIOError("restore_extract_failed", "mengekstrak snapshot: "+err.Error(), err)
	}
	if err := checkRestoreParent(parentPath, parent); err != nil {
		return result, destinationError(err)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := fsops.RenameExclusive(stageFD, "tree", parentFD, name); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return result, exists()
		}
		return result, destinationError(err)
	}
	published = true
	return result, nil
}

func (s *Service) downloadRestore(ctx context.Context, m Manifest, payload *os.File, onProgress func(Progress)) error {
	total := m.SizeBytes
	event := func(n int64) {
		if onProgress != nil {
			onProgress(Progress{Stage: "download", DoneBytes: n, TotalBytes: &total})
		}
	}
	event(0)
	h := sha256.New()
	w := &restoreDownload{dst: io.MultiWriter(payload, h), limit: m.SizeBytes, event: event}
	client := rclone.Client{Remote: s.Config.Remote}
	if err := client.Cat(ctx, m.ID+"/"+payloadName, w); err != nil {
		return remoteFailure(err)
	}
	if w.written != m.SizeBytes || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return failed("verification_failed", "ukuran atau checksum snapshot remote tidak cocok")
	}
	return nil
}

type restoreDownload struct {
	dst            io.Writer
	limit, written int64
	event          func(int64)
}

func (w *restoreDownload) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-w.written {
		return 0, failed("verification_failed", "unduhan melebihi ukuran snapshot pada manifest")
	}
	n, err := w.dst.Write(p)
	if err != nil {
		return n, restoreIOError("restore_download_failed", "menulis file unduhan: "+err.Error(), err)
	}
	w.written += int64(n)
	w.event(w.written)
	return n, nil
}

func restoreIOError(code, message string, cause error) error {
	if errors.Is(cause, unix.ENOSPC) {
		code = "insufficient_space"
	}
	return failed(code, message)
}

func makeRestoreDir(parentFD int, name string) (*os.File, error) {
	if err := unix.Mkdirat(parentFD, name, 0o700); err != nil {
		return nil, err
	}
	dir, err := openRestoreDirForRemoval(parentFD, name)
	if err != nil {
		return nil, err
	}
	if err := dir.Chmod(0o700); err != nil {
		err = errors.Join(err, unlinkRestoreDir(parentFD, name, dir))
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func openRestoreDirForRemoval(parentFD int, name string) (*os.File, error) {
	dir, err := fsops.OpenDirAt(parentFD, name)
	if errors.Is(err, unix.EACCES) {
		// A restored directory may have mode 000; regain access without following links.
		if err := allowRestoreDirAccess(parentFD, name); err != nil {
			return nil, err
		}
		dir, err = fsops.OpenDirAt(parentFD, name)
	}
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(dir.Fd()), &st); err == nil && int(st.Uid) != os.Geteuid() {
		err = unix.EPERM
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func checkRestoreParent(path string, parent *os.File) error {
	current, err := fsops.OpenDir(path)
	if err != nil {
		return err
	}
	defer current.Close()
	a, err := parent.Stat()
	if err != nil {
		return err
	}
	b, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(a, b) {
		return errors.New("direktori induk berubah selama restore")
	}
	return nil
}

func removeRestoreTree(parentFD int, name string, dir *os.File) error {
	// Extraction may have enumerated this same directory through a dup of its FD.
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := dir.Chmod(0o700); err != nil {
		return err
	}
	fd := int(dir.Fd())
	for {
		names, err := dir.Readdirnames(64)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		for _, child := range names {
			var st unix.Stat_t
			if err := unix.Fstatat(fd, child, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				if err := unix.Unlinkat(fd, child, 0); err != nil {
					return err
				}
				continue
			}
			subdir, err := openRestoreDirForRemoval(fd, child)
			if err != nil {
				return err
			}
			err = removeRestoreTree(fd, child, subdir)
			subdir.Close()
			if err != nil {
				return err
			}
		}
	}
	return unlinkRestoreDir(parentFD, name, dir)
}

func unlinkRestoreDir(parentFD int, name string, dir *os.File) error {
	var current, pinned unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := unix.Fstat(int(dir.Fd()), &pinned); err != nil {
		return err
	}
	if current.Dev != pinned.Dev || current.Ino != pinned.Ino || current.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("identitas direktori staging berubah; tidak dihapus")
	}
	return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
}
