package archive

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"project-archive/internal/snapshot"
)

func TestArchiveFailureRecovery(t *testing.T) {
	binary, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone tidak terpasang")
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		tamper       bool
		readbackLost bool
		legacyMode   bool
	}{
		{name: "resume pada ID yang sama"},
		{name: "payload berbeda dengan ukuran sama tidak ditimpa", tamper: true},
		{name: "manifest yang sudah diterbitkan dikonfirmasi saat resume", readbackLost: true},
		{name: "perubahan mode legacy tidak memakai ulang snapshot lama", legacyMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			project := filepath.Join(root, "projects", "app")
			if err := os.MkdirAll(project, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFixture := func(name, text string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(name, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(project, "readme.txt")
			writeFixture(file, "fixture", 0o600)
			config := filepath.Join(root, "rclone.conf")
			writeFixture(config, "[poc]\ntype = local\n", 0o600)
			t.Setenv("RCLONE_CONFIG", config)
			t.Setenv("ARCHIVE_TEST_RCLONE", binary)
			failCommand := "copyto"
			if tc.readbackLost {
				failCommand = "cat"
			}
			t.Setenv("ARCHIVE_TEST_FAIL_MANIFEST", failCommand)
			writeFixture(filepath.Join(root, "rclone"), `#!/bin/sh
for arg do
	if [ -n "$ARCHIVE_TEST_FAIL_MANIFEST" ] && [ "$arg" = "$ARCHIVE_TEST_FAIL_MANIFEST" ]; then
		for key do
			case "$key" in
				poc:*/manifest.json) exit 1;;
			esac
		done
	fi
done
exec "$ARCHIVE_TEST_RCLONE" "$@"
`, 0o700)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			remote := filepath.Join(root, "remote")
			svc := &Service{Config: Config{ProjectsRoot: filepath.Dir(project), WorkDir: filepath.Join(root, "work"), Remote: "poc:" + remote}}
			unlock, err := svc.Config.lock()
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			tree, err := snapshot.Scan(ctx, project, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			p := PlanResult{Source: project, SourceRel: "app", Remote: svc.Config.Remote, EstimatedPackBytes: &tree.PackBytes, device: tree.Dev, inode: tree.Ino}
			m := Manifest{ID: "49832cc9c2e920f6c961d43f462c1a94", ArchivedAt: "2026-01-02T03:04:05Z"}
			retry := "--resume " + m.ID + " --keep-source"
			if tc.legacyMode {
				m.LegacyID, m.LegacyArchivedAt = "old-item", m.ArchivedAt
				retry = "--id 'old-item'"
			}
			first, err := svc.publish(ctx, p, tree, ArchiveOptions{KeepSource: true}, m)
			if err == nil || first.ArchiveStatus != "unconfirmed" || first.SourceStatus != "kept" || first.RetryPath == "" || first.ArchiveBytes == nil || !strings.Contains(err.Error(), retry) {
				t.Fatalf("gagal merekam publikasi: %+v, %v", first, err)
			}
			payload := filepath.Join(remote, m.ID, "snapshot.tar.zst")
			before, err := os.ReadFile(payload)
			if err != nil || int64(len(before)) != *first.ArchiveBytes {
				t.Fatalf("payload belum terunggah: %v", err)
			}
			manifest := filepath.Join(remote, m.ID, "manifest.json")
			oldManifest, err := os.ReadFile(manifest)
			if tc.readbackLost && err != nil || !tc.readbackLost && !os.IsNotExist(err) {
				t.Fatalf("keberadaan manifest sebelum resume: %v", err)
			}
			t.Setenv("ARCHIVE_TEST_FAIL_MANIFEST", "")
			if _, err := svc.publish(ctx, p, nil, ArchiveOptions{ResumeID: m.ID, Confirmed: true}, m); ErrorCode(err) != "resume_requires_keep_source" {
				t.Fatalf("resume destruktif: %v", err)
			}
			if tc.tamper {
				before[0] ^= 1
				if err := os.WriteFile(payload, before, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var resumed ArchiveResult
			if tc.legacyMode {
				if err := os.Chmod(file, 0o700); err != nil {
					t.Fatal(err)
				}
				tree, err = snapshot.Scan(ctx, project, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				resumed, err = svc.publish(ctx, p, tree, ArchiveOptions{KeepSource: true}, m)
			} else {
				resumed, err = svc.publish(ctx, p, nil, ArchiveOptions{ResumeID: m.ID, KeepSource: true}, m)
			}
			if tc.tamper || tc.legacyMode {
				if ErrorCode(err) != "remote_conflict" || resumed.RetryPath != first.RetryPath {
					t.Fatalf("konflik payload: %+v, %v", resumed, err)
				}
				if _, err := os.Stat(manifest); !os.IsNotExist(err) {
					t.Fatalf("manifest diterbitkan untuk payload konflik: %v", err)
				}
			} else {
				if err != nil || resumed.ID != first.ID || resumed.ArchiveStatus != "ready" || resumed.SourceStatus != "kept" || resumed.RetryPath != "" {
					t.Fatalf("resume tidak menerbitkan arsip: %+v, %v", resumed, err)
				}
				if _, err := os.Stat(first.RetryPath); !os.IsNotExist(err) {
					t.Fatalf("workspace tidak dibersihkan: %v", err)
				}
				if tc.readbackLost {
					if got, err := os.ReadFile(manifest); err != nil || string(got) != string(oldManifest) {
						t.Fatalf("manifest lama tidak dipertahankan: %v", err)
					}
				}
			}
			if got, err := os.ReadFile(payload); err != nil || string(got) != string(before) {
				t.Fatalf("payload lama ditimpa: %v", err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != "fixture" {
				t.Fatalf("sumber berubah: %q, %v", got, err)
			}
		})
	}
}
