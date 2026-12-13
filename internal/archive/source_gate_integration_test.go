package archive

import (
	"os"
	"path/filepath"
	"project-archive/internal/snapshot"
	"strings"
	"testing"
)

func TestArchiveSourceGate(t *testing.T) {
	c := integrationConfig(t, false)
	p := filepath.Join(c.ProjectsRoot, "idle")
	if e := os.Mkdir(p, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(p, "fixture"), []byte("kept in archive"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Join(p, "fixture"), filepath.Join(p, "link")); e != nil {
		t.Fatal(e)
	}
	ctx := t.Context()
	tree, e := snapshot.Scan(ctx, p, nil, true)
	if e != nil {
		t.Fatal(e)
	}
	s := Service{Config: c}
	plan, e := s.Plan(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.Archive(ctx, plan, ArchiveOptions{Confirmed: true})
	if r.ArchiveStatus != "ready" {
		t.Fatal(r, e)
	}
	if os.Geteuid() == 0 || len(tree.DeleteBlockers) > 0 || (e != nil && strings.Contains(e.Error(), "lsof tidak dapat memastikan akses")) {
		if e == nil || r.SourceStatus != "kept" {
			t.Fatalf("unsafe deletion: %+v, %v", r, e)
		}
		t.Logf("penghapusan native diblokir: %v", e)
		if _, statErr := os.Stat(filepath.Join(p, "fixture")); statErr != nil {
			t.Fatal(statErr)
		}
		return
	}
	if e != nil || r.SourceStatus != "deleted" {
		t.Fatalf("gate native: %+v, %v", r, e)
	}
	if _, e = os.Lstat(p); !os.IsNotExist(e) {
		t.Fatal("sumber belum dihapus")
	}
	if _, e = s.Restore(ctx, r.ID, p, nil); e != nil {
		t.Fatal(e)
	}
	if link, err := os.Readlink(filepath.Join(p, "link")); err != nil || link != "fixture" {
		t.Fatalf("restore link = %q: %v", link, err)
	}
	b, e := os.ReadFile(filepath.Join(p, "link"))
	if e != nil || string(b) != "kept in archive" {
		t.Fatal("restore sesudah penghapusan", e)
	}
}
