package archive

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLegacyReaderIDs(t *testing.T) {
	root := legacyReaderFixture(t)
	items, manifests := filepath.Join(root, "items"), filepath.Join(root, "manifests")
	for _, name := range []string{"b", "c", "bad name"} {
		legacyReaderMkdir(t, filepath.Join(items, name))
	}
	legacyReaderWrite(t, filepath.Join(items, "not-dir"), "")
	legacyReaderWrite(t, filepath.Join(manifests, "a.json"), "{}")
	legacyReaderWrite(t, filepath.Join(manifests, "not-dir.json"), `{"id":"not-dir","source":"project","archived_at":"2021-07-24T14:16:31Z"}`)
	legacyReaderWrite(t, filepath.Join(manifests, "c.json"), `{"id":"c","source":"group/proyek-ö","archived_at":"2021-07-24T14:16:31.25+07:00","size_kb":33,"stats":{"files":4}}`)
	legacyReaderWrite(t, filepath.Join(manifests, "ignored.txt"), "")

	r, err := openLegacy(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	got, err := r.ids("")
	if want := []string{"a", "b", "c", "not-dir"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("ids() = %v, %v; ingin %v", got, err, want)
	}
	got, err = r.ids("a")
	if err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("ids(a) = %v, %v", got, err)
	}
	if got, err := r.ids("C"); ErrorCode(err) != "legacy_not_found" || len(got) != 0 {
		t.Fatalf("ids(C) = %v, %v; ingin legacy_not_found", got, err)
	}
	for _, id := range []string{"a", "b", "not-dir"} {
		if _, _, err := r.item(id); ErrorCode(err) != "invalid_legacy" {
			t.Fatalf("item(%s): ingin invalid_legacy, mendapat %v", id, err)
		}
	}
	source, archivedAt, err := r.item("c")
	if err != nil || source != "group/proyek-ö" || archivedAt != "2021-07-24T07:16:31.25Z" {
		t.Fatalf("item(c) = %q, %q, %v", source, archivedAt, err)
	}
}

