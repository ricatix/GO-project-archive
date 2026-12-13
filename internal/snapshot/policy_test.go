package snapshot

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"project-archive/internal/fsops"
)

func TestScanPolicyPrecedence(t *testing.T) {
	root := scanFixture(t)
	scanGit(t, root, "init", "--template=")
	for name, content := range map[string]string{
		"node_modules/drop.js":                  "cache",
		"node_modules/private/package.json":     "keep",
		"node_modules/private/log":              "literal",
		"node_modules/deep/.env.test":           "fixture-only",
		"node_modules/deep/yarn.lock":           "lock",
		"node_modules/deep/package.json":        "{}",
		"node_modules/deep/.env.old":            "literal",
		"node_modules/branch/package-lock.json": "tracked",
	} {
		scanWrite(t, root, name, content)
	}
	scanGit(t, root, "add", "-f", "node_modules/branch/package-lock.json")
	literal := []string{"node_modules/private/log", "node_modules/deep/.env.old", "node_modules/branch/", ".git/"}
	keep := []string{"node_modules/private/", "node_modules/drop.js/"}
	tree, err := ScanWithPolicy(context.Background(), root, literal, keep, false)
	if err != nil {
		t.Fatal(err)
	}
	wantExcluded := []string{"node_modules/deep/.env.old", "node_modules/deep/package.json", "node_modules/deep/yarn.lock", "node_modules/drop.js", "node_modules/private/log"}
	if !slices.Equal(tree.Excluded, wantExcluded) {
		t.Errorf("exclusions = %v, want %v", tree.Excluded, wantExcluded)
	}
	if len(tree.Findings) != 1 {
		t.Fatalf("literal rules must not create automatic findings: %+v", tree.Findings)
	}
	f := tree.Findings[0]
	if f.Path != "node_modules" || f.Decision != "partial" || f.ExcludedBytes != 11 || f.ProtectedEntries != 7 {
		t.Errorf("unexpected node_modules finding: %+v", f)
	}

	parent, err := fsops.OpenDir(filepath.Dir(root))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	pinned, err := ScanAtWithPolicy(context.Background(), root, parent, filepath.Base(root), literal, keep, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pinned.Excluded, wantExcluded) || pinned.SelectionDigest != tree.SelectionDigest {
		t.Fatalf("pinned scan uses different policy: %v", pinned.Excluded)
	}
}

