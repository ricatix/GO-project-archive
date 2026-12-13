package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

type legacyReader struct {
	path        string
	rootFD      *os.File
	itemsFD     *os.File
	manifestsFD *os.File
	entries     map[string]legacyPair
}

type legacyPair struct {
	item, manifest, duplicate bool
}

func openLegacy(root string) (*legacyReader, error) {
	if root == "" {
		return nil, failed("legacy_root_unavailable", "path root arsip lama kosong")
	}
	for part := range strings.SplitSeq(root, string(filepath.Separator)) {
		if part == ".." {
			return nil, failed("legacy_root_unavailable", "path root arsip lama tidak boleh memuat segmen ..")
		}
	}
	path, err := filepath.Abs(root)
	if err != nil {
		return nil, failed("legacy_root_unavailable", "path root arsip lama tidak dapat diakses")
	}
	fd, err := fsops.OpenDir(path)
	if err != nil {
		return nil, failed("legacy_root_unavailable", "root arsip lama harus berupa direktori yang dapat dibaca tanpa symlink")
	}
	r := &legacyReader{path: path, rootFD: fd}
	items, itemsErr := fsops.OpenDirAt(int(fd.Fd()), "items")
	manifests, manifestsErr := fsops.OpenDirAt(int(fd.Fd()), "manifests")
	r.itemsFD, r.manifestsFD = items, manifests
	if itemsErr == nil && manifestsErr == nil {
		return r, nil
	}
	if errors.Is(itemsErr, os.ErrNotExist) && errors.Is(manifestsErr, os.ErrNotExist) {
		if _, err := fd.Readdirnames(1); err == io.EOF {
			return r, nil
		}
	}
	r.close()
	return nil, failed("legacy_root_unavailable", "arsip lama harus memiliki direktori items dan manifests yang dapat dibaca tanpa symlink")
}

func (r *legacyReader) close() {
	for _, fd := range [...]*os.File{r.manifestsFD, r.itemsFD, r.rootFD} {
		if fd != nil {
			_ = fd.Close()
		}
	}
}

func validLegacyReaderID(id string) bool {
	return id != "." && id != ".." && manifestLegacyID.MatchString(id)
}

func (r *legacyReader) readEntries() error {
	if r.entries != nil {
		return nil
	}
	entries := make(map[string]legacyPair)
	if r.itemsFD != nil {
		items, err := r.itemsFD.Readdirnames(-1)
		if err != nil {
			return failed("legacy_root_unavailable", "isi direktori items tidak dapat dibaca")
		}
		manifests, err := r.manifestsFD.Readdirnames(-1)
		if err != nil {
			return failed("legacy_root_unavailable", "isi direktori manifests tidak dapat dibaca")
		}
		for _, id := range items {
			if validLegacyReaderID(id) {
				entries[id] = legacyPair{item: true, duplicate: entries[id].item}
			}
		}
		for _, name := range manifests {
			if id, ok := strings.CutSuffix(name, ".json"); ok && validLegacyReaderID(id) {
				pair := entries[id]
				pair.duplicate = pair.duplicate || pair.manifest
				pair.manifest = true
				entries[id] = pair
			}
		}
	}
	r.entries = entries
	return nil
}

func (r *legacyReader) ids(filter string) ([]string, error) {
	if err := r.readEntries(); err != nil {
		return nil, err
	}
	if filter != "" {
		if _, ok := r.entries[filter]; !ok {
			return nil, failed("legacy_not_found", "ID arsip lama tidak ditemukan")
		}
		return []string{filter}, nil
	}
	ids := make([]string, 0, len(r.entries))
	for id := range r.entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (r *legacyReader) item(id string) (source string, archivedAt string, err error) {
	invalid := func(message string) (string, string, error) {
		return "", "", failed("invalid_legacy", message)
	}
	if err := r.readEntries(); err != nil {
		return "", "", err
	}
	// On case-insensitive volumes, openat alone may match a different ID spelling.
	pair := r.entries[id]
	if pair.duplicate {
		return invalid("terdapat duplikat nama item atau manifest arsip lama")
	}
	if !pair.item || !pair.manifest {
		return invalid("item atau manifest arsip lama tidak ditemukan dengan nama yang sama persis")
	}
	item, err := fsops.OpenDirAt(int(r.itemsFD.Fd()), id)
	if err != nil {
		return invalid("item arsip lama bukan direktori yang dapat dibaca tanpa symlink")
	}
	_ = item.Close()

	parent, name := int(r.manifestsFD.Fd()), id+".json"
	var before unix.Stat_t
	if err := unix.Fstatat(parent, name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil || before.Mode&unix.S_IFMT != unix.S_IFREG {
		return invalid("manifest arsip lama bukan file reguler")
	}
	// A replacement FIFO must not block open before the descriptor can be checked.
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return invalid("manifest arsip lama tidak dapat dibaca")
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != before.Dev || st.Ino != before.Ino {
		return invalid("manifest arsip lama berubah atau tidak dapat dibaca sebagai file reguler")
	}
	if st.Size > maxManifestSize {
		return invalid("ukuran manifest arsip lama melebihi 1 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxManifestSize+1))
	if err != nil {
		return invalid("manifest arsip lama tidak dapat dibaca")
	}
	if len(data) > maxManifestSize {
		return invalid("ukuran manifest arsip lama melebihi 1 MiB")
	}
	return decodeLegacyReaderManifest(data, id)
}

var legacyReaderTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func decodeLegacyReaderManifest(data []byte, id string) (source string, archivedAt string, err error) {
	invalid := func() (string, string, error) {
		return "", "", failed("invalid_legacy", "manifest arsip lama harus memiliki id yang cocok, source relatif, dan archived_at RFC3339")
	}
	if !utf8.Valid(data) {
		return invalid()
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return invalid()
	}
	var manifestID string
	fields := map[string]*string{"id": &manifestID, "source": &source, "archived_at": &archivedAt}
	var ignored json.RawMessage
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return invalid()
		}
		if dest, known := fields[key]; known {
			if dest == nil || d.Decode(dest) != nil {
				return invalid()
			}
			fields[key] = nil
		} else if err := d.Decode(&ignored); err != nil {
			return invalid()
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return invalid()
	}
	if _, err := d.Token(); err != io.EOF {
		return invalid()
	}
	if manifestID != id || !validConfigRel(source) || !legacyReaderTimestamp.MatchString(archivedAt) {
		return invalid()
	}
	date, err := time.Parse(time.RFC3339, archivedAt)
	if err != nil {
		return invalid()
	}
	date = date.UTC()
	if date.Year() < 0 || date.Year() > 9999 {
		return invalid()
	}
	return source, date.Format(time.RFC3339Nano), nil
}
