package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"project-archive/internal/rclone"
)

const catalogTestID = "0123456789abcdef0123456789abcdef"

func testCatalogManifest(id, at string) Manifest {
	return Manifest{
		Version: 1, ID: id, Name: "site", SourceRel: "group/site", ArchivedAt: at,
		SizeBytes: 4, SHA256: "3a6eb0790f39ac87c94f3856b2dd2c5d110e6811602261a9a923d3bb23adc8b7", Exclusions: []string{"node_modules/"},
	}
}

func catalogManifestJSON(t *testing.T, m Manifest) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeManifestRejectsInvalidIdentityAndMetadata(t *testing.T) {
	good := testCatalogManifest(catalogTestID, "2025-01-02T03:04:05Z")
	for name, mutate := range map[string]func(*Manifest){
		"version":        func(m *Manifest) { m.Version = 2 },
		"foreign ID":     func(m *Manifest) { m.ID = strings.Repeat("a", 32) },
		"path escape":    func(m *Manifest) { m.SourceRel = "group/../site" },
		"windows path":   func(m *Manifest) { m.SourceRel = `group\site` },
		"absolute":       func(m *Manifest) { m.SourceRel = "/home/site" },
		"name":           func(m *Manifest) { m.Name = "other" },
		"timestamp":      func(m *Manifest) { m.ArchivedAt = "2025-01-02T03:04:05+01:00" },
		"size":           func(m *Manifest) { m.SizeBytes = 0 },
		"hash":           func(m *Manifest) { m.SHA256 = strings.ToUpper(m.SHA256) },
		"exclusions":     func(m *Manifest) { m.Exclusions = []string{"node_modules/", "../escape"} },
		"legacy ID only": func(m *Manifest) { m.LegacyID = "old-archive" },
	} {
		t.Run(name, func(t *testing.T) {
			m := good
			mutate(&m)
			if _, err := decodeManifest(bytes.NewReader(catalogManifestJSON(t, m)), catalogTestID); ErrorCode(err) != "invalid_manifest" {
				t.Fatalf("expected invalid_manifest, got %v", err)
			}
		})
	}
	b := catalogManifestJSON(t, good)
	exact := string(b) + strings.Repeat(" ", (1<<20)-len(b))
	if m, err := decodeManifest(strings.NewReader(exact), catalogTestID); err != nil || m.SourceRel != "group/site" {
		t.Fatalf("valid manifest at 1 MiB: %+v, %v", m, err)
	}
	for name, input := range map[string]string{
		"trailing value":    string(b) + "\n{}",
		"duplicate version": `{"version":3,` + string(b[1:]),
		"oversize":          exact + " ",
		"invalid UTF-8":     "{" + string([]byte{0xff}) + "}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeManifest(strings.NewReader(input), catalogTestID); ErrorCode(err) != "invalid_manifest" {
				t.Fatalf("expected invalid_manifest, got %v", err)
			}
		})
	}
}

