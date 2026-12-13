package archive

import (
	"context"
	"path/filepath"
	"project-archive/internal/fsops"
	"project-archive/internal/snapshot"
	"slices"
	"sort"
	"strings"
)

func hiddenProjectDir(name string) bool {
	return strings.EqualFold(name, ".git") || strings.HasPrefix(strings.ToLower(name), quarantinePrefix)
}

func (s *Service) Projects(ctx context.Context, dir string) ([]Project, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(s.Config.ProjectsRoot, dir)
	if err != nil || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !filepath.IsLocal(rel) || slices.ContainsFunc(strings.Split(rel, string(filepath.Separator)), hiddenProjectDir) {
		return nil, failed("invalid_project_directory", "pilih folder di dalam projects_root")
	}
	f, e := fsops.OpenDir(dir)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	ents, e := f.ReadDir(-1)
	if e != nil {
		return nil, e
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	projects := []Project{}
	for _, ent := range ents {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if ent.IsDir() && !hiddenProjectDir(ent.Name()) {
			projects = append(projects, Project{ent.Name(), filepath.Join(dir, ent.Name())})
		}
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	return projects, nil
}

func effectiveRules(user []string) []string {
	rules := append([]string{"node_modules/", ".next/cache/"}, user...)
	slices.Sort(rules)
	return slices.Compact(rules)
}
func (s *Service) Plan(ctx context.Context, source string) (PlanResult, error) {
	p := s.policyPlan()
	if p.Remote == "" {
		p.Blockers = append(p.Blockers, "remote belum dikonfigurasi")
	}
	abs, e := filepath.Abs(source)
	if e != nil {
		return p, e
	}
	p.Source = abs
	rel, e := filepath.Rel(s.Config.ProjectsRoot, abs)
	if e != nil || source == "" || !filepath.IsLocal(rel) || rel == "." {
		p.Blockers = append(p.Blockers, "pilih subdirektori di dalam projects_root")
		return p, nil
	}
	p.SourceRel = filepath.ToSlash(rel)
	if e = s.Config.workspaceOutside(abs); e != nil {
		p.Blockers = append(p.Blockers, e.Error())
		return p, nil
	}
	tree, e := snapshot.ScanWithPolicy(ctx, abs, s.Config.Exclusions, s.Config.AlwaysKeep, false)
	if e != nil {
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		p.Blockers = append(p.Blockers, e.Error())
		sort.Strings(p.Blockers)
		return p, nil
	}
	p.applyTree(tree)
	return p, nil
}

func (s *Service) policyPlan() PlanResult {
	return PlanResult{Remote: s.Config.Remote, PolicyVersion: snapshot.PolicyVersion, Findings: []Finding{}, AlwaysKeep: append([]string{}, s.Config.AlwaysKeep...), UserExclusions: append([]string{}, s.Config.Exclusions...), Exclusions: effectiveRules(s.Config.Exclusions), Excluded: []string{}, Blockers: []string{}, Warnings: []string{}}
}
func (p *PlanResult) applyTree(tree *snapshot.Tree) {
	p.entries = len(tree.Entries)
	p.selectionDigest = tree.SelectionDigest
	p.Findings = append(p.Findings, tree.Findings...)
	p.device, p.inode = tree.Dev, tree.Ino
	p.SourceBytes, p.EstimatedPackBytes, p.EstimatedFreeBytes = &tree.SourceBytes, &tree.PackBytes, &tree.FreeBytes
	p.Excluded = append(p.Excluded, tree.Excluded...)
	p.Warnings = append(p.Warnings, tree.Warnings...)
}
