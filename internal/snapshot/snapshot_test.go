package snapshot

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestRoundTrip(t *testing.T) {
	root := snapshotFixture(t, true, false)
	snapshotWrite(t, root, "src/main.js", []byte("unstaged edit\n"))
	snapshotWrite(t, root, "src/exec", []byte("#!/bin/sh\n"))
	snapshotWrite(t, root, "src-child", []byte("lexical sibling\n"))
	exe := filepath.Join(root, "src/exec")
	mtime := time.Unix(1_700_000_000, 123_456_000)
	if err := os.Chmod(exe, 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(exe, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src/exec", filepath.Join(root, "run")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(exe, filepath.Join(root, "run-copy")); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	tree, err := Scan(ctx, root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	baseline := append([]Entry(nil), tree.Entries...)
	dest := filepath.Join(t.TempDir(), "snapshot.tar.zst")
	var progress int64
	sha, size, packed, err := Pack(ctx, root, tree, dest, func(n int64) { progress = n })
	if err != nil {
		t.Fatal(err)
	}
	verified, err := Verify(ctx, dest)
	if err != nil || verified != packed || verified != tree.PackDigest {
		t.Fatalf("verified digest does not agree with the baseline: %v", err)
	}
	if !reflect.DeepEqual(baseline, tree.Entries) {
		t.Fatal("packing mutated the baseline")
	}
	blob, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if sha != fmt.Sprintf("%x", sha256.Sum256(blob)) || size != int64(len(blob)) || progress != tree.PackBytes {
		t.Fatal("wrong payload identity or progress")
	}
	zr, err := zstd.NewReader(bytes.NewReader(blob))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	want := map[string]string{
		"src/main.js": "unstaged edit\n", "src/exec": "#!/bin/sh\n", "run-copy": "#!/bin/sh\n",
		"src-child":               "lexical sibling\n",
		"node_modules/tracked.js": "tracked dependency\n", "vendor/kept": "vendor\n",
		".git/HEAD": "ref: refs/heads/current\n", ".git/refs/heads/local": snapshotGit(t, root, "rev-parse", "local") + "\n",
	}
	var rootSeen, linkSeen, packfileSeen bool
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case ".":
			rootSeen = h.Typeflag == tar.TypeDir
		case "run":
			linkSeen = h.Typeflag == tar.TypeSymlink && h.Linkname == "src/exec"
		case "src/exec", "run-copy":
			if h.Mode != 0o751 || !h.ModTime.Equal(mtime) {
				t.Fatalf("%s: mode %o, mtime %s", h.Name, h.Mode, h.ModTime)
			}
		case "node_modules/untracked.js", ".next/cache", ".next/cache/generated":
			t.Fatalf("packed excluded entry %q", h.Name)
		}
		if strings.HasPrefix(h.Name, ".git/objects/pack/") && strings.HasSuffix(h.Name, ".pack") {
			packfileSeen = h.Typeflag == tar.TypeReg
		}
		if contents, ok := want[h.Name]; ok {
			body, err := io.ReadAll(tr)
			if h.Typeflag != tar.TypeReg || err != nil || string(body) != contents {
				t.Fatalf("wrong archived contents for %q: %v", h.Name, err)
			}
			delete(want, h.Name)
		}
	}
	if !rootSeen || !linkSeen || !packfileSeen || len(want) != 0 {
		t.Fatalf("missing root, symlink, packfile, or files: %v / %v / %v / %v", rootSeen, linkSeen, packfileSeen, want)
	}

	dest2 := filepath.Join(t.TempDir(), "second.tar.zst")
	sha2, _, _, err := Pack(ctx, root, tree, dest2, nil)
	if err != nil || sha2 != sha {
		t.Fatalf("repacking an unchanged view must be deterministic: %v", err)
	}
}

