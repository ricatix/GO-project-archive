package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"project-archive/internal/fsops"
	"project-archive/internal/snapshot"
)

func TestRemovalLsofStatus(t *testing.T) {
	const ownPID = 17
	for _, tc := range []struct {
		name     string
		status   int
		stdout   string
		stderr   bool
		wantCode string
	}{
		{name: "no matches", status: 1},
		{name: "own descriptors only", stdout: "p17\x00\nf4\x00n/project/file\nname\x00\nf8\x00n/project\x00\n"},
		{name: "other cwd", stdout: "p17\x00\nf4\x00n/project/file\x00\np170\x00\nfcwd\x00n/project\x00\n", wantCode: "source_in_use"},
		{name: "other descriptor", stdout: "p170\x00\nf3\x00n/project/file\x00\n", wantCode: "source_in_use"},
		{name: "no records on success", wantCode: "source_inspection_failed"},
		{name: "missing file for own PID", stdout: "p17\x00\n", wantCode: "source_inspection_failed"},
		{name: "missing name for own descriptor", stdout: "p17\x00\nf4\x00\n", wantCode: "source_inspection_failed"},
		{name: "descriptor inspection error for own PID", stdout: "p17\x00\nferr\x00n(permission denied)\x00\n", wantCode: "source_inspection_failed"},
		{name: "file before process", stdout: "f4\x00n/project/file\x00\n", wantCode: "source_inspection_failed"},
		{name: "incomplete terminator", stdout: "p17\x00\nf4\x00n/project/file\x00", wantCode: "source_inspection_failed"},
		{name: "warning", status: 1, stderr: true, wantCode: "source_inspection_failed"},
		{name: "output with no-match exit", status: 1, stdout: "p17\x00\nf4\x00n/project/file\x00\n", wantCode: "source_inspection_failed"},
		{name: "ambiguous exit", status: 2, wantCode: "source_inspection_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLsofResult(tc.status, []byte(tc.stdout), tc.stderr, ownPID)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || ErrorCode(err) != tc.wantCode {
				t.Fatalf("wanted %s, got %v", tc.wantCode, err)
			}
		})
	}
}

func TestRemovalGuardChecksPermissions(t *testing.T) {
	root, tree := removalFixture(t)
	if os.Geteuid() == 0 {
		if err := guardRemoval(t.Context(), root, tree); err == nil || ErrorCode(err) != "source_unsafe" {
			t.Fatalf("expected root refusal, got %v", err)
		}
		return
	}
	bin := t.TempDir()
	// Avoid making a unit test depend on the host's process visibility.
	writeRemovalFixture(t, filepath.Join(bin, "lsof"), "#!/bin/sh\n[ \"$LC_ALL\" = C ] || exit 2\nexit 1\n", 0700)
	t.Setenv("PATH", bin)
	if err := guardRemoval(t.Context(), root, tree); err != nil {
		t.Fatalf("private tree with a symlink: %v", err)
	}
	t.Run("missing lsof", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := guardRemoval(t.Context(), root, tree); err == nil || ErrorCode(err) != "source_inspection_failed" {
			t.Fatalf("expected inspection failure, got %v", err)
		}
	})
	t.Run("delete blocker", func(t *testing.T) {
		blocked := *tree
		blocked.DeleteBlockers = []string{"entri dengan metadata yang tidak dapat dipertahankan"}
		if err := guardRemoval(t.Context(), root, &blocked); err == nil || ErrorCode(err) != "source_unsafe" {
			t.Fatalf("expected metadata refusal, got %v", err)
		}
	})
	file := filepath.Join(root, "nested", "entry")
	for _, mode := range []os.FileMode{0620, 0602} {
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		current := scanRemovalFixture(t, root)
		if err := guardRemoval(t.Context(), root, current); err == nil || ErrorCode(err) != "source_unsafe" {
			t.Fatalf("expected refusal for mode %o, got %v", mode, err)
		}
	}
}

