package archive

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	base, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(base, "projects")
	if e = os.Mkdir(root, 0700); e != nil {
		t.Fatal(e)
	}
	return Config{ProjectsRoot: root, WorkDir: filepath.Join(base, "work"), Remote: "offline:projects"}
}
func TestPlanReadOnly(t *testing.T) {
	c := fixtureConfig(t)
	s := Service{Config: c}
	p := filepath.Join(c.ProjectsRoot, "one")
	if e := os.MkdirAll(filepath.Join(p, "node_modules"), 0700); e != nil {
		t.Fatal(e)
	}
	for _, n := range []string{"kept", "node_modules/cache"} {
		if e := os.WriteFile(filepath.Join(p, n), []byte("ab"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	result, e := s.Plan(context.Background(), p)
	if e != nil || len(result.Blockers) != 0 || result.EstimatedPackBytes == nil || *result.EstimatedPackBytes != 2 || *result.SourceBytes != 4 || result.SourceRel != "one" {
		t.Fatalf("plan %+v: %v", result, e)
	}
	if _, e = os.Stat(c.WorkDir); !os.IsNotExist(e) {
		t.Fatal("plan created workspace")
	}
	result, e = s.Plan(context.Background(), filepath.Dir(c.ProjectsRoot))
	if e != nil || len(result.Blockers) == 0 || result.SourceBytes != nil {
		t.Fatalf("outside root: %+v, %v", result, e)
	}
}
