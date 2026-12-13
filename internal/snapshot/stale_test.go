package snapshot

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

var staleFixtureDate = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

func staleTestDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func staleTestGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false"}, args...)...)
	cmd.Env = append(gitSnapshotEnv(), "GIT_AUTHOR_DATE="+staleFixtureDate.Format(time.RFC3339), "GIT_COMMITTER_DATE="+staleFixtureDate.Format(time.RFC3339))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", args[0], err, out)
	}
	return string(bytes.TrimSpace(out))
}

func staleTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func staleTestRepo(t *testing.T, init ...string) string {
	t.Helper()
	repo := staleTestDir(t)
	staleTestGit(t, repo, append([]string{"init", "--template="}, init...)...)
	staleTestGit(t, repo, "remote", "add", "origin", "https://example.invalid/repo.git")
	staleTestFile(t, filepath.Join(repo, ".gitignore"), "ignored\n", 0600)
	staleTestFile(t, filepath.Join(repo, "tracked"), "old\n", 0600)
	staleTestGit(t, repo, "add", ".")
	staleTestGit(t, repo, "-c", "user.name=Archive Test", "-c", "user.email=archive@example.invalid", "commit", "-m", "fixture")
	return repo
}

func TestStaleGitStatus(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*testing.T, string)
	}{
		{name: "eligible", want: "candidate"},
		{name: "detached HEAD", want: "candidate", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "checkout", "--detach", "HEAD")
		}},
		{name: "tracking permissions disabled", want: "candidate", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "config", "core.filemode", "false")
			if err := os.Chmod(filepath.Join(repo, "tracked"), 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "worktree and metadata ignores", want: "candidate", mutate: func(t *testing.T, repo string) {
			if err := os.MkdirAll(filepath.Join(repo, ".git", "info"), 0700); err != nil {
				t.Fatal(err)
			}
			staleTestFile(t, filepath.Join(repo, ".git", "info", "exclude"), "local-ignored\n", 0600)
			staleTestFile(t, filepath.Join(repo, "ignored"), "ignored\n", 0600)
			staleTestFile(t, filepath.Join(repo, "local-ignored"), "also ignored\n", 0600)
		}},
		{name: "untracked", want: "dirty", mutate: func(t *testing.T, repo string) {
			staleTestFile(t, filepath.Join(repo, "new"), "new\n", 0600)
		}},
		{name: "staged", want: "dirty", mutate: func(t *testing.T, repo string) {
			staleTestFile(t, filepath.Join(repo, "new"), "new\n", 0600)
			staleTestGit(t, repo, "add", "new")
		}},
		{name: "skip-worktree", want: "blocked", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "update-index", "--skip-worktree", "tracked")
			staleTestFile(t, filepath.Join(repo, "tracked"), "modified\n", 0600)
		}},
		{name: "assume-unchanged", want: "blocked", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "update-index", "--assume-unchanged", "tracked")
			staleTestFile(t, filepath.Join(repo, "tracked"), "modified\n", 0600)
		}},
		{name: "gitlink", want: "blocked", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+staleTestGit(t, repo, "rev-parse", "HEAD")+",module")
		}},
		{name: "no_remote", want: "no_remote", mutate: func(t *testing.T, repo string) {
			staleTestGit(t, repo, "remote", "remove", "origin")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := staleTestRepo(t)
			if tc.mutate != nil {
				tc.mutate(t, repo)
			}
			index := filepath.Join(repo, ".git", "index")
			before, err := os.Stat(index)
			if err != nil {
				t.Fatal(err)
			}
			state, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
			if err != nil || status != tc.want {
				t.Fatalf("status = %q, error = %v; want %q", status, err, tc.want)
			}
			if tc.want == "candidate" && (state.Head != staleTestGit(t, repo, "rev-parse", "HEAD") || !state.CommittedAt.Equal(staleFixtureDate)) {
				t.Fatalf("incorrect HEAD identity: %+v", state)
			}
			after, err := os.Stat(index)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Fatalf("probe rewrote index: %v", err)
			}
		})
	}
}

