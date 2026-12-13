package archive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"project-archive/internal/fsops"
)

func TestStaleScan(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	old := now.Add(-90*24*time.Hour - time.Second)
	t.Run("selection", func(t *testing.T) {
		c := fixtureConfig(t)
		root := c.ProjectsRoot
		staleRepo(t, root, "python/old", old, true)
		staleRepo(t, root, "boundary", old.Add(time.Second), true)
		staleRepo(t, root, "young", now.Add(-time.Hour), true)
		staleRepo(t, root, "future", now.Add(time.Hour), true)
		staleRepo(t, root, "no-remote", old, false)
		tracked := staleRepo(t, root, "tracked", old, true)
		staleWrite(t, filepath.Join(tracked, "fixture"), "local edit\n")
		staged := staleRepo(t, root, "staged", old, true)
		staleWrite(t, filepath.Join(staged, "new"), "staged\n")
		staleGit(t, staged, time.Time{}, "add", "new")
		untracked := staleRepo(t, root, "untracked", now, true)
		staleWrite(t, filepath.Join(untracked, "new"), "untracked\n")
		staleWrite(t, filepath.Join(root, "detached/.git"), "gitdir: /elsewhere\n")
		staleMkdir(t, filepath.Join(root, "linked"))
		if err := os.Symlink(filepath.Join(tracked, ".git"), filepath.Join(root, "linked/.git")); err != nil {
			t.Fatal(err)
		}
		staleMkdir(t, filepath.Join(root, "not-a-repo"))
		staleWrite(t, filepath.Join(root, "regular"), "is not a directory\n")
		staleRepo(t, root, "vendor/hidden", old, true)
		staleRepo(t, root, "public/codebase/hidden", old, true)
		staleRepo(t, root, quarantinePrefix+"old/source", old, true)
		outside := staleRepo(t, t.TempDir(), "outside", old, true)
		if err := os.Symlink(outside, filepath.Join(root, "symlink")); err != nil {
			t.Fatal(err)
		}

		outer := staleRepo(t, root, "outer", old, true)
		staleWrite(t, filepath.Join(outer, ".git/info/exclude"), "/vendor/\n")
		staleRepo(t, outer, "vendor/independent", now, false)

		filter := staleRepo(t, root, "filter", old, true)
		marker := filepath.Join(filepath.Dir(root), "filter-ran")
		t.Setenv("STALE_SCAN_MARKER", marker)
		staleGit(t, filter, time.Time{}, "config", "filter.fixture.clean", `touch "$STALE_SCAN_MARKER"; cat`)
		staleWrite(t, filepath.Join(filter, ".git/info/attributes"), "fixture filter=fixture\n")
		staleWrite(t, filepath.Join(filter, "fixture"), "would trigger filter\n")

		markerRclone := filepath.Join(filepath.Dir(root), "rclone-ran")
		t.Setenv("STALE_RCLONE_MARKER", markerRclone)
		staleExecutable(t, "rclone", "#!/bin/sh\n: > \"$STALE_RCLONE_MARKER\"\nexit 1\n")
		s := Service{Config: c}
		scan, _, err := s.scanStale(t.Context(), now, fsops.MountsUnder)
		if err != nil || scan.AgeDays != 90 {
			t.Fatalf("scan = %+v, %v", scan, err)
		}
		want := map[string]string{
			"boundary": "recent_commit", "detached": "not_git", "filter": "git_unreadable",
			"future": "recent_commit", "linked": "not_git", "no-remote": "no_remote", "not-a-repo": "not_git", "outer": "blocked",
			"public": "not_git", "python/old": "candidate", "staged": "dirty", "tracked": "dirty",
			"untracked": "dirty", "young": "recent_commit",
		}
		var gotOrder []string
		for _, item := range scan.Items {
			gotOrder = append(gotOrder, item.SourceRel)
			if status, ok := want[item.SourceRel]; !ok || item.Status != status {
				t.Fatalf("item %q = %s (%s), ingin %s", item.SourceRel, item.Status, item.Detail, status)
			}
			delete(want, item.SourceRel)
			if item.Source != filepath.Join(root, item.SourceRel) {
				t.Fatalf("path sumber = %q untuk %q", item.Source, item.SourceRel)
			}
			if item.Status == "candidate" && (item.LastCommitAt == nil || !item.LastCommitAt.Equal(old)) {
				t.Fatalf("tanggal kandidat = %v; ingin %v", item.LastCommitAt, old)
			}
			if item.SourceRel == "outer" && !strings.Contains(item.Detail, "vendor/independent") {
				t.Fatalf("alasan repo bersarang tidak terlihat: %+v", item)
			}
		}
		if len(want) != 0 || !slices.IsSorted(gotOrder) {
			t.Fatalf("urutan = %v; item hilang = %v", gotOrder, want)
		}
		for _, path := range []string{c.WorkDir, marker, markerRclone} {
			staleMissing(t, path)
		}
	})

	t.Run("missing-remote-only", func(t *testing.T) {
		c := fixtureConfig(t)
		c.Remote = ""
		staleRepo(t, c.ProjectsRoot, "ok", old, true)
		staleRepo(t, c.ProjectsRoot, "blocked", old, true)
		c.WorkDir = filepath.Join(c.ProjectsRoot, "blocked", "work")
		s := Service{Config: c}
		scan, _, err := s.scanStale(t.Context(), now, fsops.MountsUnder)
		if err != nil || len(scan.Items) != 2 {
			t.Fatalf("scan = %+v, %v", scan, err)
		}
		if item := scan.Items[0]; item.Status != "blocked" || !strings.Contains(item.Detail, "work_dir") {
			t.Fatalf("blocker disembunyikan: %+v", item)
		}
		if item := scan.Items[1]; item.Status != "candidate" || !strings.Contains(item.Detail, "remote") {
			t.Fatalf("kandidat tanpa remote rclone: %+v", item)
		}
		staleMissing(t, c.WorkDir)
	})

	t.Run("mount-fails-before-discovery", func(t *testing.T) {
		c := fixtureConfig(t)
		staleRepo(t, c.ProjectsRoot, "old", old, true)
		s := Service{Config: c}
		calls := 0
		scan, _, err := s.scanStale(t.Context(), now, func(path string) (bool, error) {
			calls++
			return path == c.ProjectsRoot, nil
		})
		if ErrorCode(err) != "stale_discovery_failed" || calls != 1 || len(scan.Items) != 0 {
			t.Fatalf("scan pada mount = %+v, %v; mount calls %d", scan, err, calls)
		}
		staleMissing(t, c.WorkDir)
	})

	t.Run("discovery-errors", func(t *testing.T) {
		c := fixtureConfig(t)
		s := Service{Config: c}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if scan, err := s.ScanStale(ctx); !errors.Is(err, context.Canceled) || len(scan.Items) != 0 {
			t.Fatalf("cancelled scan = %+v, %v", scan, err)
		}
		staleRepo(t, c.ProjectsRoot, "child", old, true)
		staleWrite(t, filepath.Join(c.ProjectsRoot, ".git"), "gitdir: /elsewhere\n")
		if scan, err := s.ScanStale(t.Context()); ErrorCode(err) != "stale_discovery_failed" || len(scan.Items) != 0 {
			t.Fatalf("scan saat projects_root memiliki .git = %+v, %v", scan, err)
		}
		s.Config.ProjectsRoot = filepath.Join(c.ProjectsRoot, "missing")
		if scan, err := s.ScanStale(t.Context()); ErrorCode(err) != "stale_discovery_failed" || len(scan.Items) != 0 {
			t.Fatalf("scan saat projects_root hilang = %+v, %v", scan, err)
		}
	})

	t.Run("unreadable-directory-aborts-batch-before-writes", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root dapat membuka direktori tanpa izin baca")
		}
		c := fixtureConfig(t)
		staleRepo(t, c.ProjectsRoot, "a", old, true)
		inaccessible := filepath.Join(c.ProjectsRoot, "z", "hidden")
		staleMkdir(t, inaccessible)
		if err := os.Chmod(inaccessible, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(inaccessible, 0700); err != nil {
				t.Error(err)
			}
		})
		s := Service{Config: c}
		batch, err := s.ArchiveStale(t.Context(), true, nil)
		if ErrorCode(err) != "stale_discovery_failed" || !errors.Is(err, os.ErrPermission) || len(batch.Scan.Items) != 0 || len(batch.Items) != 0 {
			t.Fatalf("batch pada traversal yang gagal = %+v, %v", batch, err)
		}
		staleMissing(t, c.WorkDir)
	})

	t.Run("missing-git-only-matters-for-repositories", func(t *testing.T) {
		c := fixtureConfig(t)
		staleRepo(t, c.ProjectsRoot, "old", old, true)
		without := fixtureConfig(t)
		t.Setenv("PATH", t.TempDir())
		s := Service{Config: c}
		if scan, err := s.ScanStale(t.Context()); err == nil || len(scan.Items) != 0 {
			t.Fatalf("Git hilang harus menggagalkan scan repo: %+v, %v", scan, err)
		}
		s.Config = without
		if scan, err := s.ScanStale(t.Context()); err != nil || scan.Items == nil || len(scan.Items) != 0 {
			t.Fatalf("Git tidak diperlukan untuk root kosong: %+v, %v", scan, err)
		}
	})
}

func staleRepo(t *testing.T, root, rel string, commit time.Time, remote bool) string {
	t.Helper()
	p := filepath.Join(root, rel)
	staleMkdir(t, p)
	staleGit(t, p, time.Time{}, "init", "--quiet", "--template=")
	staleWrite(t, filepath.Join(p, "fixture"), "fixture\n")
	staleGit(t, p, time.Time{}, "add", "fixture")
	staleGit(t, p, commit, "commit", "--quiet", "-m", "fixture")
	if remote {
		staleGit(t, p, time.Time{}, "remote", "add", "origin", "https://example.invalid/repo.git")
	}
	return p
}

func staleGit(t *testing.T, root string, commit time.Time, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgSign=false"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
	if !commit.IsZero() {
		date := commit.UTC().Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func staleMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0700); err != nil {
		t.Fatal(err)
	}
}

func staleWrite(t *testing.T, p, text string) {
	t.Helper()
	staleMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func staleExecutable(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func staleMissing(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path tidak semestinya ada: %q, %v", p, err)
	}
}
