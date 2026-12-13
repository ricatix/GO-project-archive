package archive

import (
	"os"
	"path/filepath"
	"project-archive/internal/snapshot"
	"testing"
)

func integrationRestoreLegacy(t *testing.T, s *Service, a ArchiveResult) {
	t.Helper()
	ctx := t.Context()
	base := filepath.Dir(s.Config.ProjectsRoot)
	dest := filepath.Join(base, "restored")
	if _, e := s.Restore(ctx, a.ID, dest, nil); e != nil {
		t.Fatal(e)
	}
	if b, e := os.ReadFile(filepath.Join(dest, "README")); e != nil || string(b) != "snapshot fixture\n" {
		t.Fatal("restore file mismatch", e)
	}
	const old = "old-project"
	root := filepath.Join(base, "legacy")
	item := filepath.Join(root, "items", old)
	man := filepath.Join(root, "manifests", old+".json")
	for _, dir := range []string{item, filepath.Dir(man)} {
		if e := os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
	}
	const data = `{"id":"old-project","source":"sub/app","archived_at":"2026-01-01T12:00:00Z","stats":"1 3","size_kb":4}`
	if e := os.WriteFile(man, []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(item, "app"), []byte("abc"), 0755); e != nil {
		t.Fatal(e)
	}
	before, e := snapshot.Scan(ctx, item, nil, true)
	if e != nil {
		t.Fatal(e)
	}
	imp, e := s.ImportLegacy(ctx, root, old)
	if e != nil || len(imp.Items) != 1 || imp.Items[0].Status != "imported" {
		t.Fatalf("import: %+v %v", imp, e)
	}
	id := imp.Items[0].ID
	fresh := *s
	fresh.Config.WorkDir += "-legacy"
	cat, e := fresh.List(ctx)
	if e != nil || len(cat.Archives) != 2 {
		t.Fatalf("list: %+v %v", cat, e)
	}
	if _, e = fresh.Restore(ctx, id, dest+"-legacy", nil); e != nil {
		t.Fatal(e)
	}
	if b, e := os.ReadFile(filepath.Join(dest+"-legacy", "app")); e != nil || string(b) != "abc" {
		t.Fatal("legacy restore file mismatch", e)
	}
	again, e := fresh.ImportLegacy(ctx, root, old)
	if e != nil || len(again.Items) != 1 || again.Items[0].Status != "already_imported" || again.Items[0].ID != id {
		t.Fatalf("dedup: %+v %v", again, e)
	}
	after, e := snapshot.Scan(ctx, item, nil, true)
	if e != nil || after.FullDigest != before.FullDigest {
		t.Fatal("legacy source changed", e)
	}
	if b, e := os.ReadFile(man); e != nil || string(b) != data {
		t.Fatal("legacy manifest changed", e)
	}
}