func TestStaleGitExactCutoffAndObjectFormat(t *testing.T) {
	repo := staleTestRepo(t, "--object-format=sha256")
	staleTestGit(t, repo, "pack-refs", "--all")
	state, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate)
	if err != nil || status != "recent_commit" || len(state.Head) != 64 || !state.CommittedAt.Equal(staleFixtureDate) {
		t.Fatalf("equal cutoff: %+v, %q, %v", state, status, err)
	}
	staleTestFile(t, filepath.Join(repo, "untracked"), "dirty\n", 0600)
	_, status, err = CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(-time.Hour))
	if err != nil || status != "dirty" {
		t.Fatalf("dirty future HEAD: %q, %v", status, err)
	}
}

func TestStaleGitDoesNotRunHelpers(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{key: "filter.fixture.clean", want: "git_unreadable"},
		{key: "filter.fixture.process", want: "git_unreadable"},
		{key: "core.fsmonitor", want: "dirty"},
		{key: "diff.fixture.textconv", want: "dirty"},
		{key: "diff.external", want: "dirty"},
		{key: "gpg.program", want: "dirty"},
		{key: "core.pager", want: "dirty"},
		{key: "credential.helper", want: "dirty"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			repo := staleTestRepo(t)
			dir := staleTestDir(t)
			helper, marker := filepath.Join(dir, "helper"), filepath.Join(dir, "called")
			staleTestFile(t, helper, "#!/bin/sh\n: > \"$STALE_TEST_MARKER\"\n", 0700)
			t.Setenv("STALE_TEST_MARKER", marker)
			staleTestFile(t, filepath.Join(repo, ".gitattributes"), "tracked filter=fixture diff=fixture\n", 0600)
			staleTestFile(t, filepath.Join(repo, "tracked"), "different version\n", 0600)
			if tc.key == "gpg.program" {
				staleTestGit(t, repo, "config", "log.showSignature", "true")
			}
			if tc.key == "core.fsmonitor" {
				f, err := os.OpenFile(filepath.Join(repo, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString("\n[core]\nfsmonitor = " + helper + "\n"); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				staleTestGit(t, repo, "config", tc.key, helper)
			}
			t.Setenv("GIT_EXTERNAL_DIFF", helper)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(repo, ".git", "config"))
			_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
			if status != tc.want || (err != nil) != (tc.want == "git_unreadable") {
				t.Fatalf("status = %q, error = %v; want %q", status, err, tc.want)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Git helper ran or its marker could not be inspected: %v", err)
			}
		})
	}
}