func TestProjectAbsoluteLinkBoundaries(t *testing.T) {
	root := snapshotFixture(t, false, false)
	if err := os.Symlink("src", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target, want string
		rules              []string
	}{
		{name: "inside", target: root + "/src/main.js", want: "src/main.js"},
		{name: "root", target: root + "/", want: "."},
		{name: "outside", target: root + "-sibling/file"},
		{name: "missing", target: root + "/missing"},
		{name: "excluded", target: root + "/src/main.js", rules: []string{"src/"}},
		{name: "via another link", target: root + "/alias/main.js"},
		{name: "dot dot component", target: root + "/src/../src/main.js"},
		{name: "trailing slash on file", target: root + "/src/main.js/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(root, "link")
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(link); err != nil {
					t.Error(err)
				}
			})
			tree, err := Scan(t.Context(), root, tc.rules, true)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), `unsafe target for symlink "link"`) {
					t.Fatalf("unsafe absolute link: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range tree.Entries {
				if e.Path == "link" && e.Link == tc.want {
					return
				}
			}
			t.Fatalf("snapshot missing link to %q", tc.want)
		})
	}
}

func TestPackRejectsRetargetedAbsoluteLink(t *testing.T) {
	root := snapshotFixture(t, false, false)
	link := filepath.Join(root, "link")
	if err := os.Symlink(root+"/src", link); err != nil {
		t.Fatal(err)
	}
	before, err := Scan(t.Context(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root+"/src/", link); err != nil {
		t.Fatal(err)
	}
	after, err := Scan(t.Context(), root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if before.FullDigest == after.FullDigest {
		t.Fatal("perubahan link mentah harus terdeteksi")
	}
	for _, e := range before.Entries {
		if e.Path != "link" {
			continue
		}
		raw := digestEntries([]Entry{e}, false, true)
		packed := Digest([]Entry{e}, true)
		e.sourceLink += "/"
		if raw == digestEntries([]Entry{e}, false, true) || packed != Digest([]Entry{e}, true) {
			t.Fatal("digest sumber dan arsip harus membedakan link mentah dan proyeksi")
		}
	}
	dest := filepath.Join(t.TempDir(), "snapshot.tar.zst")
	if _, _, _, err := Pack(t.Context(), root, before, dest, nil); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("pack setelah link diganti: %v", err)
	}
}

func TestPackRejectsReplacement(t *testing.T) {
	root := snapshotFixture(t, false, false)
	tree, err := Scan(t.Context(), root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "src", "main.js")
	if err := os.Rename(victim, victim+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.js.old", victim); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "snapshot.tar.zst")
	if _, _, _, err := Pack(t.Context(), root, tree, dest, nil); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("replaced regular file: expected source_changed, got %v", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("invalid artifact was not removed: %v", err)
	}
}

func TestPackDetectsEditDuringRead(t *testing.T) {
	root := snapshotFixture(t, false, false)
	file := snapshotWrite(t, root, "a-big-file", bytes.Repeat([]byte("a"), 128<<10))
	tree, err := Scan(t.Context(), root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "snapshot.tar.zst")
	var edited bool
	_, _, _, err = Pack(t.Context(), root, tree, dest, func(n int64) {
		if !edited {
			edited = true
			if err := os.Truncate(file, n); err != nil {
				t.Error(err)
			}
		}
	})
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("concurrent truncation: expected source_changed, got %v", err)
	}
}

func TestUnsafeTar(t *testing.T) {
	reg := func(name string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}
	}
	link := func(name, target string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: target}
	}
	dir := tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0o755}
	tests := []struct {
		name    string
		headers []tar.Header
		alter   func([]byte) []byte
	}{
		{name: "parent traversal", headers: []tar.Header{reg("../escape")}},
		{name: "absolute", headers: []tar.Header{reg("/absolute")}},
		{name: "backslash", headers: []tar.Header{reg(`a\b`)}},
		{name: "empty segment", headers: []tar.Header{dir, reg("a//file")}},
		{name: "dot segment", headers: []tar.Header{dir, reg("a/./file")}},
		{name: "late root", headers: []tar.Header{dir, {Name: ".", Typeflag: tar.TypeDir}}},
		{name: "hardlink", headers: []tar.Header{reg("x"), {Name: "y", Typeflag: tar.TypeLink, Linkname: "x"}}},
		{name: "fifo", headers: []tar.Header{{Name: "pipe", Typeflag: tar.TypeFifo}}},
		{name: "sparse", headers: []tar.Header{{Name: "sparse", Typeflag: tar.TypeGNUSparse, Format: tar.FormatGNU}}},
		{name: "unexpected PAX metadata", headers: []tar.Header{{Name: "x", Typeflag: tar.TypeReg, PAXRecords: map[string]string{"SCHILY.xattr.user.test": "hidden"}}}},
		{name: "special mode", headers: []tar.Header{{Name: "x", Typeflag: tar.TypeReg, Mode: 0o4755}}},
		{name: "symlink parent", headers: []tar.Header{link("a", "."), reg("a/file")}},
		{name: "absolute symlink target", headers: []tar.Header{link("a", "/other")}},
		{name: "direct symlink escape", headers: []tar.Header{link("a", "../other")}},
		{name: "file parent", headers: []tar.Header{reg("a"), reg("a/file")}},
		{name: "symlink escape after dereference", headers: []tar.Header{link("a", "."), link("b", "a/../escape")}},
		{name: "symlink cycle", headers: []tar.Header{link("a", "b"), link("b", "a")}},
		{name: "duplicate", headers: []tar.Header{reg("a"), reg("a")}},
		{name: "truncated file", headers: []tar.Header{reg("a")}, alter: func(buf []byte) []byte { return buf[:512] }},
		{name: "missing tar footer", headers: []tar.Header{reg("a")}, alter: func(buf []byte) []byte { return buf[:len(buf)-1024] }},
		{name: "one tar footer block", headers: []tar.Header{reg("a")}, alter: func(buf []byte) []byte { return buf[:len(buf)-512] }},
		{name: "orphan PAX header", headers: []tar.Header{{Name: strings.Repeat("a", 120), Typeflag: tar.TypeReg, Format: tar.FormatPAX}}, alter: func(buf []byte) []byte { return buf[:1024] }},
		{name: "trailing tar data", headers: []tar.Header{reg("a")}, alter: func(buf []byte) []byte { return append(buf, 1) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			blob := snapshotTar(t, tt.headers, tt.alter)
			file := snapshotWrite(t, t.TempDir(), "bad.tar.zst", blob)
			if _, err := Verify(t.Context(), file); err == nil {
				t.Fatal("Verify accepted unsafe or incomplete tar")
			}
		})
	}
	t.Run("missing zstd checksum", func(t *testing.T) {
		blob := snapshotTar(t, []tar.Header{reg("a")}, nil)
		file := snapshotWrite(t, t.TempDir(), "bad.tar.zst", blob[:len(blob)-1])
		if _, err := Verify(t.Context(), file); err == nil {
			t.Fatal("Verify did not check the compressed footer")
		}
	})
}

