package snapshot

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestExtractGitRoundTrip(t *testing.T) {
	source := snapshotFixture(t, true, false)
	working := snapshotWrite(t, source, "src/main.js", []byte("unstaged edit\n"))
	execFile := snapshotWrite(t, source, "src/run", []byte("#!/bin/sh\n"))
	mtime := time.Unix(1_700_000_000, 123_456_000)
	if err := os.Symlink("src/run", filepath.Join(source, "run")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("node_modules/untracked.js", filepath.Join(source, "missing")); err != nil {
		t.Fatal(err)
	}
	ts := unix.NsecToTimespec(mtime.UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(source, "run"), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{
		source: 0o751, filepath.Dir(working): 0o555, working: 0o644, execFile: 0o755,
	} {
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(working), 0o700) })
	ctx := t.Context()
	beforeRefs := snapshotGit(t, source, "show-ref", "--heads")
	beforeLog := snapshotGit(t, source, "log", "--all", "--format=%H %s")
	tree, err := Scan(ctx, source, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(t.TempDir(), "snapshot.tar.zst")
	if _, _, _, err := Pack(ctx, source, tree, payload, nil); err != nil {
		t.Fatal(err)
	}
	input := openExtractFixture(t, payload)
	target := t.TempDir()
	root := openExtractFixture(t, target)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(target, "src"), 0o700) })
	err = func() error {
		mask := unix.Umask(0o777)
		defer unix.Umask(mask)
		return Extract(ctx, input, root)
	}()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"src/main.js": "unstaged edit\n", "src/run": "#!/bin/sh\n", "run": "#!/bin/sh\n",
		"node_modules/tracked.js": "tracked dependency\n", "vendor/kept": "vendor\n",
	} {
		got, err := os.ReadFile(filepath.Join(target, name))
		if err != nil || string(got) != want {
			t.Errorf("restored %s: %q, %v; want %q", name, got, err, want)
		}
	}
	for name, want := range map[string]os.FileMode{".": 0o751, "src": 0o555, "src/main.js": 0o644, "src/run": 0o755} {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want || !info.ModTime().Equal(mtime) {
			t.Errorf("restored %s: mode %o, mtime %v; want %o, %v", name, info.Mode().Perm(), info.ModTime(), want, mtime)
		}
	}
	for name, want := range map[string]string{"run": "src/run", "missing": "node_modules/untracked.js"} {
		got, err := os.Readlink(filepath.Join(target, name))
		if err != nil || got != want {
			t.Errorf("restored symlink %s: %q, %v; want %q", name, got, err, want)
		}
	}
	linkInfo, err := os.Lstat(filepath.Join(target, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !linkInfo.ModTime().Equal(mtime) {
		t.Errorf("restored symlink mtime: %v; want %v", linkInfo.ModTime(), mtime)
	}
	for _, name := range []string{"node_modules/untracked.js", ".next/cache"} {
		if _, err := os.Lstat(filepath.Join(target, name)); !os.IsNotExist(err) {
			t.Errorf("excluded %s: expected missing, got %v", name, err)
		}
	}
	snapshotGit(t, target, "fsck", "--full")
	if refs := snapshotGit(t, target, "show-ref", "--heads"); refs != beforeRefs {
		t.Errorf("restored refs: %s; want %s", refs, beforeRefs)
	}
	if history := snapshotGit(t, target, "log", "--all", "--format=%H %s"); history != beforeLog {
		t.Errorf("restored history: %s; want %s", history, beforeLog)
	}
}

func TestExtractUnsafeTar(t *testing.T) {
	reg := func(name string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}
	}
	dir := func(name string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}
	}
	link := func(name, target string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: target}
	}
	tests := []struct {
		name         string
		headers      []tar.Header
		absolute     bool
		caseAlias    bool
		truncateZstd bool
		alter        func([]byte) []byte
	}{
		{name: "parent traversal", headers: []tar.Header{reg("../escape")}},
		{name: "absolute", absolute: true},
		{name: "hardlink", headers: []tar.Header{{Name: "x", Typeflag: tar.TypeLink, Linkname: "../escape"}}},
		{name: "symlink parent", headers: []tar.Header{link("a", ".."), reg("a/escape")}},
		{name: "symlink chain", headers: []tar.Header{link("entry", "bridge/../escape"), link("bridge", ".")}},
		{name: "symlink cycle", headers: []tar.Header{link("a", "b"), link("b", "a")}},
		{name: "duplicate", headers: []tar.Header{reg("a"), reg("a")}},
		{name: "truncated tar", headers: []tar.Header{reg("a")}, alter: func(buf []byte) []byte { return buf[:512] }},
		{name: "truncated zstd", headers: []tar.Header{reg("a")}, truncateZstd: true},
		{name: "file aliases", headers: []tar.Header{reg("A"), reg("a")}, caseAlias: true},
		{name: "directory aliases", headers: []tar.Header{dir("A"), dir("a")}, caseAlias: true},
		{name: "dangling link aliases file", headers: []tar.Header{reg("A"), link("b", "a")}, caseAlias: true},
		{name: "dangling link aliases deferred link", headers: []tar.Header{link("entry", "Bridge/../escape"), link("bridge", ".")}, caseAlias: true},
		{name: "dangling link aliases dir prefix", headers: []tar.Header{dir("A"), link("b", "a/missing")}, caseAlias: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			stage := filepath.Join(parent, "stage")
			if err := os.Mkdir(stage, 0o700); err != nil {
				t.Fatal(err)
			}
			if tt.caseAlias {
				probe := snapshotWrite(t, stage, "CaseProbe", []byte("case probe"))
				_, err := os.Lstat(filepath.Join(stage, "caseprobe"))
				if os.IsNotExist(err) {
					t.Skip("case-sensitive filesystem")
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(probe); err != nil {
					t.Fatal(err)
				}
			}
			sentinel := snapshotWrite(t, parent, "escape", []byte("outside staging"))
			headers := tt.headers
			if tt.absolute {
				headers = []tar.Header{reg(filepath.Join(parent, "absolute-escape"))}
			}
			blob := snapshotTar(t, headers, tt.alter)
			if tt.truncateZstd {
				blob = blob[:len(blob)-1]
			}
			root := openExtractFixture(t, stage)
			if err := Extract(t.Context(), bytes.NewReader(blob), root); err == nil {
				t.Fatal("Extract accepted unsafe or incomplete archive")
			}
			if got, err := os.ReadFile(sentinel); err != nil || string(got) != "outside staging" {
				t.Fatalf("outside staging changed: %q, %v", got, err)
			}
			if _, err := os.Lstat(filepath.Join(parent, "absolute-escape")); !os.IsNotExist(err) {
				t.Fatalf("unexpected file outside staging: %v", err)
			}
		})
	}
}

func openExtractFixture(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}
