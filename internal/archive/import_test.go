package archive

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const importFixtureID = "01024606cfdec8992c16d248865b9178"

func importFixture(t *testing.T) (root, item, manifest string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	item = filepath.Join(root, "items", "old-app")
	manifest = filepath.Join(root, "manifests", "old-app.json")
	for _, dir := range []string{item, filepath.Dir(manifest)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeImportFixture(t, manifest, `{"id":"old-app","source":"team/app","archived_at":"2025-10-02T10:04:05+07:00","size_kb":1,"stats":"legacy"}`, 0o600)
	return root, item, manifest
}

func writeImportFixture(t *testing.T, file, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(file, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func readImportFixture(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestImportLegacyLocal(t *testing.T) {
	s := &Service{Config: integrationConfig(t, false)}
	ctx := context.Background()
	root, item, legacyManifest := importFixture(t)
	file := filepath.Join(item, "run")
	writeImportFixture(t, file, "#!/bin/sh\nexit 0\n", 0o755)
	if err := os.Chmod(file, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "--template="},
		{"add", "run"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture"},
	} {
		cmd := exec.Command("git", append([]string{"-C", item, "-c", "core.hooksPath=/dev/null"}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture Git %v: %v: %s", args, err, output)
		}
	}
	originalManifest := readImportFixture(t, legacyManifest)
	originalHead := readImportFixture(t, filepath.Join(item, ".git", "HEAD"))
	originalIndex := readImportFixture(t, filepath.Join(item, ".git", "index"))
	originalFile := readImportFixture(t, file)
	assertImport := func(service *Service, status string) {
		t.Helper()
		got, err := service.ImportLegacy(ctx, root, "old-app")
		if err != nil || len(got.Items) != 1 || got.Items[0].ID != importFixtureID || got.Items[0].Status != status {
			t.Fatalf("impor %s: %+v, %v", status, got, err)
		}
	}
	assertImport(s, "imported")

	fresh := &Service{Config: s.Config}
	fresh.Config.WorkDir += "-fresh"
	catalog, err := fresh.List(ctx)
	if err != nil || len(catalog.Archives) != 1 {
		t.Fatalf("katalog dari workspace baru: %+v, %v", catalog, err)
	}
	archive := catalog.Archives[0]
	if archive.ID != importFixtureID || archive.Name != "app" || archive.SourceRel != "team/app" || archive.LegacyID != "old-app" || archive.ArchivedAt != "2025-10-02T03:04:05Z" || archive.LegacyArchivedAt != archive.ArchivedAt {
		t.Fatalf("pemetaan manifest: %+v", archive)
	}
	if _, err := fresh.Restore(ctx, archive.ID, "", nil); ErrorCode(err) != "restore_destination_unavailable" {
		t.Fatalf("restore default tanpa parent tidak ditolak: %v", err)
	}
	dest := filepath.Join(filepath.Dir(fresh.Config.WorkDir), "restored")
	if _, err := fresh.Restore(ctx, archive.ID, dest, nil); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", dest, "fsck", "--full")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("metadata Git hasil restore: %v: %s", err, output)
	}
	if info, err := os.Stat(filepath.Join(dest, "run")); err != nil || info.Mode().Perm() != 0o755 || !bytes.Equal(readImportFixture(t, filepath.Join(dest, "run")), originalFile) {
		t.Fatalf("file hasil restore: %v, %v", info, err)
	}
	assertImport(fresh, "already_imported")
	if got, err := fresh.List(ctx); err != nil || len(got.Archives) != 1 {
		t.Fatalf("duplikasi arsip: %+v, %v", got, err)
	}
	for name, want := range map[string][]byte{legacyManifest: originalManifest, filepath.Join(item, ".git", "HEAD"): originalHead, filepath.Join(item, ".git", "index"): originalIndex, file: originalFile} {
		if got := readImportFixture(t, name); !bytes.Equal(got, want) {
			t.Fatalf("sumber legacy berubah: %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Config.ProjectsRoot, "team")); !os.IsNotExist(err) {
		t.Fatalf("impor menyalin ke projects_root: %v", err)
	}
}

func TestImportLegacyBatch(t *testing.T) {
	ctx := context.Background()
	s := &Service{Config: integrationConfig(t, false)}
	root, _, _ := importFixture(t)
	writeImportFixture(t, filepath.Join(root, "manifests", "a-invalid.json"), `{"id":"a-invalid","source":"../outside","archived_at":"2025-10-02T03:04:05Z"}`, 0o600)
	if err := os.Mkdir(filepath.Join(root, "items", "a-invalid"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeImportFixture(t, filepath.Join(root, "manifests", "z-orphan.json"), `{"id":"z-orphan","source":"orphan","archived_at":"2025-10-02T03:04:05Z"}`, 0o600)
	got, err := s.ImportLegacy(ctx, root, "missing")
	if ErrorCode(err) != "legacy_not_found" || len(got.Items) != 0 {
		t.Fatalf("ID yang tidak ada: %+v, %v", got, err)
	}
	if got, err := s.List(ctx); err != nil || len(got.Archives) != 0 {
		t.Fatalf("filter gagal memicu impor: %+v, %v", got, err)
	}
	got, err = s.ImportLegacy(ctx, root, "")
	if err == nil || len(got.Items) != 3 {
		t.Fatalf("batch sebagian gagal: %+v, %v", got, err)
	}
	want := []ImportItem{
		{LegacyID: "a-invalid", Status: "invalid_legacy"},
		{LegacyID: "old-app", Status: "imported", ID: importFixtureID},
		{LegacyID: "z-orphan", Status: "invalid_legacy"},
	}
	for i, expected := range want {
		actual := got.Items[i]
		if actual.LegacyID != expected.LegacyID || actual.ID != expected.ID || actual.Status != expected.Status || (expected.Status == "invalid_legacy" && actual.Reason == "") {
			t.Fatalf("item %d: %+v, harap %+v", i, actual, expected)
		}
	}
}

func TestImportLegacyRetry(t *testing.T) {
	for _, scenario := range []string{"resume", "orphan_repack", "payload_conflict", "source_mode_conflict", "completed", "corrupt_completed", "mapping_conflict"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			s := &Service{Config: integrationConfig(t, false)}
			root, item, _ := importFixture(t)
			file := filepath.Join(item, "run")
			writeImportFixture(t, file, "fixture snapshot", 0o600)
			binary, err := exec.LookPath("rclone")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LEGACY_TEST_RCLONE", binary)
			fail := "copyto"
			if scenario == "completed" || scenario == "corrupt_completed" || scenario == "mapping_conflict" {
				fail = "cat"
			}
			t.Setenv("LEGACY_TEST_FAIL", fail)
			bin := t.TempDir()
			writeImportFixture(t, filepath.Join(bin, "rclone"), `#!/bin/sh
if [ "$1" = "$LEGACY_TEST_FAIL" ]; then
	for arg do
		case "$arg" in poc:*/manifest.json) exit 1;; esac
	done
fi
exec "$LEGACY_TEST_RCLONE" "$@"
`, 0o700)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			first, err := s.ImportLegacy(ctx, root, "old-app")
			if err == nil || len(first.Items) != 1 || first.Items[0].Status != "failed" || first.Items[0].ID != importFixtureID || first.Items[0].RetryPath == "" || !strings.Contains(first.Items[0].Reason, "import-legacy") {
				t.Fatalf("kegagalan tidak dapat dilanjutkan: %+v, %v", first, err)
			}
			t.Setenv("LEGACY_TEST_FAIL", "")
			archive := filepath.Join(strings.TrimPrefix(s.Config.Remote, "poc:"), importFixtureID)
			payload := filepath.Join(archive, "snapshot.tar.zst")
			manifestPath := filepath.Join(archive, "manifest.json")
			before := readImportFixture(t, payload)
			switch scenario {
			case "orphan_repack":
				s.Config.WorkDir += "-fresh"
			case "payload_conflict", "corrupt_completed":
				before[0] ^= 1
				writeImportFixture(t, payload, string(before), 0o600)
			case "source_mode_conflict":
				if err := os.Chmod(file, 0o700); err != nil {
					t.Fatal(err)
				}
			case "mapping_conflict":
				manifest := readImportFixture(t, manifestPath)
				changed := bytes.ReplaceAll(manifest, []byte(`"team/app"`), []byte(`"other/app"`))
				writeImportFixture(t, manifestPath, string(changed), 0o600)
			}
			got, err := s.ImportLegacy(ctx, root, "old-app")
			if len(got.Items) != 1 || got.Items[0].ID != importFixtureID {
				t.Fatalf("retry berganti ID: %+v, %v", got, err)
			}
			switch scenario {
			case "resume", "orphan_repack", "completed":
				want := "imported"
				if scenario == "completed" {
					want = "already_imported"
				}
				if err != nil || got.Items[0].Status != want {
					t.Fatalf("retry %s: %+v, %v", want, got, err)
				}
				run := filepath.Join(s.Config.WorkDir, filepath.Base(first.Items[0].RetryPath))
				if _, err := os.Stat(run); !os.IsNotExist(err) {
					t.Fatalf("run retry tidak dibersihkan: %v", err)
				}
			default:
				if err == nil || got.Items[0].Status != "failed" || got.Items[0].Reason == "" {
					t.Fatalf("retry konflik disetujui: %+v, %v", got, err)
				}
				if scenario == "payload_conflict" || scenario == "source_mode_conflict" {
					if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
						t.Fatalf("manifest diterbitkan untuk payload konflik: %v", err)
					}
				}
			}
			if got := readImportFixture(t, payload); !bytes.Equal(before, got) {
				t.Fatal("retry menimpa objek remote")
			}
		})
	}
}

func TestImportLegacyEmptyRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Config: fixtureConfig(t)}
	got, err := s.ImportLegacy(context.Background(), root, "")
	if err != nil || got.Items == nil || len(got.Items) != 0 {
		t.Fatalf("root kosong: %+v, %v", got, err)
	}
	if _, err := os.Stat(s.Config.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("impor kosong menulis ke workspace: %v", err)
	}
}

func TestImportLegacyRejectsWorkspaceUnderRoot(t *testing.T) {
	root, _, _ := importFixture(t)
	s := &Service{Config: fixtureConfig(t)}
	s.Config.WorkDir = filepath.Join(root, "work")
	if got, err := s.ImportLegacy(context.Background(), root, "old-app"); err == nil {
		t.Fatalf("impor dengan workspace di bawah root: %+v", got)
	}
	if _, err := os.Stat(s.Config.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("impor menulis workspace ke arsip legacy: %v", err)
	}
}
