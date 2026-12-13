package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

const receiptName = "receipt.json"

type runReceipt struct {
	Version  int      `json:"version"`
	Manifest Manifest `json:"manifest"`
	Source   string   `json:"source"`
	Remote   string   `json:"remote"`
	Device   uint64   `json:"device"`
	Inode    uint64   `json:"inode"`
	Subset   string   `json:"subset_fingerprint"`
	Full     string   `json:"full_fingerprint,omitempty"`
	Status   string   `json:"archive_status"`
}

func (r runReceipt) matches(p PlanResult, m Manifest, remote string) bool {
	return r.Source == p.Source && r.Remote == remote && r.Manifest.SourceRel == p.SourceRel &&
		r.Device == p.device && r.Inode == p.inode && slices.Equal(r.Manifest.Exclusions, p.Exclusions) &&
		((r.Manifest.Policy == nil && len(p.AlwaysKeep) == 0) || (r.Manifest.Policy != nil && r.Manifest.Policy.ConfigDigest == p.configDigest())) &&
		r.Manifest.LegacyID == m.LegacyID && r.Manifest.LegacyArchivedAt == m.LegacyArchivedAt &&
		(m.LegacyID == "" || r.Manifest.ArchivedAt == m.ArchivedAt)
}

func openRunDir(work *os.File, name string) (*os.File, error) {
	dir, err := fsops.OpenDirAt(int(work.Fd()), name)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	err = unix.Fstat(int(dir.Fd()), &st)
	if err == nil {
		err = checkWorkDir(&st)
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func openRunFile(dir *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	if err == nil && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) || st.Mode&0o7077 != 0 || st.Nlink != 1) {
		err = errors.New("file run bukan file reguler privat milik pengguna tanpa hardlink")
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func readRunReceipt(dir *os.File, id string) (runReceipt, error) {
	var r runReceipt
	f, err := openRunFile(dir, receiptName)
	if err != nil {
		return r, err
	}
	defer f.Close()
	const maxReceipt = 2 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxReceipt+1))
	if err != nil {
		return r, err
	}
	if len(data) > maxReceipt || !utf8.Valid(data) {
		return r, errors.New("receipt bukan UTF-8 atau melebihi batas 2 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, err
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF || r.Version != 1 ||
		(r.Status != "not_ready" && r.Status != "unconfirmed") || !lowerHex(r.Subset, 64) ||
		(r.Full != "" && !lowerHex(r.Full, 64)) {
		return r, errors.New("format receipt tidak valid")
	}
	manifest, err := json.Marshal(r.Manifest)
	if err != nil {
		return r, err
	}
	_, err = decodeManifestBytes(manifest, id)
	return r, err
}

func saveRunReceipt(dir *os.File, r runReceipt) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := receiptName + ".tmp"
	if err := unix.Unlinkat(int(dir.Fd()), tmp, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	fd, err := unix.Openat(int(dir.Fd()), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(dir.Fd()), tmp, 0)
	f := os.NewFile(uintptr(fd), tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(int(dir.Fd()), tmp, int(dir.Fd()), receiptName); err != nil {
		return err
	}
	return dir.Sync()
}

func verifyRunPayload(ctx context.Context, dir *os.File, m Manifest) error {
	f, err := openRunFile(dir, payloadName)
	if err != nil {
		return err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if stat.Size() != m.SizeBytes {
		return errors.New("ukuran snapshot lokal berbeda dari receipt")
	}
	h := sha256.New()
	n, err := io.Copy(h, runContextReader{ctx, f})
	if err != nil {
		return err
	}
	if n != m.SizeBytes || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return errors.New("checksum snapshot lokal berbeda dari receipt")
	}
	return nil
}

type runContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r runContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func removeRun(work, dir *os.File, name string) error {
	for _, leaf := range []string{manifestName, payloadName, receiptName + ".tmp", receiptName} {
		if err := unix.Unlinkat(int(dir.Fd()), leaf, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("membersihkan %s: %w", filepath.Join(name, leaf), err)
		}
	}
	return unix.Unlinkat(int(work.Fd()), name, unix.AT_REMOVEDIR)
}
