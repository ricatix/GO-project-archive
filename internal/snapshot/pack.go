package snapshot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

var ErrSourceChanged = errors.New("source_changed")

func Pack(ctx context.Context, abs string, tree *Tree, dest string, onBytes func(int64)) (payloadSHA string, size int64, subsetDigest string, err error) {
	return packAtLevel(ctx, abs, tree, dest, onBytes, zstd.SpeedFastest)
}

func packAtLevel(ctx context.Context, abs string, tree *Tree, dest string, onBytes func(int64), level zstd.EncoderLevel) (payloadSHA string, size int64, subsetDigest string, err error) {
	if err := ctx.Err(); err != nil {
		return "", 0, "", err
	}
	mounted, err := fsops.MountsUnder(abs)
	if err != nil {
		return "", 0, "", err
	}
	if mounted {
		return "", 0, "", fmt.Errorf("%w: mount at or under source", ErrSourceChanged)
	}
	root, err := fsops.OpenDir(abs)
	if err != nil {
		return "", 0, "", fmt.Errorf("%w: %w", ErrSourceChanged, err)
	}
	defer root.Close()

	file, err := os.OpenFile(dest, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, "", err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
			payloadSHA, size, subsetDigest = "", 0, ""
		}
		if subsetDigest == "" {
			err = errors.Join(err, os.Remove(dest))
		}
	}()

	hash := sha256.New()
	zw, err := zstd.NewWriter(io.MultiWriter(file, hash), zstd.WithEncoderLevel(level), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return "", 0, "", err
	}
	tw := tar.NewWriter(zw)
	packed, packErr := packEntries(ctx, root, tree, tw, onBytes)
	if err := errors.Join(packErr, tw.Close(), zw.Close()); err != nil {
		return "", 0, "", err
	}
	if tree.PackDigest != "" && packed != tree.PackDigest {
		return "", 0, "", fmt.Errorf("%w: packed contents differ from the baseline", ErrSourceChanged)
	}
	mounted, err = fsops.MountsUnder(abs)
	if err != nil {
		return "", 0, "", err
	}
	if mounted {
		return "", 0, "", fmt.Errorf("%w: mount at or under source", ErrSourceChanged)
	}
	public, err := fsops.OpenDir(abs)
	if err != nil {
		return "", 0, "", fmt.Errorf("%w: %w", ErrSourceChanged, err)
	}
	_, statErr := packStat(public, tree.Entries[0])
	if err := errors.Join(statErr, public.Close()); err != nil {
		return "", 0, "", err
	}

	size, err = file.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", 0, "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", 0, "", err
	}
	payloadSHA = hex.EncodeToString(hash.Sum(nil))
	hash.Reset()
	verified, err := verifySnapshot(ctx, io.TeeReader(file, hash))
	if err != nil {
		return "", 0, "", fmt.Errorf("verify local snapshot: %w", err)
	}
	if packed != verified || payloadSHA != hex.EncodeToString(hash.Sum(nil)) {
		return "", 0, "", errors.New("local snapshot verification mismatch")
	}
	return payloadSHA, size, verified, nil
}

type packDir struct {
	file  *os.File
	entry Entry
}

