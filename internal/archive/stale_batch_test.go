package archive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/snapshot"
)

func TestStaleBatch(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-100 * 24 * time.Hour)

	t.Run("requires-confirmation-and-remote", func(t *testing.T) {
		c := fixtureConfig(t)
		staleRepo(t, c.ProjectsRoot, "old", old, true)
		s := Service{Config: c}
		if batch, err := s.ArchiveStale(t.Context(), false, nil); ErrorCode(err) != "confirmation_required" || len(batch.Items) != 0 {
			t.Fatalf("batch tanpa konfirmasi = %+v, %v", batch, err)
		}
		s.Config.Remote = ""
		if batch, err := s.ArchiveStale(t.Context(), true, nil); ErrorCode(err) != "config" || len(batch.Items) != 0 {
			t.Fatalf("batch tanpa konfigurasi remote = %+v, %v", batch, err)
		}
		staleMissing(t, c.WorkDir)
	})

	t.Run("no-candidates", func(t *testing.T) {
		c := fixtureConfig(t)
		staleRepo(t, c.ProjectsRoot, "recent", now, true)
		s := Service{Config: c}
		if batch, err := s.ArchiveStale(t.Context(), true, nil); err != nil || batch.Items == nil || len(batch.Items) != 0 || len(batch.Scan.Items) != 1 || batch.Scan.Items[0].Status != "recent_commit" {
			t.Fatalf("batch tanpa kandidat = %+v, %v", batch, err)
		}
		staleMissing(t, c.WorkDir)
	})

	t.Run("changed-before-packing", func(t *testing.T) {
		s := staleBatchService(t)
		root := s.Config.ProjectsRoot
		a := staleRepo(t, root, "a", old, true)
		z := staleRepo(t, root, "z", old, true)
		batch, err := s.archiveStale(t.Context(), true, now, func(progress Progress) {
			t.Fatalf("kandidat berubah tidak boleh mencapai %s", progress.Stage)
		}, func(ctx context.Context, p PlanResult, o ArchiveOptions) (ArchiveResult, error) {
			if p.Source == a {
				staleWrite(t, filepath.Join(a, "untracked"), "modified before packing\n")
			} else if p.Source == z {
				staleGit(t, z, time.Time{}, "remote", "remove", "origin")
			}
			return s.Archive(ctx, p, o)
		})
		if ErrorCode(err) != "stale_archive_failed" || len(batch.Items) != 2 {
			t.Fatalf("batch = %+v, %v", batch, err)
		}
		for i, rel := range []string{"a", "z"} {
			item := batch.Items[i]
			if item.SourceRel != rel || item.State != "skipped_changed" || item.ErrorCode != "stale_candidate_changed" || item.Archive == nil || item.Archive.ArchiveStatus != "not_ready" || item.Archive.ID != "" {
				t.Fatalf("item = %+v (%+v)", item, item.Archive)
			}
		}
		staleMissing(t, staleRemotePath(s.Config))
	})

	t.Run("verified-source-kept-and-restore", func(t *testing.T) {
		s := staleBatchService(t)
		root := s.Config.ProjectsRoot
		p := staleRepo(t, root, "old", old, true)
		head := staleGit(t, p, time.Time{}, "rev-parse", "HEAD")
		changed := false
		batch, err := s.ArchiveStale(t.Context(), true, func(v Progress) {
			if v.Stage == "manifest" && !changed {
				changed = true
				staleWrite(t, filepath.Join(p, "after-payload"), "keep local changes\n")
			}
		})
		if ErrorCode(err) != "stale_archive_failed" || len(batch.Items) != 1 || !changed {
			t.Fatalf("batch = %+v, %v", batch, err)
		}
		item := batch.Items[0]
		if a := item.Archive; item.State != "failed" || item.ErrorCode != "source_kept" || a == nil || a.ID == "" || a.SourceStatus != "kept" || a.ArchiveStatus != "ready" {
			t.Fatalf("item = %+v (%+v)", item, item.Archive)
		}
		staleAssertText(t, filepath.Join(p, "after-payload"), "keep local changes\n")
		staleAssertRestore(t, s, item.Archive.ID, head)
	})

	t.Run("cancel-stops-the-batch", func(t *testing.T) {
		s := staleBatchService(t)
		root := s.Config.ProjectsRoot
		a := staleRepo(t, root, "a", old, true)
		z := staleRepo(t, root, "z", old, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		batch, err := s.ArchiveStale(ctx, true, func(v Progress) {
			if v.Stage == "packing" {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) || len(batch.Scan.Items) != 2 || len(batch.Items) != 1 || batch.Items[0].SourceRel != "a" || batch.Items[0].State != "failed" {
			t.Fatalf("batch saat dibatalkan = %+v, %v", batch, err)
		}
		for _, source := range []string{a, z} {
			staleAssertText(t, filepath.Join(source, "fixture"), "fixture\n")
		}
		staleMissing(t, staleRemotePath(s.Config))
	})

	t.Run("partial-stops-and-keeps-recovery-info", func(t *testing.T) {
		s := staleBatchService(t)
		root := s.Config.ProjectsRoot
		a := staleRepo(t, root, "a", old, true)
		z := staleRepo(t, root, "z", old, true)
		head := staleGit(t, a, time.Time{}, "rev-parse", "HEAD")
		batch, err := s.archiveStale(t.Context(), true, now, nil, func(ctx context.Context, p PlanResult, o ArchiveOptions) (ArchiveResult, error) {
			if p.Source != a {
				t.Fatalf("batch berlanjut setelah partial: %s", p.SourceRel)
			}
			return staleFixtureQuarantine(t, s, ctx, p, o, true)
		})
		if ErrorCode(err) != "stale_archive_failed" || len(batch.Items) != 1 || len(batch.Scan.Items) != 2 {
			t.Fatalf("batch = %+v, %v", batch, err)
		}
		item := batch.Items[0]
		if r := item.Archive; item.SourceRel != "a" || item.State != "failed" || item.ErrorCode != "source_partial" || r == nil || r.ArchiveStatus != "ready" || r.SourceStatus != "partial" || r.ID == "" || r.QuarantinePath == "" {
			t.Fatalf("item = %+v (%+v)", item, item.Archive)
		}
		staleMissing(t, a)
		staleMissing(t, filepath.Join(item.Archive.QuarantinePath, "fixture"))
		staleAssertText(t, filepath.Join(z, "fixture"), "fixture\n")
		staleAssertRestore(t, s, item.Archive.ID, head)
	})

	t.Run("native-source-gate", func(t *testing.T) {
		s := staleBatchService(t)
		p := staleRepo(t, s.Config.ProjectsRoot, "old", old, true)
		head := staleGit(t, p, time.Time{}, "rev-parse", "HEAD")
		tree, err := snapshot.Scan(t.Context(), p, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := s.ArchiveStale(t.Context(), true, nil)
		if len(batch.Items) != 1 || batch.Items[0].Archive == nil || batch.Items[0].Archive.ArchiveStatus != "ready" {
			t.Fatalf("batch native = %+v, %v", batch, err)
		}
		item := batch.Items[0]
		if os.Geteuid() == 0 || len(tree.DeleteBlockers) != 0 || strings.Contains(item.Detail, "lsof tidak dapat memastikan akses") {
			if ErrorCode(err) != "stale_archive_failed" || item.State != "failed" || item.Archive.SourceStatus != "kept" {
				t.Fatalf("batch native harus fail closed: %+v, %v", item, err)
			}
			staleAssertText(t, filepath.Join(p, "fixture"), "fixture\n")
			t.Logf("guard native mempertahankan sumber: %s", item.Detail)
		} else {
			if err != nil || item.State != "archived" || item.Archive.SourceStatus != "deleted" {
				t.Fatalf("batch native = %+v, %v", item, err)
			}
			staleMissing(t, p)
		}
		staleAssertRestore(t, s, item.Archive.ID, head)
	})

	t.Run("success-and-restore-with-gate-seam", func(t *testing.T) {
		s := staleBatchService(t)
		p := staleRepo(t, s.Config.ProjectsRoot, "old", old, true)
		head := staleGit(t, p, time.Time{}, "rev-parse", "HEAD")
		batch, err := s.archiveStale(t.Context(), true, now, nil, func(ctx context.Context, p PlanResult, o ArchiveOptions) (ArchiveResult, error) {
			return staleFixtureQuarantine(t, s, ctx, p, o, false)
		})
		if err != nil || len(batch.Items) != 1 || batch.Items[0].State != "archived" || batch.Items[0].Archive == nil || batch.Items[0].Archive.SourceStatus != "deleted" {
			t.Fatalf("batch = %+v, %v", batch, err)
		}
		staleMissing(t, p)
		staleAssertRestore(t, s, batch.Items[0].Archive.ID, head)
	})
}

func staleBatchService(t *testing.T) *Service {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Fatal("fixture batch memerlukan rclone:", err)
	}
	return &Service{Config: integrationConfig(t, false)}
}

func staleRemotePath(c Config) string {
	return strings.TrimPrefix(c.Remote, "poc:")
}

func staleFixtureQuarantine(t *testing.T, s *Service, ctx context.Context, p PlanResult, o ArchiveOptions, partial bool) (ArchiveResult, error) {
	t.Helper()
	tree, err := snapshot.ScanWithPolicy(ctx, p.Source, s.Config.Exclusions, s.Config.AlwaysKeep, true)
	if err != nil {
		t.Fatal(err)
	}
	tree.DeleteBlockers = nil
	publish := o
	publish.KeepSource = true
	r, err := s.Archive(ctx, p, publish)
	if err != nil {
		t.Fatalf("publikasi fixture: %+v, %v", r, err)
	}
	head := staleGit(t, p.Source, time.Time{}, "rev-parse", "HEAD")
	return s.quarantineSource(ctx, p, tree, r, o, quarantineChecks{
		scan: func(ctx context.Context, path string, parent *os.File, name string, rules []string, full bool) (*snapshot.Tree, error) {
			current, err := snapshot.ScanAtWithPolicy(ctx, path, parent, name, rules, s.Config.AlwaysKeep, full)
			if err == nil {
				current.DeleteBlockers = nil
			}
			return current, err
		},
		guard: func(context.Context, string, *snapshot.Tree) error { return nil },
		unlink: func(_ context.Context, _ *os.File, _ string, _ *snapshot.Tree) error {
			staleAssertRestore(t, s, r.ID, head)
			quarantined := filepath.Join(filepath.Dir(p.Source), quarantinePrefix+r.ID, quarantineSourceName)
			if partial {
				if err := os.Remove(filepath.Join(quarantined, "fixture")); err != nil {
					t.Fatal(err)
				}
				return &partialRemovalError{err: unix.EPERM}
			}
			return os.RemoveAll(quarantined)
		},
	})
}

func staleAssertRestore(t *testing.T, s *Service, id, head string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(base, "restored")
	restore := *s
	restore.Config.WorkDir = filepath.Join(base, "restore-work")
	if _, err := restore.Restore(t.Context(), id, to, nil); err != nil {
		t.Fatalf("restore %s: %v", id, err)
	}
	staleAssertText(t, filepath.Join(to, "fixture"), "fixture\n")
	if got := staleGit(t, to, time.Time{}, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD hasil restore = %s; ingin %s", got, head)
	}
	staleMissing(t, filepath.Join(to, "after-payload"))
}

func staleAssertText(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; ingin %q", path, b, err, want)
	}
}