func TestUnlinkVerifiedTree(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("destructive operations are disabled for root")
	}
	for _, tc := range []struct {
		name      string
		change    func(*testing.T, string)
		cancel    bool
		preserved string
	}{
		{name: "verified contents including internal symlink"},
		{name: "edited regular same size", preserved: "nested/entry", change: func(t *testing.T, root string) {
			file := filepath.Join(root, "nested", "entry")
			st, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			writeRemovalFixture(t, file, "edited", 0600)
			changed := st.ModTime().Add(time.Minute)
			if err := os.Chtimes(file, changed, changed); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "edited regular size with unchanged mtime", preserved: "nested/entry", change: func(t *testing.T, root string) {
			file := filepath.Join(root, "nested", "entry")
			st, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			writeRemovalFixture(t, file, "longer contents", 0600)
			if err := os.Chtimes(file, st.ModTime(), st.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "replaced regular with identical size and mtime", preserved: "nested/entry", change: func(t *testing.T, root string) {
			dir := filepath.Join(root, "nested")
			dirStat, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "entry")
			fileStat, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(file, filepath.Join(filepath.Dir(root), "original")); err != nil {
				t.Fatal(err)
			}
			writeRemovalFixture(t, file, "edited", 0600)
			if err := os.Chtimes(file, fileStat.ModTime(), fileStat.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(dir, dirStat.ModTime(), dirStat.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "new entry with unchanged directory mtime", preserved: "nested/new", change: func(t *testing.T, root string) {
			dir := filepath.Join(root, "nested")
			st, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			writeRemovalFixture(t, filepath.Join(dir, "new"), "new", 0600)
			if err := os.Chtimes(dir, st.ModTime(), st.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "replacement directory symlink", preserved: "nested", change: func(t *testing.T, root string) {
			rootStat, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "nested")
			if err := os.Rename(dir, filepath.Join(filepath.Dir(root), "sentinel")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../sentinel", dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(root, rootStat.ModTime(), rootStat.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "canceled before unlink", cancel: true, preserved: "nested/entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, tree := removalFixture(t)
			parent, err := fsops.OpenDir(filepath.Dir(root))
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			if tc.change != nil {
				tc.change(t, root)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			err = unlinkTree(ctx, parent, filepath.Base(root), tree)
			if tc.preserved == "" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatalf("source still present: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected deletion refusal")
			}
			if removalStarted(err) {
				t.Fatalf("preflight failure should leave the entire source intact: %v", err)
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
			if _, err := os.Lstat(filepath.Join(root, tc.preserved)); err != nil {
				t.Fatalf("changed entry was not preserved: %v", err)
			}
			if tc.name == "replacement directory symlink" {
				got, err := os.ReadFile(filepath.Join(filepath.Dir(root), "sentinel", "entry"))
				if err != nil || string(got) != "origin" {
					t.Fatalf("sentinel changed: %q, %v", got, err)
				}
			}
		})
	}
}

func TestUnlinkReportsPartialRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("destructive operations are disabled for root")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "source")
	nested := filepath.Join(root, "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "entry")
	writeRemovalFixture(t, file, "origin", 0600)
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0700) })
	tree := scanRemovalFixture(t, root)
	parent, err := fsops.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	err = unlinkTree(t.Context(), parent, "source", tree)
	if err == nil || !removalStarted(err) {
		t.Fatalf("expected partial deletion after child unlink, got %v", err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Fatalf("protected directory should remain: %v", err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("successful unlink should not be rolled back: %v", err)
	}
}

func removalFixture(t *testing.T) (string, *snapshot.Tree) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "source")
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	writeRemovalFixture(t, filepath.Join(root, "nested", "entry"), "origin", 0600)
	if err := os.Symlink("nested/entry", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "nested", "entry"), filepath.Join(root, "nested", "hardlink")); err != nil {
		t.Fatal(err)
	}
	return root, scanRemovalFixture(t, root)
}

func writeRemovalFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func scanRemovalFixture(t *testing.T, root string) *snapshot.Tree {
	t.Helper()
	tree, err := snapshot.Scan(t.Context(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	// These tests isolate identity, mode and unlink behavior from host xattrs.
	// TestRemovalGuardChecksPermissions exercises the metadata refusal separately.
	tree.DeleteBlockers = nil
	return tree
}
