package archive

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const restoreTestID = "02468ace02468ace02468ace02468ace"

func restoreFixture(t *testing.T, corrupt bool) (Service, string, string) {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone tidak tersedia")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(tmp, "rclone.conf")
	if err := os.WriteFile(config, []byte("[restore]\ntype = local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RCLONE_CONFIG", config)
	remote := filepath.Join(tmp, "remote")
	objects := filepath.Join(remote, restoreTestID)
	projects := filepath.Join(tmp, "projects")
	for _, p := range []string{objects, projects} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var packed bytes.Buffer
	zw, err := zstd.NewWriter(&packed, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	const text = "restored fixture"
	for _, h := range []*tar.Header{
		{Name: ".", Typeflag: tar.TypeDir, Mode: 0o750},
		{Name: "data", Typeflag: tar.TypeReg, Mode: 0o640, Size: int64(len(text))},
		{Name: "locked", Typeflag: tar.TypeDir, Mode: 0},
		{Name: "locked/inner", Typeflag: tar.TypeDir, Mode: 0o500},
		{Name: "locked/inner/data", Typeflag: tar.TypeReg, Mode: 0, Size: int64(len(text))},
		{Name: "alias", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: "data"},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Version: 1, ID: restoreTestID, Name: "site", SourceRel: "site", ArchivedAt: "2025-02-03T04:05:06Z", SizeBytes: int64(packed.Len()), SHA256: fmt.Sprintf("%x", sha256.Sum256(packed.Bytes())), Exclusions: []string{}}
	if corrupt {
		// Keep the tar valid to prove that restore checks the actual SHA-256.
		m.SHA256 = strings.Repeat("0", 64)
	}
	for name, data := range map[string][]byte{
		"snapshot.tar.zst": packed.Bytes(),
		"manifest.json":    catalogManifestJSON(t, m),
	} {
		if err := os.WriteFile(filepath.Join(objects, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Service{Config: Config{Remote: "restore:" + remote, ProjectsRoot: projects}}, projects, objects
}

func assertRestoreChildren(t *testing.T, parent string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("entries in %s = %v, want %v", parent, entries, want)
	}
	for i, e := range entries {
		if e.Name() != want[i] {
			t.Errorf("entry %d = %q, want %q", i, e.Name(), want[i])
		}
	}
}

func TestRestorePublishesVerifiedTreeWithoutChangingRemote(t *testing.T) {
	s, parent, objects := restoreFixture(t, false)
	before := map[string][]byte{}
	for _, name := range []string{"manifest.json", "snapshot.tar.zst"} {
		data, err := os.ReadFile(filepath.Join(objects, name))
		if err != nil {
			t.Fatal(err)
		}
		before[name] = data
	}
	result, err := s.Restore(t.Context(), restoreTestID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(parent, "site")
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(dest, "locked"), 0o700)
		_ = os.Chmod(filepath.Join(dest, "locked", "inner"), 0o700)
	})
	if result.ID != restoreTestID || result.Destination != dest {
		t.Errorf("result = %+v", result)
	}
	data, err := os.ReadFile(filepath.Join(dest, "alias"))
	if err != nil || string(data) != "restored fixture" {
		t.Errorf("restored alias = %q, %v", data, err)
	}
	for name, mode := range map[string]os.FileMode{".": 0o750, "data": 0o640, "locked": 0} {
		info, err := os.Stat(filepath.Join(dest, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %o, want %o", name, info.Mode().Perm(), mode)
		}
	}
	assertRestoreChildren(t, parent, "site")
	assertRestoreChildren(t, objects, "manifest.json", "snapshot.tar.zst")
	for name, original := range before {
		data, err := os.ReadFile(filepath.Join(objects, name))
		if err != nil || !bytes.Equal(data, original) {
			t.Errorf("remote object %s changed: %v", name, err)
		}
	}
}

func TestRestoreRejectsCorruptionBeforeExtraction(t *testing.T) {
	s, parent, _ := restoreFixture(t, true)
	_, err := s.Restore(t.Context(), restoreTestID, "", func(p Progress) {
		if p.Stage == "extract" {
			t.Error("extraction started despite a checksum mismatch")
		}
	})
	if ErrorCode(err) != "verification_failed" {
		t.Fatalf("expected verification_failed, got %v", err)
	}
	assertRestoreChildren(t, parent)
}

func TestRestoreBoundsDownloadAfterInspect(t *testing.T) {
	for _, change := range []string{"oversize", "short"} {
		t.Run(change, func(t *testing.T) {
			s, parent, objects := restoreFixture(t, false)
			payload := filepath.Join(objects, "snapshot.tar.zst")
			changed := false
			_, err := s.Restore(t.Context(), restoreTestID, "", func(p Progress) {
				if p.Stage == "extract" {
					t.Error("extraction started with an incorrect payload size")
				}
				if p.Stage != "download" || p.DoneBytes != 0 || changed {
					return
				}
				changed = true
				if change == "short" {
					if err := os.Truncate(payload, 1); err != nil {
						t.Fatal(err)
					}
					return
				}
				f, err := os.OpenFile(payload, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString("more bytes")
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
			})
			if ErrorCode(err) != "verification_failed" {
				t.Fatalf("expected verification_failed, got %v", err)
			}
			assertRestoreChildren(t, parent)
		})
	}
}

func TestRestoreRefusesExistingDestination(t *testing.T) {
	for _, kind := range []string{"file", "directory", "broken symlink"} {
		t.Run(kind, func(t *testing.T) {
			s, parent, _ := restoreFixture(t, false)
			dest := filepath.Join(parent, "site")
			var err error
			switch kind {
			case "file":
				err = os.WriteFile(dest, []byte("original"), 0o600)
			case "directory":
				err = os.Mkdir(dest, 0o700)
			case "broken symlink":
				err = os.Symlink("missing", dest)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(dest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Restore(t.Context(), restoreTestID, dest, nil); ErrorCode(err) != "destination_exists" {
				t.Fatalf("expected destination_exists, got %v", err)
			}
			after, err := os.Lstat(dest)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("original destination replaced: %v", err)
			}
			assertRestoreChildren(t, parent, "site")
		})
	}
}

func TestRestoreDoesNotReplaceCompetingEmptyDirectory(t *testing.T) {
	s, parent, _ := restoreFixture(t, false)
	dest := filepath.Join(parent, "site")
	var competing os.FileInfo
	_, err := s.Restore(t.Context(), restoreTestID, dest, func(p Progress) {
		if p.Stage != "extract" || competing != nil {
			return
		}
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		competing, err = os.Lstat(dest)
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("hasil publish bersaing: %v", err)
	if ErrorCode(err) != "destination_exists" {
		t.Fatalf("expected destination_exists, got %v", err)
	}
	after, err := os.Lstat(dest)
	if err != nil || competing == nil || !os.SameFile(competing, after) {
		t.Fatalf("competing directory replaced: %v", err)
	}
	assertRestoreChildren(t, dest)
	assertRestoreChildren(t, parent, "site")
}

func TestRestoreDoesNotPublishIntoReplacedParent(t *testing.T) {
	s, parent, _ := restoreFixture(t, false)
	moved := parent + "-moved"
	_, err := s.Restore(t.Context(), restoreTestID, "", func(p Progress) {
		if p.Stage != "extract" {
			return
		}
		if err := os.Rename(parent, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
	})
	if ErrorCode(err) != "restore_destination_unavailable" {
		t.Fatalf("expected unavailable destination, got %v", err)
	}
	assertRestoreChildren(t, parent)
	assertRestoreChildren(t, moved)
}

func TestRestoreRejectsSymlinkedOrMissingParent(t *testing.T) {
	s, parent, _ := restoreFixture(t, false)
	actual := filepath.Join(parent, "actual")
	if err := os.Mkdir(actual, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(actual, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{alias, filepath.Join(parent, "missing")} {
		s.Config.ProjectsRoot = root
		_, err := s.Restore(t.Context(), restoreTestID, "", nil)
		if ErrorCode(err) != "restore_destination_unavailable" || !strings.Contains(err.Error(), "--to") {
			t.Fatalf("expected unavailable default with --to guidance, got %v", err)
		}
	}
	assertRestoreChildren(t, actual)
	assertRestoreChildren(t, parent, "actual", "alias")
}
