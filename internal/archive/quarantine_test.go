package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/snapshot"
)

func TestQuarantineSourceGate(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		status string
	}{
		{"success", "deleted"},
		{"keep-source", "kept"},
		{"not-verified", "kept"},
		{"in-use", "kept"},
		{"quarantine-collision", "kept"},
		{"excluded-data-changed", "kept"},
		{"stale-path-replaced-before-rename", "kept"},
		{"modified-after-rename", "kept"},
		{"metadata-after-rename", "kept"},
		{"replaced-after-rename", "kept"},
		{"rollback-conflict", "quarantined"},
		{"cancel-after-rename", "kept"},
		{"before-first-unlink", "kept"},
		{"partial-unlink", "partial"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			work := filepath.Join(base, "work")
			source := filepath.Join(base, "project")
			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(source, "node_modules"), 0o700); err != nil {
				t.Fatal(err)
			}
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			assertData := func(name, want string) {
				t.Helper()
				data, err := os.ReadFile(name)
				if err != nil || string(data) != want {
					t.Fatalf("%s = %q, %v; ingin %q", name, data, err, want)
				}
			}
			assertMissing := func(name string) {
				t.Helper()
				if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s masih ada atau tidak bisa diperiksa: %v", name, err)
				}
			}
			write(filepath.Join(source, "a"), "arsip")
			write(filepath.Join(source, "b"), "tetap")
			excluded := filepath.Join("node_modules", "lokal")
			write(filepath.Join(source, excluded), "awal")
			if scenario.name == "replaced-after-rename" {
				fixed := time.Unix(1_700_000_000, 0)
				for _, path := range []string{filepath.Join(source, "a"), source} {
					if err := os.Chtimes(path, fixed, fixed); err != nil {
						t.Fatal(err)
					}
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tree, err := snapshot.Scan(ctx, source, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			// macOS can attach com.apple.provenance to fixture files on creation.
			tree.DeleteBlockers = nil
			id := "0123456789abcdef0123456789abcdef"
			quarantine := filepath.Join(base, quarantinePrefix+id, "source")
			switch scenario.name {
			case "excluded-data-changed":
				write(filepath.Join(source, excluded), "baru")
			case "quarantine-collision":
				write(filepath.Dir(quarantine), "bukan direktori aplikasi")
			}
			s := Service{Config: Config{WorkDir: work}}
			guard := func(ctx context.Context, path string, _ *snapshot.Tree) error {
				if path == source {
					if scenario.name == "keep-source" || scenario.name == "not-verified" {
						t.Fatal("guard tidak boleh dijalankan tanpa permintaan hapus dan arsip terverifikasi")
					}
					switch scenario.name {
					case "in-use":
						return errors.New("masih dibuka editor")
					case "stale-path-replaced-before-rename":
						if err := os.Rename(source, source+"-moved"); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(source, 0o700); err != nil {
							t.Fatal(err)
						}
						write(filepath.Join(source, "a"), "penghuni baru")
					}
					return nil
				}
				if path != quarantine {
					t.Fatalf("path karantina = %q, ingin %q", path, quarantine)
				}
				if err := pendingRecovery(work); err == nil || !strings.Contains(err.Error(), quarantine) {
					t.Fatalf("rename tidak didahului journal pemulihan: %v", err)
				}
				switch scenario.name {
				case "modified-after-rename":
					write(filepath.Join(path, excluded), "baru")
				case "replaced-after-rename":
					file := filepath.Join(path, "a")
					info, err := os.Stat(file)
					if err != nil {
						t.Fatal(err)
					}
					dirInfo, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					old := filepath.Join(filepath.Dir(path), "other-inode")
					write(old, "arsip")
					if err := os.Chtimes(old, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(old, file); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, dirInfo.ModTime(), dirInfo.ModTime()); err != nil {
						t.Fatal(err)
					}
					current, err := snapshot.Scan(ctx, path, nil, true)
					if err != nil {
						t.Fatal(err)
					}
					if current.FullDigest != tree.FullDigest {
						t.Fatal("fixture penggantian inode mengubah fingerprint konten")
					}
				case "rollback-conflict":
					write(source, "penghuni baru")
					return errors.New("inspeksi tidak aman")
				case "cancel-after-rename":
					cancel()
					return ctx.Err()
				}
				return nil
			}
			unlink := func(ctx context.Context, dir *os.File, name string, current *snapshot.Tree) error {
				if err := pendingRecovery(work); err == nil || !strings.Contains(err.Error(), "(deleting)") {
					t.Fatalf("unlink tidak didahului state deleting: %v", err)
				}
				switch scenario.name {
				case "before-first-unlink":
					return unix.EPERM
				case "partial-unlink":
					if err := os.Remove(filepath.Join(quarantine, "a")); err != nil {
						t.Fatal(err)
					}
					return &partialRemovalError{err: unix.EPERM}
				case "success":
					return unlinkTree(ctx, dir, name, current)
				default:
					t.Fatalf("unlink tidak boleh dicoba pada skenario %s", scenario.name)
					return nil
				}
			}
			if (os.Geteuid() == 0 || os.Getuid() == 0) && scenario.status == "deleted" {
				t.Skip("unlink produksi tidak mengizinkan root")
			}
			scan := func(ctx context.Context, path string, parent *os.File, name string, rules []string, full bool) (*snapshot.Tree, error) {
				current, err := snapshot.ScanAt(ctx, path, parent, name, rules, full)
				if err != nil {
					return nil, err
				}
				current.DeleteBlockers = nil
				if scenario.name == "metadata-after-rename" && path == quarantine {
					current.DeleteBlockers = []string{"source_metadata: ACL fixture tidak tersimpan"}
				}
				return current, nil
			}
			status := "ready"
			if scenario.name == "not-verified" {
				status = "unconfirmed"
			}
			p := PlanResult{Source: source, device: tree.Dev, inode: tree.Ino}
			o := ArchiveOptions{Confirmed: true, KeepSource: scenario.name == "keep-source"}
			if scenario.name == "stale-path-replaced-before-rename" {
				o.recheckStale = func(_ context.Context, path string) error {
					t.Fatalf("probe tidak boleh memeriksa direktori pengganti: %q", path)
					return nil
				}
			}
			r, err := s.quarantineSource(ctx, p, tree, ArchiveResult{ID: id, Source: source, ArchiveStatus: status, SourceStatus: "kept"}, o, quarantineChecks{scan: scan, guard: guard, unlink: unlink})
			if r.ArchiveStatus != status || r.ID != id || r.SourceStatus != scenario.status || (err != nil) != (scenario.status != "deleted" && !o.KeepSource) {
				t.Fatalf("karantina: %+v, %v", r, err)
			}
			if scenario.name == "cancel-after-rename" && !errors.Is(err, context.Canceled) {
				t.Fatalf("error pembatalan hilang: %v", err)
			}
			unlock, recovery := s.Config.lock()
			if recovery == nil {
				unlock()
			}
			switch scenario.status {
			case "kept":
				if scenario.name == "stale-path-replaced-before-rename" {
					if !errors.Is(err, snapshot.ErrSourceChanged) {
						t.Fatalf("penggantian direktori tidak terdeteksi: %v", err)
					}
					assertData(filepath.Join(source, "a"), "penghuni baru")
					assertData(filepath.Join(source+"-moved", "a"), "arsip")
				} else {
					assertData(filepath.Join(source, "a"), "arsip")
					assertData(filepath.Join(source, "b"), "tetap")
					if scenario.name == "excluded-data-changed" || scenario.name == "modified-after-rename" {
						assertData(filepath.Join(source, excluded), "baru")
					}
				}
			case "deleted":
				assertMissing(source)
			case "quarantined":
				assertData(source, "penghuni baru")
				assertData(filepath.Join(quarantine, "a"), "arsip")
			case "partial":
				assertMissing(source)
				assertMissing(filepath.Join(quarantine, "a"))
				assertData(filepath.Join(quarantine, "b"), "tetap")
			}
			if scenario.status == "kept" || scenario.status == "deleted" {
				if scenario.name == "quarantine-collision" {
					assertData(filepath.Dir(quarantine), "bukan direktori aplikasi")
				} else {
					assertMissing(filepath.Dir(quarantine))
				}
				if r.QuarantinePath != "" || recovery != nil {
					t.Fatalf("journal tersisa: path=%q err=%v", r.QuarantinePath, recovery)
				}
			} else if r.QuarantinePath != quarantine || recovery == nil || !strings.Contains(recovery.Error(), id) || !strings.Contains(recovery.Error(), quarantine) {
				t.Fatalf("informasi pemulihan hilang: path=%q err=%v", r.QuarantinePath, recovery)
			}
		})
	}
}
