//go:build darwin || linux

package fsops

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenDirRejectsSymlinks(t *testing.T) {
	root := realTempDir(t)
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(real, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	base, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	testCases := []struct {
		name string
		open func() (*os.File, error)
	}{
		{"absolute final", func() (*os.File, error) { return OpenDir(link) }},
		{"absolute intermediate", func() (*os.File, error) { return OpenDir(filepath.Join(link, "child")) }},
		{"link before dot-dot", func() (*os.File, error) { return OpenDir(link + "/../real") }},
		{"relative link", func() (*os.File, error) { return OpenDirAt(int(base.Fd()), "link") }},
		{"relative path", func() (*os.File, error) { return OpenDirAt(int(base.Fd()), "real/child") }},
		{"absolute at path", func() (*os.File, error) { return OpenDirAt(int(base.Fd()), real) }},
		{"descriptor escape", func() (*os.File, error) { return OpenDirAt(int(base.Fd()), "..") }},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := tc.open()
			if err == nil {
				f.Close()
				t.Fatal("opened directory outside the input contract")
			}
		})
	}

	f, err := OpenDirAt(int(base.Fd()), "real")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	entries, err := f.Readdirnames(-1)
	if err != nil || len(entries) != 1 || entries[0] != "child" {
		t.Fatalf("reading real child: entries = %q, error = %v", entries, err)
	}
}

func TestRenameExclusiveRacingPublishers(t *testing.T) {
	root := realTempDir(t)
	staging := filepath.Join(root, "staging")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(staging, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	src, err := OpenDir(staging)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	start := make(chan struct{})
	type outcome struct {
		name string
		err  error
	}
	done := make(chan outcome, 2)
	for _, name := range []string{"first", "second"} {
		go func() {
			<-start
			done <- outcome{name, RenameExclusive(int(src.Fd()), name, int(dst.Fd()), "published")}
		}()
	}
	close(start)
	var winner, loser string
	for range 2 {
		res := <-done
		switch {
		case res.err == nil:
			winner = res.name
		case errors.Is(res.err, syscall.EEXIST):
			loser = res.name
		default:
			t.Errorf("rename for %s: %v", res.name, res.err)
		}
	}
	if winner == "" || loser == "" {
		t.Fatalf("want exactly one successful rename, got winner = %q and loser = %q", winner, loser)
	}
	for path, want := range map[string]string{
		filepath.Join(root, "published"): winner,
		filepath.Join(staging, loser):    loser,
	} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Errorf("reading %q: got %q, %v; want %q", path, data, err, want)
		}
	}
}

func TestRenameExclusiveKeepsDestination(t *testing.T) {
	root := realTempDir(t)
	dir, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	fd := int(dir.Fd())

	for _, tc := range []struct {
		name     string
		occupy   func(string) error
		wantMode os.FileMode
	}{
		{"empty directory", func(path string) error { return os.Mkdir(path, 0700) }, os.ModeDir},
		{"broken symlink", func(path string) error { return os.Symlink("missing", path) }, os.ModeSymlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := tc.name + " staging"
			target := tc.name + " published"
			if err := os.Mkdir(filepath.Join(root, source), 0700); err != nil {
				t.Fatal(err)
			}
			targetPath := filepath.Join(root, target)
			if err := tc.occupy(targetPath); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(targetPath)
			if err != nil {
				t.Fatal(err)
			}

			err = RenameExclusive(fd, source, fd, target)
			if !errors.Is(err, syscall.EEXIST) && !errors.Is(err, syscall.ENOTEMPTY) &&
				!(tc.wantMode == os.ModeSymlink && errors.Is(err, syscall.ENOTDIR)) {
				t.Fatalf("rename exclusive: got %v; want collision", err)
			}
			after, err := os.Lstat(targetPath)
			if err != nil || after.Mode().Type() != tc.wantMode || !os.SameFile(before, after) {
				t.Fatalf("destination changed: %v, %v", after, err)
			}
			if _, err := os.Stat(filepath.Join(root, source)); err != nil {
				t.Fatalf("staging removed: %v", err)
			}
		})
	}
}

func TestMountsUnder(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/", true},
		{realTempDir(t), false},
	} {
		mounted, err := MountsUnder(tc.path)
		if err != nil || mounted != tc.want {
			t.Errorf("MountsUnder(%q) = %t, %v; want %t, nil", tc.path, mounted, err, tc.want)
		}
	}
}

func realTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}
