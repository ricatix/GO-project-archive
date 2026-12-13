package archive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"project-archive/internal/snapshot"
)

const staleGateContents = "snapshot fixture\n"

func staleGateSource(t *testing.T, c Config) string {
	t.Helper()
	source := filepath.Join(c.ProjectsRoot, "old")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "README"), []byte(staleGateContents), 0o600); err != nil {
		t.Fatal(err)
	}
	return source
}

func TestStaleArchiveGateBeforePacking(t *testing.T) {
	c := fixtureConfig(t)
	source := staleGateSource(t, c)
	s := Service{Config: c}
	p, err := s.Plan(t.Context(), source)
	if err != nil || len(p.Blockers) != 0 {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(source, "untracked"), []byte("do not delete"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := failed("stale_candidate_changed", "sumber berubah")
	r, err := s.Archive(t.Context(), p, ArchiveOptions{
		Confirmed: true,
		recheckStale: func(_ context.Context, path string) error {
			if _, err := os.Stat(filepath.Join(path, "untracked")); err != nil {
				return err
			}
			return changed
		},
		OnProgress: func(p Progress) { t.Fatalf("operasi tidak boleh dimulai: %v", p) },
	})
	if !errors.Is(err, changed) || r.ArchiveStatus != "not_ready" || r.SourceStatus != "kept" || r.ID != "" {
		t.Fatalf("perubahan sebelum packing: %+v, %v", r, err)
	}
}

func TestStaleArchiveGateVerificationFailure(t *testing.T) {
	c := integrationConfig(t, false)
	source := staleGateSource(t, c)
	s := Service{Config: c}
	p, err := s.Plan(t.Context(), source)
	if err != nil || len(p.Blockers) != 0 {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	r, err := s.Archive(t.Context(), p, ArchiveOptions{
		Confirmed: true,
		recheckStale: func(_ context.Context, path string) error {
			if path != source {
				t.Fatalf("verifikasi gagal tetapi karantina diperiksa: %s", path)
			}
			return nil
		},
		OnProgress: func(progress Progress) {
			switch {
			case progress.Stage == "verify" && progress.DoneBytes == 0:
				files, err := filepath.Glob(filepath.Join(strings.TrimPrefix(c.Remote, "poc:"), "*", payloadName))
				if err != nil || len(files) != 1 {
					t.Fatalf("payload fixture: %v, %v", files, err)
				}
				f, err := os.OpenFile(files[0], os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteAt([]byte{0}, 0)
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
			case progress.Stage == "delete_source":
				t.Fatal("verifikasi gagal tetapi penghapusan dimulai")
			}
		},
	})
	if ErrorCode(err) != "verification_failed" || r.ArchiveStatus != "not_ready" || r.SourceStatus != "kept" || r.RetryPath == "" {
		t.Fatalf("payload rusak: %+v, %v", r, err)
	}
	if b, err := os.ReadFile(filepath.Join(source, "README")); err != nil || string(b) != staleGateContents {
		t.Fatalf("sumber berubah: %q, %v", b, err)
	}
}

func TestStaleArchiveGateAfterPublish(t *testing.T) {
	for _, scenario := range []string{"before-rename", "before-unlink", "success"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "success" && (os.Geteuid() == 0 || os.Getuid() == 0) {
				t.Skip("unlink produksi tidak mengizinkan root")
			}
			c := integrationConfig(t, false)
			source := staleGateSource(t, c)
			git := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
				cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			if err := os.Symlink(filepath.Join(source, "README"), filepath.Join(source, "link")); err != nil {
				t.Fatal(err)
			}
			git(source, "init", "--template=")
			git(source, "add", "README", "link")
			git(source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "snapshot")
			head := git(source, "rev-parse", "HEAD")
			s := Service{Config: c}
			ctx := t.Context()
			plan, err := s.Plan(ctx, source)
			if err != nil || len(plan.Blockers) != 0 {
				t.Fatalf("plan: %+v, %v", plan, err)
			}
			makeDirty := func(path string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(path, "untracked"), []byte("do not delete"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			scan := func(ctx context.Context, path string, parent *os.File, name string, rules []string, full bool) (*snapshot.Tree, error) {
				var tree *snapshot.Tree
				var err error
				if path == source {
					tree, err = snapshot.ScanAt(ctx, path, parent, name, rules, full)
				} else {
					tree, err = snapshot.ScanMoved(ctx, path, parent, name, source, rules, nil)
				}
				if err == nil {
					// Test the transaction independently of macOS fixture metadata.
					tree.DeleteBlockers = nil
					if scenario == "before-unlink" && path != source {
						makeDirty(path)
					}
				}
				return tree, err
			}
			tree, err := snapshot.Scan(ctx, source, c.Exclusions, true)
			if err != nil {
				t.Fatal(err)
			}
			tree.DeleteBlockers = nil
			id := randomID()
			changed := failed("stale_candidate_changed", "sumber berubah")
			var verified int64
			opts := ArchiveOptions{
				Confirmed: true,
				OnProgress: func(p Progress) {
					if p.Stage == "verify" {
						verified = p.DoneBytes
					}
				},
				recheckStale: func(_ context.Context, path string) error {
					if git(path, "--no-optional-locks", "status", "--porcelain") != "" {
						return changed
					}
					return nil
				},
			}
			r, err := s.publish(ctx, plan, tree, opts, Manifest{ID: id, ArchivedAt: "2020-01-01T00:00:00Z"})
			if err != nil || r.ArchiveStatus != "ready" || r.ArchiveBytes == nil || verified != *r.ArchiveBytes || verified == 0 {
				t.Fatalf("publikasi terverifikasi: %+v, %v; byte terverifikasi %d", r, err, verified)
			}
			checks := quarantineChecks{
				scan: scan,
				guard: func(_ context.Context, path string, _ *snapshot.Tree) error {
					if scenario == "before-rename" && path == source {
						makeDirty(path)
					}
					return nil
				},
				unlink: func(ctx context.Context, parent *os.File, name string, current *snapshot.Tree) error {
					if scenario != "success" {
						t.Fatal("kandidat berubah tetapi unlink dipanggil")
					}
					return unlinkTree(ctx, parent, name, current)
				},
			}
			r, err = s.quarantineSource(ctx, plan, tree, r, opts, checks)
			if r.ArchiveStatus != "ready" || r.ID != id || r.QuarantinePath != "" {
				t.Fatalf("status arsip: %+v, %v", r, err)
			}
			if scenario == "success" {
				if err != nil || r.SourceStatus != "deleted" {
					t.Fatalf("penghapusan: %+v, %v", r, err)
				}
				if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("sumber belum dihapus: %v", err)
				}
			} else {
				if !errors.Is(err, changed) || ErrorCode(err) != "source_kept" || r.SourceStatus != "kept" {
					t.Fatalf("sumber seharusnya dipertahankan: %+v, %v", r, err)
				}
				if b, err := os.ReadFile(filepath.Join(source, "untracked")); err != nil || string(b) != "do not delete" {
					t.Fatalf("perubahan lokal hilang: %q, %v", b, err)
				}
			}
			if err := pendingRecovery(c.WorkDir); err != nil {
				t.Fatal(err)
			}
			restored := filepath.Join(c.ProjectsRoot, "restored")
			if _, err := s.Restore(ctx, id, restored, nil); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(restored, "README")); err != nil || string(b) != staleGateContents {
				t.Fatalf("konten restore: %q, %v", b, err)
			}
			if target, err := os.Readlink(filepath.Join(restored, "link")); err != nil || target != "README" {
				t.Fatalf("restore link = %q: %v", target, err)
			}
			if got := git(restored, "rev-parse", "HEAD"); got != head {
				t.Fatalf("HEAD hasil restore %s, ingin %s", got, head)
			}
		})
	}
}
