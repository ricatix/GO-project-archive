package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
func TestProjectsSubdirectories(t *testing.T) {
	c := fixtureConfig(t)
	s := Service{Config: c}
	group := filepath.Join(c.ProjectsRoot, "group")
	for _, sub := range []string{"zeta", "alpha/deep", "empty", ".git", quarantinePrefix + "test/source"} {
		if err := os.MkdirAll(filepath.Join(group, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(group, "file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Dir(c.ProjectsRoot)
	if err := os.Symlink(outside, filepath.Join(group, "link")); err != nil {
		t.Fatal(err)
	}
	for dir, names := range map[string][]string{c.ProjectsRoot: {"group"}, group: {"alpha", "empty", "zeta"}, filepath.Join(group, "empty"): {}} {
		got, err := s.Projects(t.Context(), dir)
		want := make([]Project, 0, len(names))
		for _, name := range names {
			want = append(want, Project{name, filepath.Join(dir, name)})
		}
		if err != nil || got == nil || !slices.Equal(got, want) {
			t.Fatalf("list %q: %v, %v; want %v", dir, got, err, want)
		}
	}
	for _, dir := range []string{"", "group", outside, group + "/../group", group + "/.git", group + "/.GIT", group + "/.PROJECT-ARCHIVE-QUARANTINE-test/source", filepath.Join(group, quarantinePrefix+"test/source")} {
		if _, err := s.Projects(t.Context(), dir); ErrorCode(err) != "invalid_project_directory" {
			t.Fatalf("unsafe dir %q: %v", dir, err)
		}
	}
	for _, name := range []string{"file", "missing", "link", "link/projects"} {
		if _, err := s.Projects(t.Context(), filepath.Join(group, name)); err == nil {
			t.Fatalf("opened %q", name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Projects(ctx, filepath.Join(group, "empty")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("workdir: %v", err)
	}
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