func TestStaleGitConfigReplacementDoesNotLaunchFilter(t *testing.T) {
	repo, bin := staleTestRepo(t), staleTestDir(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(repo, ".git", "config")
	helper, marker := filepath.Join(bin, "helper"), filepath.Join(bin, "called")
	staleTestFile(t, filepath.Join(repo, ".gitattributes"), "tracked filter=fixture\n", 0600)
	staleTestFile(t, filepath.Join(repo, "tracked"), "changed\n", 0600)
	staleTestFile(t, helper, "#!/bin/sh\n: > \"$STALE_TEST_MARKER\"\n", 0700)
	staleTestFile(t, filepath.Join(bin, "git"), `#!/bin/sh
for arg do
	if [ "$arg" = status ]; then
		printf '\n[filter "fixture"]\n\tclean = %s\n' "$STALE_TEST_HELPER" >> "$STALE_TEST_CONFIG"
		break
	fi
done
exec "$STALE_TEST_GIT" "$@"
`, 0700)
	t.Setenv("STALE_TEST_GIT", git)
	t.Setenv("STALE_TEST_HELPER", helper)
	t.Setenv("STALE_TEST_CONFIG", config)
	t.Setenv("STALE_TEST_MARKER", marker)
	t.Setenv("PATH", bin)
	_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
	if status != "git_unreadable" || err == nil {
		t.Fatalf("config changed during status: %q, %v", status, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Git helper ran or its marker could not be inspected: %v", err)
	}
}

func TestStaleGitRejectsInvalidMetadata(t *testing.T) {
	t.Run("linked worktree", func(t *testing.T) {
		repo := staleTestRepo(t)
		linked := filepath.Join(staleTestDir(t), "linked")
		staleTestGit(t, repo, "worktree", "add", "--detach", linked)
		_, status, err := CheckStaleGit(t.Context(), linked, staleFixtureDate.Add(time.Second))
		if status != "not_git" || err != nil {
			t.Fatalf("linked worktree: %q, %v", status, err)
		}
	})
	t.Run("split index is not opened in the repository", func(t *testing.T) {
		repo := staleTestRepo(t)
		staleTestGit(t, repo, "update-index", "--split-index")
		shared := filepath.Join(repo, staleTestGit(t, repo, "rev-parse", "--shared-index-path"))
		old := staleFixtureDate.Add(-time.Hour)
		if err := os.Chtimes(shared, old, old); err != nil {
			t.Fatal(err)
		}
		_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
		if status != "git_unreadable" || err == nil {
			t.Fatalf("split index: %q, %v", status, err)
		}
		st, err := os.Stat(shared)
		if err != nil || !st.ModTime().Equal(old) {
			t.Fatalf("probe refreshed the shared index: %v", err)
		}
	})
	t.Run("external object store", func(t *testing.T) {
		repo := staleTestRepo(t)
		info := filepath.Join(repo, ".git", "objects", "info")
		if err := os.MkdirAll(info, 0700); err != nil {
			t.Fatal(err)
		}
		staleTestFile(t, filepath.Join(info, "alternates"), staleTestDir(t)+"\n", 0600)
		_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
		if status != "git_unreadable" || err == nil {
			t.Fatalf("external object store: %q, %v", status, err)
		}
	})
	t.Run("unborn HEAD", func(t *testing.T) {
		repo := staleTestDir(t)
		staleTestGit(t, repo, "init", "--template=")
		staleTestGit(t, repo, "remote", "add", "origin", "https://example.invalid/repo.git")
		_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
		if status != "git_unreadable" || err == nil {
			t.Fatalf("unborn HEAD: %q, %v", status, err)
		}
	})
	for _, key := range []string{"include.path", "includeIf.gitdir:/unused.path", "remote.origin.promisor", "core.worktree", "extensions.worktreeConfig"} {
		t.Run(key, func(t *testing.T) {
			repo := staleTestRepo(t)
			staleTestGit(t, repo, "config", key, "true")
			_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
			if status != "git_unreadable" || err == nil {
				t.Fatalf("unsupported config: %q, %v", status, err)
			}
		})
	}
	t.Run("malformed config does not leak its contents", func(t *testing.T) {
		repo := staleTestRepo(t)
		const token = "fixture-do-not-display"
		staleTestFile(t, filepath.Join(repo, ".git", "config"), "[broken\n"+token+"\n", 0600)
		_, status, err := CheckStaleGit(t.Context(), repo, staleFixtureDate.Add(time.Second))
		if status != "git_unreadable" || err == nil || bytes.Contains([]byte(err.Error()), []byte(token)) {
			t.Fatalf("malformed config: %q, %v", status, err)
		}
	})
}

func TestStaleGitGlobalErrors(t *testing.T) {
	repo := staleTestRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, status, err := CheckStaleGit(ctx, repo, staleFixtureDate)
	if status != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %q, %v", status, err)
	}
	t.Setenv("PATH", staleTestDir(t))
	_, status, err = CheckStaleGit(t.Context(), repo, staleFixtureDate)
	if status != "" || !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing Git: %q, %v", status, err)
	}
}
