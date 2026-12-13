package archive

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"project-archive/internal/rclone"
	"strings"
	"testing"
)

func integrationConfig(t *testing.T, cloud bool) Config {
	t.Helper()
	c := fixtureConfig(t)
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone tidak terpasang")
	}
	if cloud {
		remote := os.Getenv("PROJECT_ARCHIVE_TEST_REMOTE")
		if remote == "" {
			t.Skip("PROJECT_ARCHIVE_TEST_REMOTE tidak disetel")
		}
		name, key, ok := strings.Cut(remote, ":")
		if !ok || name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "/\\,") || key == "" || !filepath.IsLocal(key) || filepath.Clean(key) != key || key == "." {
			t.Fatal("prefix uji tidak aman")
		}
		c.Remote = remote + "/project-archive-test-" + randomID()
		t.Logf("Namespace fixture (dipertahankan): %s", c.Remote)
	} else {
		base := filepath.Dir(c.WorkDir)
		f := filepath.Join(base, "rclone.conf")
		if err := os.WriteFile(f, []byte("[poc]\ntype = local\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RCLONE_CONFIG", f)
		c.Remote = "poc:" + filepath.Join(base, "remote")
	}
	return c
}
func integrationArchive(t *testing.T, cloud bool) (*Service, ArchiveResult) {
	t.Helper()
	c := integrationConfig(t, cloud)
	ctx := context.Background()
	project := filepath.Join(c.ProjectsRoot, "contoh")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "README"), []byte("snapshot fixture\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s := &Service{Config: c}
	p, err := s.Plan(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	var verified int64
	a, err := s.Archive(ctx, p, ArchiveOptions{KeepSource: true, OnProgress: func(v Progress) {
		if v.Stage == "verify" && v.DoneBytes > verified {
			verified = v.DoneBytes
		}
	}})
	if err != nil || a.ArchiveStatus != "ready" || a.SourceStatus != "kept" || a.ArchiveBytes == nil || verified != *a.ArchiveBytes {
		t.Fatalf("archive %+v, verified %d: %v", a, verified, err)
	}
	fresh := c
	fresh.WorkDir = c.WorkDir + "-fresh"
	s = &Service{Config: fresh}
	cat, err := s.List(ctx)
	if err != nil || len(cat.Archives) != 1 || cat.Archives[0].ID != a.ID {
		t.Fatalf("catalog %+v: %v", cat, err)
	}
	return s, a
}
func TestRcloneLocal(t *testing.T) {
	s, a := integrationArchive(t, false)
	path := filepath.Join(s.Config.ProjectsRoot, "contoh", "README")
	cl := rclone.Client{Remote: s.Config.Remote}
	if e := cl.Put(context.Background(), path, randomID()+"/snapshot.tar.zst", nil); e != nil {
		t.Fatal(e)
	}
	cat, e := s.List(context.Background())
	if e != nil || len(cat.Archives) != 1 {
		t.Fatalf("partial upload listed: %+v %v", cat, e)
	}
	integrationRestoreLegacy(t, s, a)
	s.Config.Remote = "unconfigured:projects"
	if _, e = s.List(context.Background()); e == nil {
		t.Fatal("remote unavailable reported as empty")
	}
}
func TestRcloneCloud(t *testing.T) {
	s, a := integrationArchive(t, true)
	integrationRestoreLegacy(t, s, a)
}
