package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/bits"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"project-archive/internal/rclone"
	"project-archive/internal/snapshot"
)

func (s *Service) publish(ctx context.Context, p PlanResult, tree *snapshot.Tree, opts ArchiveOptions, m Manifest) (result ArchiveResult, err error) {
	if opts.ResumeID != "" {
		m.ID = opts.ResumeID
	}
	result = ArchiveResult{ID: m.ID, Source: p.Source, Remote: s.Config.Remote, ArchiveStatus: "not_ready", SourceStatus: "kept"}
	if !validID(m.ID) {
		return result, failed("invalid_id", "ID arsip harus terdiri dari 32 digit hex huruf kecil")
	}
	resume := opts.ResumeID != ""
	legacy := m.LegacyID != ""
	if resume && !opts.KeepSource {
		return result, failed("resume_requires_keep_source", "gunakan --keep-source saat melanjutkan arsip")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	work, err := openWorkDir(s.Config.WorkDir)
	if err != nil {
		return result, failed("workspace_unavailable", fmt.Sprintf("membuka work_dir: %v", err))
	}
	defer work.Close()

	run := "run-" + m.ID
	runPath := filepath.Join(s.Config.WorkDir, run)
	var dir *os.File
	var receipt runReceipt
	var reusable bool
	if resume || legacy {
		dir, err = openRunDir(work, run)
		if err != nil && (resume || !errors.Is(err, unix.ENOENT)) {
			return result, failed("invalid_receipt", fmt.Sprintf("tidak dapat membuka run %q: %v", runPath, err))
		}
		if dir != nil {
			receipt, err = readRunReceipt(dir, m.ID)
			if err != nil {
				dir.Close()
				return result, failed("invalid_receipt", fmt.Sprintf("receipt tidak valid di %q: %v", runPath, err))
			}
			matches := receipt.matches(p, m, s.Config.Remote)
			if resume && !matches {
				dir.Close()
				return result, failed("resume_conflict", "path, identitas sumber, remote, atau aturan pengecualian berbeda dari receipt")
			}
			if legacy && matches {
				fingerprint, err := snapshot.Fingerprint(ctx, p.Source, tree)
				if err != nil {
					dir.Close()
					return result, publicationError(ctx, "source_changed", "memeriksa ulang sumber legacy", err)
				}
				matches = fingerprint == receipt.Subset
			}
			if matches {
				err = verifyRunPayload(ctx, dir, receipt.Manifest)
				if err == nil {
					reusable = true
				} else if resume || ctx.Err() != nil {
					dir.Close()
					return result, publicationError(ctx, "invalid_receipt", fmt.Sprintf("snapshot lokal di %q tidak cocok dengan receipt", runPath), err)
				}
			}
			if !reusable {
				err = removeRun(work, dir, run)
				dir.Close()
				dir = nil
				if err != nil {
					return result, failed("workspace_unavailable", fmt.Sprintf("tidak dapat mengganti run legacy %q: %v", runPath, err))
				}
			}
		}
	}
	defer func() {
		if dir == nil {
			return
		}
		defer dir.Close()
		if reusable && err != nil {
			result.RetryPath = runPath
			quote := func(arg string) string { return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'" }
			command := fmt.Sprintf("project-archive archive %s --resume %s --keep-source", quote(p.Source), m.ID)
			if legacy {
				command = fmt.Sprintf("project-archive import-legacy %s --id %s", quote(filepath.Dir(filepath.Dir(p.Source))), quote(m.LegacyID))
			}
			err = fmt.Errorf("%w; ulangi dengan %s; jika dibatalkan, bersihkan hanya direktori run %q", err, command, runPath)
			return
		}
		if cleanupErr := removeRun(work, dir, run); cleanupErr != nil {
			cleanupErr = failed("workspace_cleanup_failed", fmt.Sprintf("arsip %s: tidak dapat membersihkan direktori run %q: %v", m.ID, runPath, cleanupErr))
			err = errors.Join(err, cleanupErr)
		}
	}()
	if reusable {
		m = receipt.Manifest
		result.ArchiveStatus = receipt.Status
		result.ArchiveBytes = &m.SizeBytes
	}

	client := rclone.Client{Remote: s.Config.Remote}
	payloadKey, manifestKey := m.ID+"/"+payloadName, m.ID+"/"+manifestName
	payload, manifest, remoteSize, err := publicationObjects(ctx, client, m.ID)
	if err != nil {
		return result, err
	}
	if (!resume && !legacy && (payload || manifest)) || (manifest && !payload) {
		return result, failed("remote_conflict", "ID arsip sudah berisi objek yang tidak dapat dilanjutkan dengan aman")
	}

	var manifestBytes []byte
	if !reusable {
		if err := checkPackSpace(work, tree); err != nil {
			return result, err
		}
		if err := unix.Mkdirat(int(work.Fd()), run, 0o700); err != nil {
			return result, publicationError(ctx, "workspace_unavailable", fmt.Sprintf("membuat direktori run %q", runPath), err)
		}
		dir, err = openRunDir(work, run)
		if err != nil {
			cleanupErr := unix.Unlinkat(int(work.Fd()), run, unix.AT_REMOVEDIR)
			return result, publicationError(ctx, "workspace_unavailable", fmt.Sprintf("membuka direktori run %q", runPath), errors.Join(err, cleanupErr))
		}
		packing := publishProgress(opts, "packing", &tree.PackBytes)
		packing(0)
		checksum, size, subset, err := snapshot.Pack(ctx, p.Source, tree, filepath.Join(runPath, payloadName), packing)
		if err != nil {
			code := "pack_failed"
			if errors.Is(err, snapshot.ErrSourceChanged) {
				code = "source_changed"
			}
			return result, publicationError(ctx, code, "menyiapkan dan memverifikasi snapshot lokal", err)
		}
		if tree.PackDigest != "" && subset != tree.PackDigest {
			return result, failed("source_changed", "fingerprint snapshot berbeda dari baseline sumber")
		}
		m.Version, m.Name, m.SourceRel = 1, path.Base(p.SourceRel), p.SourceRel
		m.SizeBytes, m.SHA256 = size, checksum
		m.Exclusions = p.Exclusions
		m.Policy = p.policyRecord()
		if m.Exclusions == nil {
			m.Exclusions = []string{}
		}
		result.ArchiveBytes = &m.SizeBytes
		receipt = runReceipt{
			Version: 1, Manifest: m, Source: p.Source, Remote: s.Config.Remote, Device: tree.Dev, Inode: tree.Ino,
			Subset: subset, Full: tree.FullDigest, Status: "not_ready",
		}
		manifestBytes, err = json.Marshal(m)
		if err != nil {
			return result, err
		}
		if _, err := decodeManifestBytes(manifestBytes, m.ID); err != nil {
			return result, err
		}
		f, err := openRunFile(dir, payloadName)
		if err != nil {
			return result, publicationError(ctx, "workspace_unavailable", "membuka snapshot terverifikasi", err)
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return result, publicationError(ctx, "workspace_unavailable", "menyimpan snapshot terverifikasi", err)
		}
		if err := saveRunReceipt(dir, receipt); err != nil {
			return result, publicationError(ctx, "workspace_unavailable", "menyimpan receipt sebelum upload", err)
		}
		reusable = true
	}

	if manifestBytes == nil {
		manifestBytes, err = json.Marshal(m)
		if err != nil {
			return result, err
		}
	}
	checkManifest := func() error {
		got, err := readRemoteManifest(ctx, client, m.ID)
		if err != nil {
			return remoteFailure(err)
		}
		if !bytes.Equal(got, manifestBytes) {
			return failed("remote_conflict", "manifest remote berbeda dari manifest lokal; tidak ditimpa")
		}
		return nil
	}
	if manifest {
		if err := checkManifest(); err != nil {
			return result, err
		}
	}
	if payload {
		if remoteSize != m.SizeBytes {
			return result, failed("remote_conflict", "ukuran payload remote berbeda dari snapshot lokal; tidak ditimpa")
		}
	} else {
		upload := publishProgress(opts, "upload", &m.SizeBytes)
		upload(0)
		if err := client.Put(ctx, filepath.Join(runPath, payloadName), payloadKey, upload); err != nil {
			return result, fmt.Errorf("mengunggah snapshot: %w", remoteFailure(err))
		}
		upload(m.SizeBytes)
	}
	if err := verifyRemotePayload(ctx, client, m, opts); err != nil {
		if payload && ErrorCode(err) == "verification_failed" {
			return result, failed("remote_conflict", "checksum payload remote berbeda dari snapshot lokal; tidak ditimpa")
		}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	manifestProgress := publishProgress(opts, "manifest", nil)
	manifestProgress(0)
	if !manifest {
		present, foundManifest, size, err := publicationObjects(ctx, client, m.ID)
		if err != nil {
			return result, err
		}
		if foundManifest || !present || size != m.SizeBytes {
			return result, failed("remote_conflict", "namespace remote berubah sebelum manifest diterbitkan")
		}
		localManifest, err := writeRunManifest(dir, runPath, manifestBytes)
		if err != nil {
			return result, publicationError(ctx, "workspace_unavailable", "menyimpan manifest untuk upload", err)
		}
		if receipt.Status != "unconfirmed" {
			receipt.Status = "unconfirmed"
			if err := saveRunReceipt(dir, receipt); err != nil {
				return result, publicationError(ctx, "workspace_unavailable", "merekam status sebelum upload manifest", err)
			}
		}
		result.ArchiveStatus = "unconfirmed"
		if err := client.Put(ctx, localManifest, manifestKey, nil); err != nil {
			return result, fmt.Errorf("belum dapat memastikan publikasi manifest %s: %w", m.ID, remoteFailure(err))
		}
		if err := checkManifest(); err != nil {
			return result, err
		}
	} else {
		result.ArchiveStatus = "unconfirmed"
	}
	info, err := s.Inspect(ctx, m.ID)
	if err != nil {
		return result, err
	}
	if !info.Ready || !equalPublishManifest(info.Manifest, m) {
		return result, failed("publication_unconfirmed", "manifest atau payload belum terlihat dengan metadata yang sesuai")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.ArchiveStatus = "ready"
	return result, nil
}

func publicationObjects(ctx context.Context, client rclone.Client, id string) (payload, manifest bool, size int64, err error) {
	objects, err := client.Objects(ctx, id)
	if err != nil {
		return false, false, 0, remoteFailure(err)
	}
	var folder bool
	for _, obj := range objects {
		switch obj.Path {
		case id:
			if obj.IsDir && !folder {
				folder = true
				continue
			}
		case id + "/" + payloadName:
			if !obj.IsDir && !payload {
				payload, size = true, obj.Size
				continue
			}
		case id + "/" + manifestName:
			if !obj.IsDir && !manifest {
				manifest = true
				continue
			}
		}
		return false, false, 0, failed("remote_conflict", "namespace ID berisi path yang ambigu atau objek lain")
	}
	return payload, manifest, size, nil
}

func equalPublishManifest(a, b Manifest) bool {
	return a.Version == b.Version && a.ID == b.ID && a.Name == b.Name && a.SourceRel == b.SourceRel &&
		a.ArchivedAt == b.ArchivedAt && a.SizeBytes == b.SizeBytes && a.SHA256 == b.SHA256 &&
		samePolicy(a.Policy, b.Policy) && slices.Equal(a.Exclusions, b.Exclusions) && a.LegacyID == b.LegacyID && a.LegacyArchivedAt == b.LegacyArchivedAt
}

func checkPackSpace(work *os.File, tree *snapshot.Tree) error {
	const fixed, perEntry = 1 << 20, 8 << 10
	if tree.PackBytes > math.MaxInt64-fixed || uint64(len(tree.Entries)) > (math.MaxInt64-fixed-uint64(tree.PackBytes))/perEntry {
		return failed("insufficient_space", "estimasi kebutuhan snapshot melampaui ukuran filesystem")
	}
	required := uint64(tree.PackBytes) + fixed + perEntry*uint64(len(tree.Entries))
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(work.Fd()), &stat); err != nil {
		return failed("workspace_unavailable", fmt.Sprintf("memeriksa ruang kosong work_dir: %v", err))
	}
	hi, available := bits.Mul64(uint64(stat.Bavail), uint64(stat.Bsize))
	if hi == 0 && available < required {
		return failed("insufficient_space", fmt.Sprintf("work_dir memerlukan sekitar %d byte, tersedia %d byte", required, available))
	}
	return nil
}

func writeRunManifest(dir *os.File, runPath string, data []byte) (string, error) {
	if err := unix.Unlinkat(int(dir.Fd()), manifestName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return "", err
	}
	fd, err := unix.Openat(int(dir.Fd()), manifestName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), manifestName)
	_, err = f.Write(data)
	return filepath.Join(runPath, manifestName), errors.Join(err, f.Close())
}

func publicationError(ctx context.Context, code, operation string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, unix.ENOSPC) {
		code = "insufficient_space"
	}
	return failed(code, fmt.Sprintf("%s: %v", operation, err))
}

func publishProgress(opts ArchiveOptions, stage string, total *int64) func(int64) {
	return func(n int64) {
		if opts.OnProgress != nil {
			opts.OnProgress(Progress{Stage: stage, DoneBytes: n, TotalBytes: total})
		}
	}
}

type readbackDigest struct {
	hash.Hash
	bytes int64
	event func(int64)
}

func (w *readbackDigest) Write(p []byte) (int, error) {
	n, err := w.Hash.Write(p)
	w.bytes += int64(n)
	w.event(w.bytes)
	return n, err
}

func verifyRemotePayload(ctx context.Context, client rclone.Client, m Manifest, opts ArchiveOptions) error {
	progress := publishProgress(opts, "verify", &m.SizeBytes)
	progress(0)
	w := &readbackDigest{Hash: sha256.New(), event: progress}
	if err := client.Cat(ctx, m.ID+"/"+payloadName, w); err != nil {
		return fmt.Errorf("membaca balik snapshot: %w", remoteFailure(err))
	}
	if w.bytes != m.SizeBytes || hex.EncodeToString(w.Sum(nil)) != m.SHA256 {
		return failed("verification_failed", "ukuran atau checksum snapshot remote tidak cocok")
	}
	return nil
}
