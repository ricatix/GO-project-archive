package archive

import (
	"os"
	"path/filepath"
	"testing"
)

func TestImportLegacyProjectedLinks(t *testing.T) {
	s := &Service{Config: integrationConfig(t, false)}
	root, item, _ := importFixture(t)
	for _, dir := range []string{"public", "storage/app/public", "venv/bin", "linux/flutter/ephemeral/.plugin_symlinks"} {
		if err := os.MkdirAll(filepath.Join(item, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"storage/app/public/file", "venv/pyvenv.cfg", "pubspec.yaml"} {
		writeImportFixture(t, filepath.Join(item, name), "fixture", 0600)
	}
	oldTarget := filepath.Join(s.Config.ProjectsRoot, "team/app/storage/app/public")
	for name, target := range map[string]string{"public/storage": oldTarget, "venv/bin/python": "/outside/python", "linux/flutter/ephemeral/.plugin_symlinks/plugin": "/outside/pub-cache/plugin"} {
		if err := os.Symlink(target, filepath.Join(item, name)); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(item, "external.md")
	if err := os.Symlink(filepath.Join(s.Config.ProjectsRoot, "team/other/external.md"), outside); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportLegacy(t.Context(), root, "old-app"); err == nil {
		t.Fatal("accepted an unrelated external symlink")
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	imp, err := s.ImportLegacy(t.Context(), root, "old-app")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(filepath.Dir(s.Config.ProjectsRoot), "restored")
	if _, err := s.Restore(t.Context(), imp.Items[0].ID, dest, nil); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(dest, "public/storage"))
	if err != nil || link != "../storage/app/public" {
		t.Fatal(link, err)
	}
	if got := string(readImportFixture(t, filepath.Join(dest, "public/storage/file"))); got != "fixture" {
		t.Fatal(got)
	}
	for _, name := range []string{"venv", "linux/flutter/ephemeral/.plugin_symlinks"} {
		if _, err := os.Lstat(filepath.Join(dest, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
	link, err = os.Readlink(filepath.Join(item, "public/storage"))
	if err != nil || link != oldTarget {
		t.Fatal(link, err)
	}
}