func TestScanPolicyDoesNotCreditLiteralExclusionsToFindings(t *testing.T) {
	root := scanFixture(t)
	scanWrite(t, root, "node_modules/cache", "artifact")
	tree, err := ScanWithPolicy(context.Background(), root, []string{"node_modules/"}, []string{"node_modules/"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tree.Excluded, []string{"node_modules"}) || tree.PackBytes != 0 {
		t.Fatalf("override masked a literal exclusion: %v", tree.Excluded)
	}
	if len(tree.Findings) != 1 || tree.Findings[0].Decision != "exclude" || tree.Findings[0].ExcludedBytes != 0 || tree.Findings[0].ProtectedEntries != 0 {
		t.Fatalf("finding should reflect exclusion without crediting literal bytes: %+v", tree.Findings)
	}
}

func TestScanPolicyKeepsUnmarkedCandidate(t *testing.T) {
	root := scanFixture(t)
	scanWrite(t, root, "Cargo.toml", "[package]")
	scanWrite(t, root, "target/local-data", "keep me")
	tree, err := Scan(context.Background(), root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Excluded) != 0 || tree.PackBytes != 16 {
		t.Fatalf("unmarked target lost project data: exclusions %v; pack bytes %d", tree.Excluded, tree.PackBytes)
	}
	if len(tree.Findings) != 1 || tree.Findings[0].Path != "target" || tree.Findings[0].Decision != "keep" || tree.Findings[0].ExcludedBytes != 0 {
		t.Fatalf("unexpected target findings: %+v", tree.Findings)
	}
}

func TestScanPolicyValidatesAlwaysKeep(t *testing.T) {
	root := scanFixture(t)
	for _, name := range []string{"", ".", "/x", "../x", "x/../y", "x//", `x\y`, "x\x00y"} {
		if _, err := ScanWithPolicy(context.Background(), root, nil, []string{name}, false); err == nil || !strings.HasPrefix(err.Error(), "always_keep_invalid:") {
			t.Errorf("always_keep %q: got %v", name, err)
		}
	}
}

func TestSelectionDigestIgnoresContentButDetectsSelectionAndKind(t *testing.T) {
	root := scanFixture(t)
	scanWrite(t, root, "node_modules/cache", "old")
	scan := func(keep []string, full bool) *Tree {
		t.Helper()
		tree, err := ScanWithPolicy(context.Background(), root, nil, keep, full)
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	before := scan(nil, true)
	scanWrite(t, root, "node_modules/cache", "different length")
	after := scan(nil, true)
	if before.SelectionDigest == "" || before.SelectionDigest != after.SelectionDigest || before.FullDigest == after.FullDigest {
		t.Fatal("content change should change the full digest only")
	}
	kept := scan([]string{"node_modules/cache"}, true)
	if kept.SelectionDigest == after.SelectionDigest || kept.FullDigest != after.FullDigest {
		t.Fatal("policy change should change selection but not the full digest")
	}
	if len(kept.Findings) != 1 || kept.Findings[0].Decision != "keep" || kept.Findings[0].ProtectedEntries != 2 || kept.Findings[0].ExcludedBytes != 0 {
		t.Fatalf("override should preserve the cache file and its parent: %+v", kept.Findings)
	}
	if scan([]string{"node_modules/cache"}, false).SelectionDigest != kept.SelectionDigest {
		t.Fatal("read-only and full scan disagree on selection")
	}
	if err := os.Remove(filepath.Join(root, "node_modules/cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "node_modules/cache"), 0700); err != nil {
		t.Fatal(err)
	}
	if scan([]string{"node_modules/cache"}, false).SelectionDigest == kept.SelectionDigest {
		t.Fatal("same-path type change should change selection digest")
	}
}

func TestPolicyNestedFindingsAttributeBytesOnce(t *testing.T) {
	s := scanner{ctx: context.Background(), tree: Tree{Entries: []Entry{
		{Path: ".", Kind: tar.TypeDir},
		{Path: "cache", Kind: tar.TypeDir},
		{Path: "cache-sibling", Kind: tar.TypeReg, Size: 23},
		{Path: "cache/outer", Kind: tar.TypeReg, Size: 7},
		{Path: "cache/private", Kind: tar.TypeDir},
		{Path: "cache/private/data", Kind: tar.TypeReg, Size: 13},
		{Path: "cache/private/nested", Kind: tar.TypeDir},
		{Path: "cache/private/nested/tmp", Kind: tar.TypeReg, Size: 19},
		{Path: "cache/sub", Kind: tar.TypeDir},
		{Path: "cache/sub/tmp", Kind: tar.TypeReg, Size: 11},
	}}}
	findings := []Finding{
		{Path: "cache", Decision: "exclude"},
		{Path: "cache/private", Decision: "keep"},
		{Path: "cache/private/nested", Decision: "exclude"},
		{Path: "cache/sub", Decision: "exclude"},
		{Path: "cache/sub", Decision: "exclude"},
	}
	if err := s.applyPolicy(nil, nil, nil, findings); err != nil {
		t.Fatal(err)
	}
	wantDecisions := []string{"partial", "keep", "exclude", "exclude", "exclude"}
	wantBytes := []int64{7, 0, 19, 11, 0}
	wantProtected := []int{3, 0, 0, 0, 0}
	for i, f := range s.tree.Findings {
		if f.Decision != wantDecisions[i] || f.ExcludedBytes != wantBytes[i] || f.ProtectedEntries != wantProtected[i] {
			t.Errorf("unexpected finding: %+v", f)
		}
	}
	wantExcluded := []string{"cache/outer", "cache/private/nested", "cache/sub"}
	if !slices.Equal(s.tree.Excluded, wantExcluded) || s.tree.PackBytes != 36 {
		t.Errorf("projected exclusions = %v; packed bytes = %d", s.tree.Excluded, s.tree.PackBytes)
	}
}
