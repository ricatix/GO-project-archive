package snapshot

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func scanFixture(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func scanWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	name := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func scanGit(t *testing.T, root string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git tidak tersedia")
	}
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = gitSnapshotEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func TestScanProtectsTrackedAndNestedGit(t *testing.T) {
	root := scanFixture(t)
	scanGit(t, root, "init", "--template=")
	scanWrite(t, root, "node_modules/kept.js", "tracked")
	scanWrite(t, root, "node_modules/drop.js", "cache")
	scanWrite(t, root, "node_modules.js", "leaf")
	scanWrite(t, root, "nested/.next/cache/tmp", "cache")
	scanWrite(t, root, "nested/.next/static", "keep")
	scanWrite(t, root, "vendor/lib", "keep")
	scanWrite(t, root, "literal[1]/out", "drop")
	scanWrite(t, root, "literal1/out", "keep")
	scanWrite(t, root, "node_modules/nested/repo-file", "nested tracked")
	scanWrite(t, root, "node_modules/nested/untracked", "cache")
	scanGit(t, root, "add", "-f", "node_modules/kept.js")
	nested := filepath.Join(root, "node_modules/nested")
	scanGit(t, nested, "init", "--template=")
	scanGit(t, nested, "add", "repo-file")
	if err := os.Symlink("node_modules/drop.js", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}

	tree, err := Scan(context.Background(), root, []string{"literal[1]/", "literal[1]/", ".git/"}, false)
	if err != nil {
		t.Fatal(err)
	}
	entries := make(map[string]Entry)
	for i, entry := range tree.Entries {
		if i > 0 && tree.Entries[i-1].Path >= entry.Path {
			t.Fatalf("entri di luar urutan: %q", entry.Path)
		}
		if entry.Hash != "" {
			t.Fatal("plan membaca isi file untuk hashing")
		}
		entries[entry.Path] = entry
	}
	for _, name := range []string{".", ".git/HEAD", ".git/index", "dangling", "node_modules", "node_modules/kept.js", "node_modules/nested/.git/index", "node_modules/nested/repo-file", "node_modules.js", "nested/.next/static", "vendor/lib", "literal1/out"} {
		if !entries[name].Included {
			t.Errorf("entri hilang dari snapshot: %q", name)
		}
	}
	wantExcluded := []string{"literal[1]", "nested/.next/cache", "node_modules/drop.js", "node_modules/nested/untracked"}
	if !reflect.DeepEqual(tree.Excluded, wantExcluded) {
		t.Errorf("exclusions = %v, want %v", tree.Excluded, wantExcluded)
	}
	if len(tree.Warnings) != 1 || !strings.Contains(tree.Warnings[0], "dangling") {
		t.Errorf("missing dangling link review: %v", tree.Warnings)
	}
	if got := tree.SourceBytes - tree.PackBytes; got != int64(len("dropcachecachecache")) {
		t.Errorf("unexpected excluded logical bytes: %d", got)
	}
}

func TestScanProtectsCaseAliasedTrackedPath(t *testing.T) {
	root := scanFixture(t)
	scanGit(t, root, "init", "--template=")
	scanWrite(t, root, "node_modules/keep.js", "data")
	if _, err := os.Stat(filepath.Join(root, "NODE_MODULES/KEEP.JS")); errors.Is(err, os.ErrNotExist) {
		t.Skip("filesystem menggunakan nama case-sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	scanGit(t, root, "add", "-f", "node_modules/keep.js")
	cmd := exec.Command("git", "-C", root, "rev-parse", ":node_modules/keep.js")
	cmd.Env = gitSnapshotEnv()
	object, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	scanGit(t, root, "update-index", "--force-remove", "node_modules/keep.js")
	scanGit(t, root, "update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(string(object))+",NODE_MODULES/KEEP.JS")
	tree, err := Scan(context.Background(), root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := findSnapshotEntry(tree.Entries, "node_modules/keep.js")
	if !ok || !tree.Entries[idx].Included {
		t.Fatalf("file tracked omitted through index alias: %v", tree.Excluded)
	}
}

func TestScanFingerprintsExcludedChangesAndProjectsModes(t *testing.T) {
	root := scanFixture(t)
	scanWrite(t, root, "bin/tool", "executable")
	scanWrite(t, root, "node_modules/cache", "same-length-a")
	tool := filepath.Join(root, "bin/tool")
	if err := os.Chmod(tool, 0751); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(tool, filepath.Join(root, "bin/alias")); err != nil {
		t.Fatal(err)
	}
	before, err := Scan(context.Background(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if before.Entries[0].Ino != before.Ino || before.Entries[0].Dev != before.Dev {
		t.Fatal("identitas root tidak sama dengan entri root")
	}
	alias, toolEntry := before.Entries[2], before.Entries[3]
	if alias.Kind != tar.TypeReg || toolEntry.Kind != tar.TypeReg || alias.Ino != toolEntry.Ino || alias.Mode != 0751 || alias.Hash == "" || alias.Hash != toolEntry.Hash {
		t.Fatalf("hardlink tidak diproyeksikan sebagai dua regular file: %+v %+v", alias, toolEntry)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(root, "node_modules/cache"), &st); err != nil {
		t.Fatal(err)
	}
	if before.FreeBytes != st.Blocks*512 || before.PackBytes != 20 {
		t.Fatalf("free/pack bytes = %d/%d", before.FreeBytes, before.PackBytes)
	}
	scanWrite(t, root, "node_modules/cache", "same-length-b")
	cachePath := filepath.Join(root, "node_modules/cache")
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, cachePath, []unix.Timespec{st.Atim, st.Mtim}, 0); err != nil {
		t.Fatal(err)
	}
	after, err := Scan(context.Background(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if before.FullDigest == after.FullDigest || before.PackDigest == "" || before.PackDigest != after.PackDigest {
		t.Fatal("perubahan cache mengubah subset atau tidak mengubah digest penuh")
	}
	entries := append([]Entry(nil), after.Entries...)
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	entries[0].Ino++
	if Digest(entries, false) != after.FullDigest {
		t.Fatal("digest tidak kanonik atau memasukkan inode")
	}
}

func TestScanRejectsUnsafeSources(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(*testing.T, string)
	}{
		{"fifo", func(t *testing.T, root string) {
			if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"special mode", func(t *testing.T, root string) {
			scanWrite(t, root, "special", "mode")
			if err := unix.Chmod(filepath.Join(root, "special"), 04700); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink to outside", func(t *testing.T, root string) {
			if err := os.Symlink("../do-not-follow", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := scanFixture(t)
			tc.make(t, root)
			if tree, err := Scan(context.Background(), root, nil, false); err == nil || tree != nil {
				t.Fatalf("unsafe source returned a complete tree: %v, %v", tree, err)
			}
		})
	}
	root := scanFixture(t)
	link := filepath.Join(scanFixture(t), "linked-parent")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(context.Background(), link, nil, false); err == nil {
		t.Fatal("source symlink accepted")
	}
	scanWrite(t, root, "sub/entry", "data")
	if _, err := Scan(context.Background(), filepath.Join(link, "sub"), nil, false); err == nil {
		t.Fatal("ancestor symlink accepted")
	}
	if _, err := scanPinned(context.Background(), root, nil, filepath.Base(root), nil, nil, false, func(string) (bool, error) { return true, nil }); err == nil || !strings.Contains(err.Error(), "mount") {
		t.Fatalf("mount seam failed: %v", err)
	}
}

func TestScanRejectsReplacementAfterTraversal(t *testing.T) {
	parent := scanFixture(t)
	scanWrite(t, parent, "source/file", "data")
	scanWrite(t, parent, "replacement/file", "data")
	root := filepath.Join(parent, "source")
	calls := 0
	_, err := scanPinned(context.Background(), root, nil, filepath.Base(root), nil, nil, true, func(string) (bool, error) {
		calls++
		if calls == 2 {
			if err := os.Rename(root, filepath.Join(parent, "previous")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(parent, "replacement"), root); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil
	})
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("replacement source not detected: %v", err)
	}
}

func TestScanReportsMetadataDeletionBlockers(t *testing.T) {
	root := scanFixture(t)
	withAttr, withACL := "node_modules/with-attr", "with-acl"
	scanWrite(t, root, withAttr, "cache")
	if runtime.GOOS == "darwin" {
		scanWrite(t, root, withACL, "data")
	}
	before, err := Scan(context.Background(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(filepath.Join(root, withAttr), "user.project_archive_test", []byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	want := append(before.DeleteBlockers, `source_metadata: ACL/xattr tidak tersimpan pada "`+withAttr+`"`)
	if runtime.GOOS == "darwin" {
		cmd := exec.Command("/bin/chmod", "+a", "everyone allow read", filepath.Join(root, withACL))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("add fixture ACL: %v: %s", err, out)
		}
		want = append(want, `source_metadata: ACL/xattr tidak tersimpan pada "`+withACL+`"`)
	}
	tree, err := Scan(context.Background(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if !slices.Equal(tree.DeleteBlockers, slices.Compact(want)) {
		t.Errorf("metadata blockers = %v, want %v", tree.DeleteBlockers, want)
	}
}

func TestScanRejectsExternalGit(t *testing.T) {
	root := scanFixture(t)
	scanGit(t, root, "init", "--template=")
	scanGit(t, root, "commit", "--allow-empty", "-m", "fixture")
	scanWrite(t, root, "sub/file", "data")
	for _, rel := range []string{"sub", ".git/objects"} {
		if _, err := Scan(context.Background(), filepath.Join(root, rel), nil, false); err == nil || !strings.Contains(err.Error(), "git_external_metadata") {
			t.Fatalf("Git subtree %q not blocked: %v", rel, err)
		}
	}
	worktree := filepath.Join(scanFixture(t), "linked")
	scanGit(t, root, "worktree", "add", "-b", "linked", worktree)
	if _, err := Scan(context.Background(), worktree, nil, false); err == nil || !strings.Contains(err.Error(), ".git") {
		t.Fatalf("linked worktree = %v", err)
	}

	for _, tc := range []struct {
		name     string
		path     string
		contents string
	}{
		{"common dir", ".git/commondir", "../../other"},
		{"alternates", ".git/objects/info/alternates", "/outside/objects"},
		{"promisor pack", ".git/objects/pack/test.promisor", ""},
		{"partial clone", ".git/config", "[remote \"origin\"]\n\tpromisor = true\n"},
		{"config include", ".git/config", "[include]\n\tpath = /not-part-of-the-snapshot\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := scanFixture(t)
			scanGit(t, root, "init", "--template=")
			scanWrite(t, root, tc.path, tc.contents)
			if _, err := Scan(context.Background(), root, nil, false); err == nil || !strings.Contains(err.Error(), "git_external_metadata") {
				t.Fatalf("expected external metadata blocker, got %v", err)
			}
		})
	}
	t.Run("gitlink", func(t *testing.T) {
		root := scanFixture(t)
		scanGit(t, root, "init", "--template=")
		scanGit(t, root, "update-index", "--add", "--cacheinfo", "160000,0123456789012345678901234567890123456789,nested")
		if _, err := Scan(context.Background(), root, nil, false); err == nil || !strings.Contains(err.Error(), "git_external_metadata") {
			t.Fatalf("expected gitlink blocker, got %v", err)
		}
	})
}