func TestCatalogLocal(t *testing.T) {
	binary, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone tidak tersedia")
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	config := filepath.Join(tmp, "rclone.conf")
	if err := os.WriteFile(config, []byte("[catalog]\ntype = local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RCLONE_CONFIG", config)
	root := filepath.Join(tmp, "new", "remote")
	s := Service{Config: Config{Remote: "catalog:" + root}}
	ctx := t.Context()
	empty, err := s.List(ctx)
	if err != nil || empty.Archives == nil || empty.Warnings == nil || len(empty.Archives)+len(empty.Warnings) != 0 {
		t.Fatalf("missing prefix: %+v, %v", empty, err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("List must not create the prefix, stat: %v", err)
	}
	write := func(id, name string, content []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, id, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idA, idB, idC := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	missing, wrongSize, orphan, oversized, invalid := strings.Repeat("d", 32), strings.Repeat("e", 32), strings.Repeat("f", 32), strings.Repeat("1", 32), strings.Repeat("2", 32)
	for id, at := range map[string]string{idA: "2024-02-01T00:00:00Z", idB: "2025-02-01T00:00:00Z", idC: "2025-02-01T00:00:00Z", missing: "2025-02-01T00:00:00Z", wrongSize: "2025-02-01T00:00:00Z"} {
		write(id, "manifest.json", catalogManifestJSON(t, testCatalogManifest(id, at)))
		if id != missing && id != wrongSize {
			write(id, "snapshot.tar.zst", []byte("data"))
		}
	}
	write(wrongSize, "snapshot.tar.zst", []byte("bad"))
	write(orphan, "snapshot.tar.zst", []byte("data"))
	write(oversized, "manifest.json", bytes.Repeat([]byte(" "), (1<<20)+1))
	write(invalid, "manifest.json", []byte(`{"version":2}`))
	write("not-an-id", "manifest.json", []byte(`{}`))
	if err := os.WriteFile(filepath.Join(root, strings.Repeat("3", 32)), []byte("not an archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, info := range catalog.Archives {
		if !info.Ready {
			t.Errorf("non-ready archive listed: %s", info.ID)
		}
		ids = append(ids, info.ID)
	}
	if !reflect.DeepEqual(ids, []string{idB, idC, idA}) {
		t.Errorf("catalog IDs: %v", ids)
	}
	warnings := catalog.Warnings
	warningText := strings.Join(warnings, "\n")
	for _, id := range []string{oversized, invalid, missing, wrongSize} {
		if !strings.Contains(warningText, id) {
			t.Errorf("warning missing for %s: %v", id, warnings)
		}
	}
	if len(warnings) != 4 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	info, err := s.Inspect(ctx, missing)
	if err != nil || info.Ready || info.ID != missing || info.Name != "site" {
		t.Errorf("retry delete metadata: %+v, %v", info, err)
	}
	if _, err := s.Inspect(ctx, orphan); ErrorCode(err) != "archive_not_found" {
		t.Errorf("payload-only inspect: %v", err)
	}
	client := rclone.Client{Remote: s.Config.Remote}
	if _, err := readRemoteManifest(ctx, client, oversized); ErrorCode(err) != "invalid_manifest" {
		t.Errorf("oversized remote manifest download: %v", err)
	}
	s.Config.Remote = "unknown-catalog-remote:archives"
	if _, err := s.List(ctx); ErrorCode(err) != "remote_unavailable" {
		t.Errorf("unknown remote should not be treated as empty: %v", err)
	}
	t.Run("manifest transport failure", func(t *testing.T) {
		wrapper := filepath.Join(t.TempDir(), "rclone")
		if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
if [ "$1" = cat ]; then
  printf 'private backend diagnostics\n' >&2
  exit 7
fi
exec "$CATALOG_TEST_RCLONE" "$@"
`), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CATALOG_TEST_RCLONE", binary)
		t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))
		s := Service{Config: Config{Remote: "catalog:" + root}}
		_, err := s.List(t.Context())
		if code := ErrorCode(err); code != "transfer_failed" && code != "remote_unavailable" {
			t.Fatalf("Cat failure must not be treated as a catalog warning: %v", err)
		}
		if strings.Contains(err.Error(), "private backend diagnostics") {
			t.Errorf("unexpected backend diagnostic: %v", err)
		}
	})
}

func TestCatalogRejectsAmbiguousIDs(t *testing.T) {
	for name, extras := range map[string][]rclone.Object{
		"duplicate ID directory": {{Path: catalogTestID, IsDir: true}},
		"file sharing ID path":   {{Path: catalogTestID}},
		"duplicate manifest":     {{Path: catalogTestID + "/manifest.json", Size: 500}},
		"duplicate payload":      {{Path: catalogTestID + "/snapshot.tar.zst", Size: 4}},
		"directory at manifest":  {{Path: catalogTestID + "/manifest.json", IsDir: true}},
		"directory at payload":   {{Path: catalogTestID + "/snapshot.tar.zst", IsDir: true}},
	} {
		t.Run(name, func(t *testing.T) {
			objects := append([]rclone.Object{
				{Path: catalogTestID, IsDir: true},
				{Path: catalogTestID + "/manifest.json", Size: 400},
				{Path: catalogTestID + "/snapshot.tar.zst", Size: 4},
			}, extras...)
			_, _, err := inspectListedArchive(t.Context(), rclone.Client{}, catalogTestID, indexArchiveObjects(objects)[catalogTestID])
			if ErrorCode(err) != "remote_conflict" {
				t.Fatalf("expected conflict before Cat, got %v", err)
			}
		})
	}
}