func TestValidateLinks(t *testing.T) {
	entries := []Entry{
		{Path: ".", Kind: tar.TypeDir}, {Path: "d", Kind: tar.TypeDir},
		{Path: "dirlink", Kind: tar.TypeSymlink, Link: "d"},
		{Path: "file", Kind: tar.TypeReg},
		{Path: "revisit", Kind: tar.TypeSymlink, Link: "dirlink/../dirlink"},
		{Path: "missing", Kind: tar.TypeSymlink, Link: "d/absent"},
		{Path: "chain", Kind: tar.TypeSymlink, Link: "missing"},
		{Path: "trailing", Kind: tar.TypeSymlink, Link: "file/"},
	}
	warnings, err := ValidateLinks(entries)
	if err != nil || !reflect.DeepEqual(warnings, []string{"chain", "missing", "trailing"}) {
		t.Fatalf("unexpected dangling paths %q: %v", warnings, err)
	}
}

func TestValidateLinksAfterExclusion(t *testing.T) {
	entries := []Entry{
		{Path: ".", Kind: tar.TypeDir, Included: true},
		{Path: "a", Kind: tar.TypeDir},
		{Path: "b", Kind: tar.TypeSymlink, Link: "a", Included: true},
	}
	warnings, err := ValidateLinks(entries)
	if err != nil || !reflect.DeepEqual(warnings, []string{"b"}) {
		t.Fatalf("unexpected dangling paths %q: %v", warnings, err)
	}
}