func packEntries(ctx context.Context, root *os.File, tree *Tree, tw *tar.Writer, onBytes func(int64)) (string, error) {
	if len(tree.Entries) == 0 || tree.Entries[0].Path != "." || tree.Entries[0].Kind != tar.TypeDir || !tree.Entries[0].Included {
		return "", errors.New("snapshot tree has no included root directory")
	}
	rootEntry := tree.Entries[0]
	packed := make([]Entry, 1, len(tree.Entries))
	packed[0] = rootEntry
	for _, e := range tree.Entries[1:] {
		if e.Included {
			packed = append(packed, e)
		}
	}
	// Sort by component so a subtree is contiguous even when a sibling's
	// name starts with the directory name (e.g. a-child sorts before a/child).
	slices.SortFunc(packed[1:], func(a, b Entry) int { return comparePackPaths(a.Path, b.Path) })
	if _, err := packStat(root, rootEntry); err != nil {
		return "", err
	}
	if err := tw.WriteHeader(packHeader(rootEntry)); err != nil {
		return "", err
	}
	dirs := []packDir{{root, rootEntry}}
	defer func() {
		for _, d := range dirs[1:] {
			_ = d.file.Close()
		}
	}()
	buf := make([]byte, 64<<10)
	var written int64
	for i := 1; i < len(packed); i++ {
		e := packed[i]
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !validSnapshotPath(e.Path) {
			return "", fmt.Errorf("invalid snapshot path %q", e.Path)
		}
		parent, leaf := snapshotParent(e.Path), e.Path
		if parent != "" {
			leaf = e.Path[len(parent)+1:]
		} else {
			parent = "."
		}
		for dirs[len(dirs)-1].entry.Path != parent {
			if len(dirs) == 1 {
				return "", fmt.Errorf("missing snapshot directory %q", parent)
			}
			i := len(dirs) - 1
			d := dirs[i]
			dirs = dirs[:i]
			_, err := packStat(d.file, d.entry)
			if err := errors.Join(err, d.file.Close()); err != nil {
				return "", err
			}
		}
		fd := int(dirs[len(dirs)-1].file.Fd())
		switch e.Kind {
		case tar.TypeDir:
			d, err := fsops.OpenDirAt(fd, leaf)
			if err != nil {
				return "", fmt.Errorf("%w: %w", ErrSourceChanged, err)
			}
			dirs = append(dirs, packDir{d, e})
			if _, err := packStat(d, e); err != nil {
				return "", err
			}
			if err := tw.WriteHeader(packHeader(e)); err != nil {
				return "", err
			}
		case tar.TypeReg:
			hash, err := packRegular(ctx, fd, leaf, e, tw, buf, &written, onBytes)
			if err != nil {
				return "", err
			}
			packed[i].Hash = hash
		case tar.TypeSymlink:
			if err := checkPackLink(fd, leaf, e); err != nil {
				return "", err
			}
			if err := tw.WriteHeader(packHeader(e)); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("unsupported snapshot entry %q", e.Path)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if _, err := packStat(d.file, d.entry); err != nil {
			return "", err
		}
	}
	return Digest(packed, false), ctx.Err()
}

func comparePackPaths(a, b string) int {
	for i := 0; i < min(len(a), len(b)); i++ {
		if a[i] != b[i] {
			if a[i] == '/' {
				return -1
			}
			if b[i] == '/' {
				return 1
			}
			return int(a[i]) - int(b[i])
		}
	}
	return len(a) - len(b)
}

func packHeader(e Entry) *tar.Header {
	return &tar.Header{Name: e.Path, Typeflag: e.Kind, Mode: e.Mode, Size: e.Size, ModTime: e.ModTime, Linkname: e.Link, Format: tar.FormatPAX}
}

func packStat(f *os.File, e Entry) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return st, fmt.Errorf("inspect %q: %w", e.Path, err)
	}
	if !matchesEntry(e, &st) {
		return st, fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	return st, nil
}

func packRegular(ctx context.Context, parentFD int, leaf string, e Entry, tw *tar.Writer, buf []byte, written *int64, onBytes func(int64)) (string, error) {
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, leaf, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", fmt.Errorf("%w: inspect %q: %w", ErrSourceChanged, e.Path, err)
	}
	if !matchesEntry(e, &named) {
		return "", fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	fd, err := unix.Openat(parentFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("%w: open %q: %w", ErrSourceChanged, e.Path, err)
	}
	f := os.NewFile(uintptr(fd), e.Path)
	defer f.Close()
	before, err := packStat(f, e)
	if err != nil {
		return "", err
	}
	if err := tw.WriteHeader(packHeader(e)); err != nil {
		return "", err
	}
	h := sha256.New()
	w := io.Writer(io.MultiWriter(tw, h))
	if onBytes != nil {
		w = progressWriter{w, written, onBytes}
	}
	n, copyErr := io.CopyBuffer(w, cancelReader{ctx, f}, buf)
	after, err := packStat(f, e)
	if err != nil {
		return "", err
	}
	if !sameSnapshotStat(&before, &after) {
		return "", fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	if copyErr != nil {
		return "", copyErr
	}
	if n != e.Size {
		return "", fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func checkPackLink(parentFD int, leaf string, e Entry) error {
	var before, after unix.Stat_t
	if err := unix.Fstatat(parentFD, leaf, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%w: inspect %q: %w", ErrSourceChanged, e.Path, err)
	}
	if !matchesEntry(e, &before) {
		return fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	link, err := readSnapshotLink(parentFD, leaf)
	if err != nil {
		return fmt.Errorf("%w: read symlink %q: %w", ErrSourceChanged, e.Path, err)
	}
	if err := unix.Fstatat(parentFD, leaf, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%w: inspect %q: %w", ErrSourceChanged, e.Path, err)
	}
	expected := e.Link
	if e.sourceLink != "" {
		expected = e.sourceLink
	}
	if !sameSnapshotStat(&before, &after) || link != expected {
		return fmt.Errorf("%w: %q", ErrSourceChanged, e.Path)
	}
	return nil
}

type progressWriter struct {
	w       io.Writer
	written *int64
	report  func(int64)
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if n != 0 {
		*w.written += int64(n)
		w.report(*w.written)
	}
	return n, err
}