func TestLegacyReaderRoot(t *testing.T) {
	root := legacyReaderTemp(t)
	r, err := openLegacy(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if ids, err := r.ids(""); err != nil || len(ids) != 0 {
		t.Fatalf("root kosong: ids() = %v, %v", ids, err)
	}
	if _, err := r.ids("absent"); ErrorCode(err) != "legacy_not_found" {
		t.Fatalf("root kosong: ingin legacy_not_found, mendapat %v", err)
	}
	aliasParent := legacyReaderTemp(t)
	alias := filepath.Join(aliasParent, "alias")
	legacyReaderSymlink(t, root, alias)
	legacyReaderMkdir(t, filepath.Join(root, "items"))
	for _, path := range []string{alias + "/", alias + "/..", root, filepath.Join(root, "absent")} {
		if reader, err := openLegacy(path); err == nil {
			reader.close()
			t.Fatalf("openLegacy(%s) semestinya gagal", path)
		}
	}
	legacyReaderSymlink(t, legacyReaderTemp(t), filepath.Join(root, "manifests"))
	if reader, err := openLegacy(root); err == nil {
		reader.close()
		t.Fatal("manifests symlink diterima")
	}
}

func TestLegacyReaderRejectsInvalidPairs(t *testing.T) {
	const valid = `{"id":"a","source":"group/project","archived_at":"2021-07-24T14:16:31Z"}`
	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{"mismatched id", strings.Replace(valid, `"a"`, `"b"`, 1)},
		{"duplicate id", `{"id":"b",` + valid[1:]},
		{"traversal source", strings.Replace(valid, "group/project", "group/../project", 1)},
		{"absolute source", strings.Replace(valid, "group/project", "/group/project", 1)},
		{"invalid UTF-8", strings.Replace(valid, "project", "pro\xffject", 1)},
		{"invalid date", strings.Replace(valid, "2021-07-24", "2021-02-29", 1)},
		{"invalid timezone", strings.Replace(valid, "31Z", "31+24:00", 1)},
		{"second document", valid + " {}"},
		{"too large", valid + strings.Repeat(" ", 1<<20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := legacyReaderFixture(t)
			legacyReaderMkdir(t, filepath.Join(root, "items", "a"))
			legacyReaderWrite(t, filepath.Join(root, "manifests", "a.json"), tc.manifest)
			r, err := openLegacy(root)
			if err != nil {
				t.Fatal(err)
			}
			defer r.close()
			if _, _, err := r.item("a"); ErrorCode(err) != "invalid_legacy" {
				t.Fatalf("ingin invalid_legacy, mendapat %v", err)
			}
		})
	}
	for _, part := range []string{"item symlink", "manifest symlink", "manifest directory", "manifest FIFO"} {
		t.Run(part, func(t *testing.T) {
			root := legacyReaderFixture(t)
			item, manifest := filepath.Join(root, "items", "a"), filepath.Join(root, "manifests", "a.json")
			if part == "item symlink" {
				legacyReaderSymlink(t, legacyReaderTemp(t), item)
				legacyReaderWrite(t, manifest, valid)
			} else {
				legacyReaderMkdir(t, item)
				switch part {
				case "manifest symlink":
					target := filepath.Join(legacyReaderTemp(t), "real.json")
					legacyReaderWrite(t, target, valid)
					legacyReaderSymlink(t, target, manifest)
				case "manifest directory":
					legacyReaderMkdir(t, manifest)
				case "manifest FIFO":
					if err := unix.Mkfifo(manifest, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			r, err := openLegacy(root)
			if err != nil {
				t.Fatal(err)
			}
			defer r.close()
			ids, err := r.ids("a")
			if err != nil || !slices.Equal(ids, []string{"a"}) {
				t.Fatalf("ids(a) = %v, %v; item invalid harus tetap ditemukan", ids, err)
			}
			if _, _, err := r.item("a"); ErrorCode(err) != "invalid_legacy" {
				t.Fatalf("ingin invalid_legacy, mendapat %v", err)
			}
		})
	}
}

func TestLegacyReaderRequiresExactPairNames(t *testing.T) {
	root := legacyReaderFixture(t)
	legacyReaderMkdir(t, filepath.Join(root, "items", "lowercase"))
	legacyReaderWrite(t, filepath.Join(root, "manifests", "LOWERCASE.json"), `{"id":"LOWERCASE","source":"project","archived_at":"2021-07-24T14:16:31Z"}`)
	r, err := openLegacy(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	for _, id := range []string{"lowercase", "LOWERCASE"} {
		if _, _, err := r.item(id); ErrorCode(err) != "invalid_legacy" {
			t.Fatalf("item(%s): ingin invalid_legacy, mendapat %v", id, err)
		}
	}
}

func TestLegacyReaderUsesOpenedDirectories(t *testing.T) {
	root := filepath.Join(legacyReaderTemp(t), "archive")
	legacyReaderMkdir(t, root)
	legacyReaderMkdir(t, filepath.Join(root, "items"))
	legacyReaderMkdir(t, filepath.Join(root, "items", "a"))
	legacyReaderMkdir(t, filepath.Join(root, "manifests"))
	manifest := filepath.Join(root, "manifests", "a.json")
	legacyReaderWrite(t, manifest, `{"id":"a","source":"original","archived_at":"2021-07-24T14:16:31Z"}`)

	r, err := openLegacy(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if err := os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	legacyReaderMkdir(t, root)
	legacyReaderMkdir(t, filepath.Join(root, "items"))
	legacyReaderMkdir(t, filepath.Join(root, "items", "a"))
	legacyReaderMkdir(t, filepath.Join(root, "manifests"))
	legacyReaderWrite(t, manifest, `{"id":"a","source":"replacement","archived_at":"2021-07-24T14:16:31Z"}`)

	if source, _, err := r.item("a"); err != nil || source != "original" {
		t.Fatalf("item(a) = %q, %v; ingin data dari direktori yang semula dibuka", source, err)
	}
}

func legacyReaderFixture(t *testing.T) string {
	t.Helper()
	root := legacyReaderTemp(t)
	legacyReaderMkdir(t, filepath.Join(root, "items"))
	legacyReaderMkdir(t, filepath.Join(root, "manifests"))
	return root
}

func legacyReaderTemp(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func legacyReaderMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
}

func legacyReaderWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func legacyReaderSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