func BenchmarkPack(b *testing.B) {
	for _, fixture := range []struct {
		name string
		git  bool
	}{{"source_and_node_modules", false}, {"git_packfile", true}} {
		b.Run(fixture.name, func(b *testing.B) {
			root := snapshotFixture(b, fixture.git, true)
			tree, err := Scan(b.Context(), root, nil, false)
			if err != nil {
				b.Fatal(err)
			}
			for _, config := range []struct {
				name  string
				level zstd.EncoderLevel
			}{{"fastest", zstd.SpeedFastest}, {"default", zstd.SpeedDefault}} {
				b.Run(config.name, func(b *testing.B) {
					dest := filepath.Join(b.TempDir(), "snapshot.tar.zst")
					b.SetBytes(tree.PackBytes)
					var size int64
					for b.Loop() {
						_, size, _, err = packAtLevel(b.Context(), root, tree, dest, nil, config.level)
						if err != nil {
							b.Fatal(err)
						}
						if err := os.Remove(dest); err != nil {
							b.Fatal(err)
						}
					}
					b.ReportMetric(float64(size), "archive-B")
				})
			}
		})
	}
}

func snapshotFixture(t testing.TB, git, large bool) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, root, "src/main.js", []byte("export const result = 'fixture';\n"))
	snapshotWrite(t, root, "vendor/kept", []byte("vendor\n"))
	if large {
		rng := rand.New(rand.NewPCG(42, 73))
		source := []byte(strings.Repeat("export const result = { size: 4196, name: 'project' };\n", 256))
		noise := make([]byte, 128<<10)
		for i := range 64 {
			if git {
				for off := 0; off < len(noise); off += 8 {
					v := rng.Uint64()
					for n := range 8 {
						noise[off+n] = byte(v >> (8 * n))
					}
				}
				snapshotWrite(t, root, fmt.Sprintf("assets/blob-%03d", i), noise)
			} else {
				snapshotWrite(t, root, fmt.Sprintf("src/module-%03d.js", i), source)
				snapshotWrite(t, root, fmt.Sprintf("node_modules/dep-%03d/dist/index.js", i), source)
			}
		}
	}
	if git {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available")
		}
		snapshotWrite(t, root, "node_modules/tracked.js", []byte("tracked dependency\n"))
		snapshotGit(t, root, "init", "--template=", "--initial-branch=current")
		snapshotGit(t, root, "add", "--all")
		snapshotGit(t, root, "commit", "-m", "first")
		snapshotGit(t, root, "branch", "local")
		snapshotWrite(t, root, "src/main.js", []byte("export const result = 'second commit';\n"))
		snapshotGit(t, root, "commit", "-am", "second")
		snapshotGit(t, root, "repack", "-ad")
	}
	snapshotWrite(t, root, "node_modules/untracked.js", []byte("excluded\n"))
	snapshotWrite(t, root, ".next/cache/generated", []byte("excluded\n"))
	return root
}

func snapshotWrite(t testing.TB, root, name string, data []byte) string {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func snapshotGit(t testing.TB, root string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func snapshotTar(t *testing.T, headers []tar.Header, alter func([]byte) []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, hdr := range headers {
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size != 0 {
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	payload := raw.Bytes()
	if alter != nil {
		payload = alter(payload)
	}
	zw, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(true))
	if err != nil {
		t.Fatal(err)
	}
	defer zw.Close()
	return zw.EncodeAll(payload, nil)
}
