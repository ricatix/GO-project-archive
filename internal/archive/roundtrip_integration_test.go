package archive

import (
	"os"
	"path/filepath"
	"project-archive/internal/snapshot"
	"testing"
)

func TestArchiveInternalAbsoluteLink(t *testing.T) {
	c := integrationConfig(t, false)
	s := Service{Config: c}
	p := filepath.Join(c.ProjectsRoot, "laravel")
	target := filepath.Join(p, "storage", "app", "public")
	for _, dir := range []string{target, filepath.Join(p, "public")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(target, "upload"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(p, "public", "storage")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	plan, err := s.Plan(t.Context(), p)
	if err != nil || len(plan.Blockers) != 0 {
		t.Fatalf("plan: %v, %v", plan.Blockers, err)
	}
	result, err := s.Archive(t.Context(), plan, ArchiveOptions{KeepSource: true})
	if err != nil || result.ArchiveStatus != "ready" || result.SourceStatus != "kept" {
		t.Fatalf("archive: %+v, %v", result, err)
	}
	if raw, err := os.Readlink(link); err != nil || raw != target {
		t.Fatalf("source link: %q, %v", raw, err)
	}
	dest := filepath.Join(c.ProjectsRoot, "restored")
	if _, err := s.Restore(t.Context(), result.ID, dest, nil); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(dest, "public", "storage")
	if raw, err := os.Readlink(restored); err != nil || raw != "../storage/app/public" {
		t.Fatalf("restored link: %q, %v", raw, err)
	}
	if data, err := os.ReadFile(filepath.Join(restored, "upload")); err != nil || string(data) != "fixture" {
		t.Fatalf("restored upload: %q, %v", data, err)
	}
}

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
