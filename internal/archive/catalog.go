package archive

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"project-archive/internal/rclone"
)

const (
	payloadName     = "snapshot.tar.zst"
	manifestName    = "manifest.json"
	maxManifestSize = 1 << 20
)

var (
	manifestTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|\+00:00)$`)
	manifestLegacyID  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func validID(id string) bool { return lowerHex(id, 32) }

func lowerHex(s string, length int) bool {
	if len(s) != length {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func decodeManifest(rd io.Reader, id string) (Manifest, error) {
	data, err := io.ReadAll(io.LimitReader(rd, maxManifestSize+1))
	if err != nil {
		return Manifest{}, err
	}
	return decodeManifestBytes(data, id)
}

func decodeManifestBytes(data []byte, id string) (Manifest, error) {
	invalid := func() (Manifest, error) {
		return Manifest{}, failed("invalid_manifest", "manifest tidak sesuai format arsip versi 1")
	}
	if len(data) > maxManifestSize {
		return Manifest{}, manifestTooLarge()
	}
	if !utf8.Valid(data) {
		return invalid()
	}
	var m Manifest
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return invalid()
	}
	fields := map[string]any{
		"version": &m.Version, "id": &m.ID, "name": &m.Name, "source_rel": &m.SourceRel,
		"archived_at": &m.ArchivedAt, "size_bytes": &m.SizeBytes, "sha256": &m.SHA256,
		"exclusions": &m.Exclusions, "policy": &m.Policy, "legacy_id": &m.LegacyID, "legacy_archived_at": &m.LegacyArchivedAt,
	}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil || d.Decode(fields[key]) != nil {
			return invalid()
		}
		delete(fields, key)
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return invalid()
	}
	if _, err := d.Token(); err != io.EOF {
		return invalid()
	}
	if m.Version != 1 || m.ID != id || !validID(id) || !validConfigRel(m.SourceRel) ||
		m.Name != path.Base(m.SourceRel) || m.SizeBytes <= 0 || !lowerHex(m.SHA256, 64) ||
		!validManifestTime(m.ArchivedAt) || m.Exclusions == nil || !m.Policy.valid() {
		return invalid()
	}
	for i, rule := range m.Exclusions {
		if !validConfigRel(strings.TrimSuffix(rule, "/")) || strings.ContainsAny(rule, "*?[]") ||
			(i > 0 && m.Exclusions[i-1] >= rule) {
			return invalid()
		}
	}
	if fields["legacy_id"] == nil || fields["legacy_archived_at"] == nil {
		if m.LegacyID == "." || m.LegacyID == ".." || !manifestLegacyID.MatchString(m.LegacyID) || !validManifestTime(m.LegacyArchivedAt) {
			return invalid()
		}
	}
	return m, nil
}

func validManifestTime(s string) bool {
	if !manifestTimestamp.MatchString(s) {
		return false
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

func manifestTooLarge() error {
	return failed("invalid_manifest", "ukuran manifest melebihi 1 MiB")
}

// Embedding bytes.Buffer would expose ReadFrom, bypassing the write limit.
type manifestBuffer struct{ buf bytes.Buffer }

func (b *manifestBuffer) Write(p []byte) (int, error) {
	if len(p) > maxManifestSize-b.buf.Len() {
		return 0, manifestTooLarge()
	}
	return b.buf.Write(p)
}

func readRemoteManifest(ctx context.Context, client rclone.Client, id string) ([]byte, error) {
	var dst manifestBuffer
	if err := client.Cat(ctx, id+"/"+manifestName, &dst); err != nil {
		return nil, err
	}
	return dst.buf.Bytes(), nil
}

type archiveObjects struct {
	root, manifest, payload *rclone.Object
	conflict                bool
}

func indexArchiveObjects(objects []rclone.Object) map[string]archiveObjects {
	byID := make(map[string]archiveObjects)
	for i := range objects {
		obj := &objects[i]
		id, name, child := strings.Cut(obj.Path, "/")
		if !validID(id) {
			continue
		}
		a := byID[id]
		switch {
		case !child:
			a.conflict = a.conflict || a.root != nil || !obj.IsDir
			a.root = obj
		case name == manifestName:
			a.conflict = a.conflict || a.manifest != nil || obj.IsDir
			a.manifest = obj
		case name == payloadName:
			a.conflict = a.conflict || a.payload != nil || obj.IsDir
			a.payload = obj
		default:
			continue
		}
		byID[id] = a
	}
	return byID
}

func inspectListedArchive(ctx context.Context, client rclone.Client, id string, a archiveObjects) (ArchiveInfo, bool, error) {
	if a.conflict {
		return ArchiveInfo{}, false, failed("remote_conflict", "path arsip ambigu atau jenis objek tidak sesuai")
	}
	if a.manifest == nil {
		return ArchiveInfo{}, false, nil
	}
	if a.manifest.Size > maxManifestSize {
		return ArchiveInfo{}, false, manifestTooLarge()
	}
	data, err := readRemoteManifest(ctx, client, id)
	if errors.Is(err, rclone.ErrFileMissing) {
		return ArchiveInfo{}, false, nil
	}
	if err != nil {
		return ArchiveInfo{}, false, remoteFailure(err)
	}
	m, err := decodeManifestBytes(data, id)
	if err != nil {
		return ArchiveInfo{}, false, err
	}
	return ArchiveInfo{Manifest: m, Ready: a.payload != nil && a.payload.Size == m.SizeBytes}, true, nil
}

func (s *Service) lookup(ctx context.Context, id string) (ArchiveInfo, bool, error) {
	if !validID(id) {
		return ArchiveInfo{}, false, failed("invalid_id", "ID arsip harus berisi 32 karakter hex huruf kecil")
	}
	client := rclone.Client{Remote: s.Config.Remote}
	objects, err := client.Objects(ctx, id)
	if err != nil {
		return ArchiveInfo{}, false, remoteFailure(err)
	}
	return inspectListedArchive(ctx, client, id, indexArchiveObjects(objects)[id])
}

func (s *Service) Inspect(ctx context.Context, id string) (ArchiveInfo, error) {
	info, found, err := s.lookup(ctx, id)
	if err != nil {
		return ArchiveInfo{}, err
	}
	if !found {
		return ArchiveInfo{}, failed("archive_not_found", "manifest arsip tidak ditemukan")
	}
	return info, nil
}

func (s *Service) List(ctx context.Context) (Catalog, error) {
	empty := Catalog{Archives: []ArchiveInfo{}, Warnings: []string{}}
	client := rclone.Client{Remote: s.Config.Remote}
	objects, err := client.Objects(ctx, "")
	if err != nil {
		return empty, remoteFailure(err)
	}
	catalog := empty
	for id, a := range indexArchiveObjects(objects) {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		if a.manifest == nil {
			continue
		}
		info, found, err := inspectListedArchive(ctx, client, id, a)
		switch {
		case err != nil:
			switch ErrorCode(err) {
			case "invalid_manifest", "remote_conflict":
				catalog.Warnings = append(catalog.Warnings, id+": "+err.Error())
			default:
				return empty, err
			}
		case !found:
			catalog.Warnings = append(catalog.Warnings, id+": manifest hilang setelah listing")
		case a.payload == nil:
			catalog.Warnings = append(catalog.Warnings, id+": payload tidak ditemukan")
		case !info.Ready:
			catalog.Warnings = append(catalog.Warnings, id+": ukuran payload tidak cocok dengan manifest")
		default:
			catalog.Archives = append(catalog.Archives, info)
		}
	}
	slices.Sort(catalog.Warnings)
	slices.SortFunc(catalog.Archives, func(a, b ArchiveInfo) int {
		if a.ArchivedAt != b.ArchivedAt {
			ta, _ := time.Parse(time.RFC3339, a.ArchivedAt)
			tb, _ := time.Parse(time.RFC3339, b.ArchivedAt)
			if c := tb.Compare(ta); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return catalog, nil
}

func remoteFailure(err error) error {
	var f *Failure
	switch {
	case err == nil, errors.As(err, &f), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, rclone.ErrAmbiguous):
		return failed("remote_conflict", "path remote ambigu atau jenis objek tidak sesuai")
	case errors.Is(err, rclone.ErrRemoteUnavailable):
		return failed("remote_unavailable", "remote tidak dapat diakses")
	case errors.Is(err, rclone.ErrFileMissing), errors.Is(err, rclone.ErrDirMissing):
		return failed("remote_missing", "path remote tidak ditemukan")
	default:
		return failed("transfer_failed", "operasi transfer remote gagal")
	}
}
